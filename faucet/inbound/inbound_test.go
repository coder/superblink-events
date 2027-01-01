package inbound_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/sloghuman"
	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/inbound"
)

var errStoreDown = xerrors.New("the store is down")

func secretOf(b byte) string {
	return "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

// rig is a receiver whose store holds the source notes.
type rig struct {
	t       *testing.T
	clock   *quartz.Mock
	key     faucet.WebhookKey
	secrets []faucet.SourceSecret
	failing bool
	reads   int
	// ingestErr is the answer of the ingest, which keeps the events otherwise.
	ingestErr error
	events    []faucet.Event
	logs      bytes.Buffer
	handler   http.Handler
}

func newRig(t *testing.T, secrets ...string) *rig {
	t.Helper()
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	r := &rig{t: t, clock: quartz.NewMock(t), key: key}
	for _, secret := range secrets {
		r.secrets = append(r.secrets, r.seal(key, secret))
	}
	receiver, err := inbound.New(inbound.Deps{Store: r, Ingest: r, Key: key, Clock: r.clock, Logger: slog.Make(sloghuman.Sink(&r.logs))})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.Handle("/webhook/{source}", receiver)
	r.handler = mux
	return r
}

func (r *rig) seal(key faucet.WebhookKey, secret string) faucet.SourceSecret {
	r.t.Helper()
	public, err := key.SourcePublicKey()
	require.NoError(r.t, err)
	sealed, err := faucet.SealSourceSecret(public, 3, secret)
	require.NoError(r.t, err)
	return faucet.SourceSecret{SealedSourceSecret: sealed}
}

func (r *rig) SourceByName(_ context.Context, name string) (faucet.Source, error) {
	r.reads++
	switch {
	case r.failing:
		return faucet.Source{}, errStoreDown
	case name != "notes":
		return faucet.Source{}, faucet.ErrUnknownSource
	}
	return faucet.Source{ID: 3, Name: "notes"}, nil
}

func (r *rig) SourceSecrets(_ context.Context, id int64, now time.Time) ([]faucet.SourceSecret, error) {
	require.Equal(r.t, int64(3), id)
	require.Equal(r.t, r.clock.Now(), now)
	return r.secrets, nil
}

func (r *rig) IngestSourceEvent(_ context.Context, ev faucet.Event, started time.Time) (bool, error) {
	require.WithinDuration(r.t, time.Now(), started, time.Minute)
	if r.ingestErr != nil {
		return false, r.ingestErr
	}
	for _, held := range r.events {
		if held.DeliveryID == ev.DeliveryID {
			return false, nil
		}
	}
	r.events = append(r.events, ev)
	return true, nil
}

// signed is the webhook that the official library makes of body.
func (r *rig) signed(secret, id string, at time.Time, body string) http.Header {
	r.t.Helper()
	signer, err := standardwebhooks.NewWebhook(secret)
	require.NoError(r.t, err)
	signature, err := signer.Sign(id, at, []byte(body))
	require.NoError(r.t, err)
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
	h.Set("webhook-signature", signature)
	return h
}

func (r *rig) post(name string, h http.Header, body string) (status int, answer string) {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook/"+name, strings.NewReader(body))
	req.Header = h
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func (r *rig) require(status int, answer, name string, h http.Header, body string) {
	r.t.Helper()
	gotStatus, got := r.post(name, h, body)
	require.Equal(r.t, answer, got)
	require.Equal(r.t, status, gotStatus)
}

func TestASignedWebhookIsStoredOnceAsTheSenderWroteIt(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	const body = `{"event_type": "note.created", "n": 1.0, "nested": {"b": [1, null], "a": "é"}}`
	h := r.signed(secretOf(1), "msg_2KWP.b-1", r.clock.Now(), body)
	r.require(http.StatusOK, "stored", "notes", h, body)
	r.require(http.StatusOK, "duplicate", "notes", h, body)
	require.Len(t, r.events, 1)
	ev := r.events[0]
	require.Equal(t, faucet.Event{Source: "notes", SourceID: 3, DeliveryID: "msg_2KWP.b-1", Type: "notes", Data: []byte(body)}, ev)
	require.Empty(t, r.logs.String())
}

func TestEverySecretThatCountsIsTaken(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(2), secretOf(1))
	other, err := faucet.NewWebhookKey(bytes.Repeat([]byte{9}, 32))
	require.NoError(t, err)
	r.secrets = append([]faucet.SourceSecret{r.seal(other, secretOf(5))}, r.secrets...)
	now := r.clock.Now()
	for i, secret := range []string{secretOf(1), secretOf(2)} {
		id := fmt.Sprintf("m%d", i)
		r.require(http.StatusOK, "stored", "notes", r.signed(secret, id, now, `{}`), `{}`)
	}
	require.Empty(t, r.logs.String(), "the secret that does not open did not matter")

	// A sender that rotates signs with both secrets, and a later version of
	// the standard can add signatures of another kind.
	h := r.signed(secretOf(1), "m3", now, `{}`)
	h.Set("webhook-signature", "v1a,AAAA v1,AAAA "+h.Get("webhook-signature"))
	r.require(http.StatusOK, "stored", "notes", h, `{}`)

	r.require(http.StatusUnauthorized, "invalid signature", "notes", r.signed(secretOf(5), "m4", now, `{}`), `{}`)
	require.Contains(t, r.logs.String(), "does not open under this server's webhook key")
}

func TestNobodyFindsOutWhichSourcesThereAre(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	h := r.signed(secretOf(2), "m1", r.clock.Now(), `{}`)
	for _, name := range []string{"notes", "scans", "github", "Notes", "a%00b", strings.Repeat("a", 300)} {
		r.require(http.StatusUnauthorized, "invalid signature", name, h, `{}`)
	}
	r.secrets = nil
	r.require(http.StatusUnauthorized, "invalid signature", "notes", h, `{}`)
	require.Contains(t, r.logs.String(), "the source has no secret")
	require.Empty(t, r.events)
}

func TestWhatTheSignatureCoversCannotBeChanged(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	now := r.clock.Now()
	for name, change := range map[string]func(h http.Header) string{
		"the body": func(http.Header) string { return `{"n":2}` },
		"the ID":   func(h http.Header) string { h.Set("webhook-id", "m2"); return `{"n":1}` },
		"the time": func(h http.Header) string {
			h.Set("webhook-timestamp", strconv.FormatInt(now.Unix()+1, 10))
			return `{"n":1}`
		},
		"the version": func(h http.Header) string {
			h.Set("webhook-signature", "v2"+h.Get("webhook-signature")[2:])
			return `{"n":1}`
		},
		"the signature": func(h http.Header) string { h.Set("webhook-signature", "v1,"); return `{"n":1}` },
	} {
		h := r.signed(secretOf(1), "m1", now, `{"n":1}`)
		body := change(h)
		status, answer := r.post("notes", h, body)
		require.Equal(t, http.StatusUnauthorized, status, name)
		require.Equal(t, "invalid signature", answer, name)
	}
	require.Empty(t, r.events)
}

func TestBadHeadersAreRefusedBeforeTheStoreIsRead(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	now := r.clock.Now()
	for name, tt := range map[string]struct{ header, value, want string }{
		"no ID":                 {"webhook-id", "", "are required"},
		"no time":               {"webhook-timestamp", "", "are required"},
		"no signature":          {"webhook-signature", "", "are required"},
		"a long ID":             {"webhook-id", strings.Repeat("a", 257), "too long"},
		"an ID with a space":    {"webhook-id", "a b", "printable ASCII"},
		"an ID with a letter é": {"webhook-id", "é", "printable ASCII"},
		"a time in words":       {"webhook-timestamp", now.Format(time.RFC3339), "not a number of seconds"},
		"an old time":           {"webhook-timestamp", strconv.FormatInt(now.Unix()-301, 10), "more than 5 minutes"},
		"a time to come":        {"webhook-timestamp", strconv.FormatInt(now.Unix()+301, 10), "more than 5 minutes"},
		"a time out of range":   {"webhook-timestamp", "-9223372036854775808", "more than 5 minutes"},
	} {
		h := r.signed(secretOf(1), "m1", now, `{}`)
		h.Set(tt.header, tt.value)
		status, answer := r.post("notes", h, `{}`)
		require.Equal(t, http.StatusBadRequest, status, name)
		require.Contains(t, answer, tt.want, name)
	}
	require.Zero(t, r.reads)
	for i, at := range []time.Time{now.Add(-5 * time.Minute), now.Add(5 * time.Minute)} {
		r.require(http.StatusOK, "stored", "notes", r.signed(secretOf(1), fmt.Sprintf("edge%d", i), at, `{}`), `{}`)
	}
}

func TestOnlyAJSONObjectOfAtMost256KiBIsStored(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	sign := func(body string) http.Header {
		return r.signed(secretOf(1), fmt.Sprintf("m%d", len(body)), r.clock.Now(), body)
	}
	for _, body := range []string{"", "null", "[{}]", `"a"`, "a=b", `{"a":1`, `{} {}`} {
		r.require(http.StatusBadRequest, "the payload is not a JSON object", "notes", sign(body), body)
	}
	status, answer := r.post("notes", sign(`{"n":1e400}`), `{"n":1e400}`)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, answer, "malformed payload")

	full := `{"a":"` + strings.Repeat("x", 256<<10-len(`{"a":""}`)) + `"}`
	r.require(http.StatusOK, "stored", "notes", sign(full), full)
	r.require(http.StatusRequestEntityTooLarge, "body too large", "notes", sign(full+" "), full+" ")
	require.Len(t, r.events, 1)
}

func TestANumberMustFitWhenItIsWrittenOutInFull(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	many := func(number string, n int) string {
		return `{"a":[` + strings.TrimSuffix(strings.Repeat(number+",", n), ",") + `]}`
	}
	for i, tt := range []struct {
		body string
		fits bool
	}{
		{`{"a":-12.50E+2,"b":[0,1e-400,1e308],"c":123456789012345678901234567890}`, true},
		{`{"a":1e-994}`, true},
		{`{"a":1e-995}`, false},
		{`{"a":1e-20000}`, false},
		{`{"a":1e-99999999999999999999}`, false},
		{`{"a":1e-9223372036854775808}`, false},
		{`{"a":0e9223372036854775807}`, false},
		{`{"a":0.` + strings.Repeat("1", 990) + `}`, true},
		{`{"a":0.` + strings.Repeat("1", 1000) + `}`, false},
		{many("1e-262", 1000), true},
		{many("1e-263", 1000), false},
		{`{"1e-20000":"1e-20000 \"1e-20000\\"}`, true},
		{`{"a":"\\","b":1e-20000}`, false},
	} {
		status, answer := r.post("notes", r.signed(secretOf(1), fmt.Sprintf("m%d", i), r.clock.Now(), tt.body), tt.body)
		if tt.fits {
			require.Equal(t, "stored", answer, i)
			continue
		}
		require.Equal(t, http.StatusBadRequest, status, i)
		require.Equal(t, "the payload holds a number that is too long", answer, i)
	}
}

func TestTheSenderTriesAgainWhenTheStoreFails(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	h := r.signed(secretOf(1), "m1", r.clock.Now(), `{}`)
	r.failing = true
	r.require(http.StatusInternalServerError, "could not store event", "notes", h, `{}`)
	r.failing, r.ingestErr = false, errStoreDown
	r.require(http.StatusInternalServerError, "could not store event", "notes", h, `{}`)
	r.ingestErr = xerrors.Errorf("store the event: %w", faucet.ErrUnknownSource)
	r.require(http.StatusUnauthorized, "invalid signature", "notes", h, `{}`)
	r.ingestErr = nil
	r.require(http.StatusOK, "stored", "notes", h, `{}`)
	require.NotContains(t, r.logs.String(), secretOf(1))

	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/webhook/notes", nil))
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
}

func TestWhatPostgresRefusesIsReplaced(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretOf(1))
	for i, tt := range []struct{ body, want string }{
		{`{"a":"x\u0000y"}`, `{"a":"x\ufffdy"}`},
		{`{"\u0000":1}`, `{"\ufffd":1}`},
		{`{"a":"\\u0000"}`, `{"a":"\\u0000"}`},
		{`{"a":"\\\u0000"}`, `{"a":"\\\ufffd"}`},
		{`{"a":"\ud83d\ude00"}`, `{"a":"\ud83d\ude00"}`},
		{`{"a":"\ud83d"}`, `{"a":"\ufffd"}`},
		{`{"a":"\ude00\ud83d"}`, `{"a":"\ufffd\ufffd"}`},
		{`{"a":"\ud83d\ud83d\ude00"}`, `{"a":"\ufffd\ud83d\ude00"}`},
		{`{"a":"\ud83d\n"}`, `{"a":"\ufffd\n"}`},
		{"{\"a\":\"\xff\"}", "{\"a\":\"\uFFFD\"}"},
	} {
		r.require(http.StatusOK, "stored", "notes", r.signed(secretOf(1), fmt.Sprintf("m%d", i), r.clock.Now(), tt.body), tt.body)
		require.Equal(t, tt.want, string(r.events[i].Data))
	}
}

func TestNewNamesWhatIsMissing(t *testing.T) {
	t.Parallel()
	_, err := inbound.New(inbound.Deps{})
	require.ErrorContains(t, err, "store")
}
