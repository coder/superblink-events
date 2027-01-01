// Package inbound receives the webhooks of sources: senders other than GitHub
// that sign as Standard Webhooks says. It knows no sender. It checks the
// signature and stores the payload as the sender wrote it, for readers who
// know what the sender means.
package inbound

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
)

const (
	maxBodyBytes      = 256 << 10
	maxMessageIDBytes = 256
	// timestampTolerance is how far the time of a message can be from ours,
	// as the libraries of Standard Webhooks have it. It ends the time in which
	// someone who got hold of a message can send it again, and the store drops
	// a repeated ID for as long as it keeps the event.
	timestampTolerance = 5 * time.Minute
)

// Store finds a source and the secrets that it signs with.
type Store interface {
	SourceByName(ctx context.Context, name string) (faucet.Source, error)
	SourceSecrets(ctx context.Context, sourceID int64, now time.Time) ([]faucet.SourceSecret, error)
}

// Ingester stores an event of a source and sends it to who waits for it.
// started is when the request that carried it arrived.
type Ingester interface {
	IngestSourceEvent(ctx context.Context, ev faucet.Event, started time.Time) (inserted bool, err error)
}

// Deps are what a Receiver works with. Every field is required.
type Deps struct {
	Store  Store
	Ingest Ingester
	// Key opens the secrets of the sources.
	Key    faucet.WebhookKey
	Clock  quartz.Clock
	Logger slog.Logger
}

// Receiver is the handler for the webhooks of every source. The route names
// the source in the path value "source".
//
// Responses:
//
//	405 not a POST
//	400 a webhook-id, webhook-timestamp or webhook-signature header that is
//	    missing or malformed, a timestamp more than 5 minutes from now, or a
//	    signed payload that is no JSON object or that the store cannot hold
//	413 body over 256 KiB
//	401 a signature that no secret of the source made
//	200 a stored event, or one that was already stored
//	500 the store failed, so that the sender tries again
//
// A source that does not exist, one that has no secret and a wrong signature
// get the same 401, so that nobody finds out which sources there are.
type Receiver struct {
	d Deps
}

// New returns a Receiver, or an error that names a missing dependency.
func New(d Deps) (*Receiver, error) {
	switch {
	case d.Store == nil:
		return nil, xerrors.New("a receiver needs a store")
	case d.Ingest == nil:
		return nil, xerrors.New("a receiver needs an ingester")
	case d.Key == (faucet.WebhookKey{}):
		return nil, xerrors.New("a receiver needs the key that opens the secrets")
	case d.Clock == nil:
		return nil, xerrors.New("a receiver needs a clock")
	}
	return &Receiver{d: d}, nil
}

// message is what the headers of a webhook say, which is worth nothing until
// its signature is checked.
type message struct {
	id, timestamp, signatures string
}

// refusal is an answer that is no fault of ours. reason is for the log, and
// empty when the answer says it all.
type refusal struct {
	status         int
	answer, reason string
}

func (r *refusal) Error() string {
	if r.reason != "" {
		return r.reason
	}
	return r.answer
}

func badRequest(answer string) *refusal {
	return &refusal{status: http.StatusBadRequest, answer: answer}
}

func badSignature(reason string) *refusal {
	return &refusal{status: http.StatusUnauthorized, answer: "invalid signature", reason: reason}
}

func (rc *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The sends at ingest count their deadline from here by the real clock,
	// which bounds the request that the sender waits on.
	started := time.Now()
	logger := rc.d.Logger
	if name := r.PathValue("source"); faucet.ValidateSourceName(name) == nil {
		logger = logger.With(slog.F("source", name))
	}
	answer, err := rc.receive(w, r, logger, started)
	var refused *refusal
	switch {
	case xerrors.As(err, &refused):
		logger.Warn(r.Context(), "webhook of a source rejected", slog.F("status", refused.status), slog.F("reason", refused.Error()))
		http.Error(w, refused.answer, refused.status)
	case err != nil:
		logger.Error(r.Context(), "receive a webhook of a source", slog.Error(err))
		http.Error(w, "could not store event", http.StatusInternalServerError)
	default:
		http.Error(w, answer, http.StatusOK)
	}
}

func (rc *Receiver) receive(w http.ResponseWriter, r *http.Request, logger slog.Logger, started time.Time) (string, error) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		return "", &refusal{status: http.StatusMethodNotAllowed, answer: "method not allowed"}
	}
	now := rc.d.Clock.Now()
	msg, err := readHeaders(r.Header, now)
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	switch {
	case xerrors.As(err, &tooLarge):
		return "", &refusal{status: http.StatusRequestEntityTooLarge, answer: "body too large"}
	case err != nil:
		return "", badRequest("could not read body")
	}
	src, err := rc.verify(ctx, logger, r.PathValue("source"), msg, body, now)
	if err != nil {
		return "", err
	}

	ev := faucet.Event{Source: src.Name, SourceID: src.ID, DeliveryID: msg.id, Type: src.Name, Data: storable(body)}
	if !isObject(ev.Data) {
		return "", badRequest("the payload is not a JSON object")
	}
	if !numbersFit(ev.Data) {
		return "", badRequest("the payload holds a number that is too long")
	}
	if err := ev.Validate(); err != nil {
		return "", badRequest("malformed payload: " + err.Error())
	}
	inserted, err := rc.d.Ingest.IngestSourceEvent(ctx, ev, started)
	switch {
	case xerrors.Is(err, faucet.ErrUnknownSource):
		return "", badSignature("the source was removed during the request")
	case err != nil:
		return "", err
	case !inserted:
		return "duplicate", nil
	}
	return "stored", nil
}

// readHeaders refuses what no signature can make good, before anything is
// read from the store.
func readHeaders(h http.Header, now time.Time) (message, error) {
	msg := message{id: h.Get("webhook-id"), timestamp: h.Get("webhook-timestamp"), signatures: h.Get("webhook-signature")}
	if msg.id == "" || msg.timestamp == "" || msg.signatures == "" {
		return message{}, badRequest("the headers webhook-id, webhook-timestamp and webhook-signature are required")
	}
	if len(msg.id) > maxMessageIDBytes {
		return message{}, badRequest("webhook-id is too long")
	}
	for i := range len(msg.id) {
		if c := msg.id[i]; c <= ' ' || c > '~' {
			return message{}, badRequest("webhook-id holds a character that is not printable ASCII")
		}
	}
	seconds, err := strconv.ParseInt(msg.timestamp, 10, 64)
	if err != nil {
		return message{}, badRequest("webhook-timestamp is not a number of seconds")
	}
	if at := now.Unix(); seconds < at-int64(timestampTolerance/time.Second) || seconds > at+int64(timestampTolerance/time.Second) {
		return message{}, badRequest("webhook-timestamp is more than 5 minutes from now")
	}
	return msg, nil
}

// verify returns the source when one of its secrets signed the message.
func (rc *Receiver) verify(ctx context.Context, logger slog.Logger, name string, msg message, body []byte, now time.Time) (faucet.Source, error) {
	src, err := rc.d.Store.SourceByName(ctx, name)
	switch {
	case xerrors.Is(err, faucet.ErrUnknownSource):
		return faucet.Source{}, badSignature("there is no such source")
	case err != nil:
		return faucet.Source{}, xerrors.Errorf("find the source: %w", err)
	}
	secrets, err := rc.d.Store.SourceSecrets(ctx, src.ID, now)
	if err != nil {
		return faucet.Source{}, xerrors.Errorf("read the secrets of the source: %w", err)
	}
	unreadable := 0
	for _, sealed := range secrets {
		secret, err := rc.d.Key.OpenSourceSecret(src.ID, sealed.SealedSourceSecret)
		if err != nil {
			unreadable++
			continue
		}
		if faucet.VerifyWebhook(secret, msg.id, msg.timestamp, msg.signatures, body) {
			return src, nil
		}
	}
	switch {
	case len(secrets) == 0:
		return faucet.Source{}, badSignature("the source has no secret: set it with faucet sources rotate")
	case unreadable > 0:
		// An operator must act, or every webhook of the source is lost.
		logger.Error(ctx, "a secret of the source does not open under this server's webhook key: see faucet sources list", slog.F("unreadable", unreadable), slog.F("secrets", len(secrets)))
	}
	return faucet.Source{}, badSignature("no secret of the source made the signature")
}

func isObject(data json.RawMessage) bool {
	for _, c := range data {
		switch c {
		case ' ', '\t', '\r', '\n':
		default:
			return c == '{' && json.Valid(data)
		}
	}
	return false
}
