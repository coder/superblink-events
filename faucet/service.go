package faucet

import (
	"bytes"
	"context"
	"net/http"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/quartz"
)

const minSecretBytes = 16

// Deps are the collaborators a Service needs.
type Deps struct {
	Store Store
	// Secret is the GitHub webhook secret and the HMAC key. Never log or return it.
	Secret []byte
	Logger slog.Logger
	// Authorizer decides which repositories a caller may wait on.
	Authorizer Authorizer
	// ServiceGrants decides which owners, or whether every repository, a
	// service may read. Nil refuses every owner and all target.
	ServiceGrants ServiceGrants
	// SourceAccess decides who may read which webhook source, for the
	// servers that RegisterSource sets up. Nil refuses every source.
	SourceAccess SourceAccess
	// MemberOrg enables private membership filters for this organization's
	// PR events. The store must match membership by ID and enforce the
	// service grant on subscription writes and revocation, as pgstore does.
	MemberOrg Owner
	// PrincipalFrom returns the caller the host application authenticated for
	// this request. An error denies the request. It reads the context that
	// go-sdk gives the handler. In stateful mode that is the context of the
	// request that opened the session, not of each request, so a stateful host
	// must keep the principal in its session. Serve stateless as cmd/faucet does.
	PrincipalFrom func(context.Context) (Principal, error)
	Clock         quartz.Clock
	// Webhook turns on webhook delivery: events/subscribe, events/unsubscribe
	// and the webhook mode in events/list. Nil leaves it off, and
	// events/subscribe then answers Unsupported.
	Webhook *WebhookDeps
	// RawStore keeps the raw events, github.<event>: the GitHub events that
	// no typed family stores, kept only while a live webhook subscription or
	// poll lease wants them. It must be backed by the same database as Store.
	// Nil leaves raw events off.
	RawStore RawStore
	// RawEvents are the GitHub events, such as "push", that the service offers
	// raw. Each must be one of RawEventNames, and they need a RawStore. Empty
	// offers none: events/list then offers the typed names only, and the
	// webhook handler ignores the other events. A RawStore without RawEvents
	// still delivers and purges what it holds.
	RawEvents []string
	// RecordRepositories makes every signed delivery that names a repository
	// record it in the store (Store.RecordRepository), so a host that checks
	// services by repo grants can find a granted repository's ID. A failed
	// write is logged, and the delivery goes on.
	RecordRepositories bool
	// Redelivered reports whether faucet's redelivery asked GitHub to send
	// the delivery of this ID again. Such a rename or transfer can come after
	// a newer one, so it changes no name that GitHub did not confirm.
	// RecordRepositories needs it: pgstore.Store.Redelivered, or a func that
	// answers false when the host runs no redelivery.
	Redelivered func(ctx context.Context, deliveryID string) (bool, error)
	// GitHubAPIURL is GitHub's REST API, such as https://api.github.com,
	// which RecordRepositories needs. Before a delivery changes the login of
	// an account or the names of a repository that the store holds, faucet
	// asks it, with no token, for the names that GitHub gives them now.
	GitHubAPIURL string
	// GitHubClient sends those requests. Nil uses http.DefaultClient. The
	// requests of one delivery end 4 seconds after the first one starts.
	GitHubClient *http.Client
	// MaxWaitsPerLogin caps how many calls of the wait tools one login
	// holds open at once in this process, so a client that opens waits and
	// drops its connection cannot pile them up. Zero means 10. A negative value
	// removes the cap. The call over the cap fails at once.
	MaxWaitsPerLogin int
	// MaxPollsPerLogin caps how many events/poll calls one login runs at once
	// in this process, so one login cannot hold every connection of the
	// store. Zero means 5. A negative value removes the cap. The call over the
	// cap fails at once with a resource exhausted error.
	MaxPollsPerLogin int
}

type WebhookDeps struct {
	// Key seals subscriber secrets in the store.
	Key WebhookKey
	// Callbacks verifies a callback URL inside events/subscribe, before
	// anything is stored. NewCallbackAllowlist is the one that makes no
	// request.
	Callbacks CallbackVerifier
	// AllowInsecureLoopback accepts callback URLs on loopback hosts, over http
	// too. It exists for tests. Production hosts leave it false.
	AllowInsecureLoopback bool
	// Client sends the events that DeliverDue delivers. Build it with
	// NewHTTPClient: a client without its checks lets a subscriber aim the
	// request at an address inside your network. Nil uses NewHTTPClient with
	// AllowInsecureLoopback as set here.
	Client *http.Client
	// MaxWorkersPerOrigin is how many of the 8 workers of one DeliverDue call
	// send to one callback origin at a time. Zero means 2, so that an endpoint
	// that stalls cannot hold up the others. A negative value removes the cap,
	// for a host whose subscribers all call back to one origin.
	MaxWorkersPerOrigin int
	// SendOnIngest makes the webhook handler that stored an event send the
	// deliveries that it queued before it answers GitHub: at most 8, each
	// started in the first second of the request, in a run that ends 8
	// seconds after the request arrived. For a typed event it queues every
	// event that the subscriptions have not read yet, so in a burst it can
	// queue other requests' events, and none of its own when another request
	// queued them first. DeliverDue still sends what that run did not, and the
	// retries. The answer then waits for the sends. False leaves every send to
	// DeliverDue.
	SendOnIngest bool
}

// Service turns GitHub webhooks into stored events and serves them to waiters.
type Service struct {
	store         Store
	raw           RawStore
	rawOffered    []*rawEntry
	secret        []byte
	logger        slog.Logger
	authorizer    Authorizer
	grants        ServiceGrants
	sources       SourceAccess
	memberOrg     Owner
	principalFrom func(context.Context) (Principal, error)
	clock         quartz.Clock
	webhook       *webhookState
	recordRepos   bool
	redelivered   func(ctx context.Context, deliveryID string) (bool, error)
	names         *githubNames
	waits         *loginLimiter
	polls         *loginLimiter
	// delivery are the delivery modes that events/list names.
	delivery []string
	listed   []eventDescriptor
}

// New returns a Service for d. It starts no goroutines.
func New(d Deps) (*Service, error) {
	switch {
	case d.Store == nil:
		return nil, xerrors.New("store is required")
	case len(d.Secret) < minSecretBytes:
		return nil, xerrors.Errorf("secret must be at least %d bytes", minSecretBytes)
	case d.Authorizer == nil:
		return nil, xerrors.New("authorizer is required")
	case d.MemberOrg != (Owner{}) && d.MemberOrg.Validate() != nil:
		return nil, xerrors.New("membership filters need an organization login and ID")
	case d.PrincipalFrom == nil:
		return nil, xerrors.New("principal source is required")
	case d.Clock == nil:
		return nil, xerrors.New("clock is required")
	case len(d.RawEvents) > 0 && d.RawStore == nil:
		return nil, xerrors.New("raw events need a RawStore")
	case d.RecordRepositories && d.Redelivered == nil:
		return nil, xerrors.New("recording repositories needs Redelivered: pgstore.Store.Redelivered, or a func that answers false when the host runs no redelivery")
	}
	offered, err := offeredRawEntries(d.RawEvents)
	if err != nil {
		return nil, xerrors.Errorf("raw events: %w", err)
	}
	var names *githubNames
	if d.RecordRepositories {
		if names, err = newGitHubNames(d.GitHubAPIURL, d.GitHubClient, d.Clock); err != nil {
			return nil, xerrors.Errorf("recording repositories needs GitHubAPIURL: %w", err)
		}
	}
	svc := &Service{
		store:         d.Store,
		raw:           d.RawStore,
		rawOffered:    offered,
		secret:        bytes.Clone(d.Secret),
		logger:        d.Logger,
		authorizer:    d.Authorizer,
		grants:        d.ServiceGrants,
		sources:       d.SourceAccess,
		memberOrg:     d.MemberOrg,
		principalFrom: d.PrincipalFrom,
		clock:         d.Clock,
		recordRepos:   d.RecordRepositories,
		redelivered:   d.Redelivered,
		names:         names,
		waits:         newLoginLimiter(d.MaxWaitsPerLogin, defaultMaxWaitsPerLogin),
		polls:         newLoginLimiter(d.MaxPollsPerLogin, defaultMaxPollsPerLogin),
	}
	svc.delivery = []string{deliveryPoll}
	if d.Webhook != nil {
		if svc.webhook, err = newWebhookState(*d.Webhook, d.Clock, d.Logger); err != nil {
			return nil, xerrors.Errorf("webhook: %w", err)
		}
		svc.delivery = []string{deliveryPoll, deliveryWebhook}
	}
	svc.listed = append(describeEvents(svc.delivery), describeRawEvents(offered, svc.delivery)...)
	return svc, nil
}
