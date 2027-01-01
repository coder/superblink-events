package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"cdr.dev/slog/v3"
	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/membership"
	"github.com/coder/superblink-events/faucet/oauth"
	"github.com/coder/superblink-events/faucet/redelivery"
)

// cronTimeout keeps a run inside the server's write deadline.
const cronTimeout = 25 * time.Second

// cronRoutes serves the jobs that Vercel Cron triggers with GET and
// Authorization: Bearer $CRON_SECRET.
type cronRoutes struct {
	// secret is CRON_SECRET. Empty means the routes answer 503 and run nothing.
	secret    []byte
	svc       *faucet.Service
	retention time.Duration
	// delivers says whether the service has webhook delivery.
	delivers bool
	// redeliverer is nil when redelivery is off.
	redeliverer *redelivery.Runner
	members     *membership.Syncer
	memberStore membership.Store
	login       *oauth.Server
	sources     sourceSecretPurger
	clock       quartz.Clock
	logger      slog.Logger
}

// sourceSecretPurger deletes the secrets of webhook sources that a rotation
// replaced and whose time is over. pgstore.Store is one.
type sourceSecretPurger interface {
	PurgeSourceSecrets(ctx context.Context, now time.Time) (int64, error)
}

func (c cronRoutes) mount(r chi.Router) {
	r.Get("/cron/purge", c.guard(c.purge))
	r.Get("/cron/deliver", c.guard(c.deliver))
	r.Get("/cron/redeliver", c.guard(c.redeliver))
	r.Get("/cron/members", c.guard(c.syncMembers))
}

// guard runs next only for the right secret. Both sides are hashed first, so
// the comparison takes the same time whatever the guess is and whatever the
// secret's length. A refusal never says which part was wrong.
func (c cronRoutes) guard(next http.HandlerFunc) http.HandlerFunc {
	want := sha256.Sum256(c.secret)
	return func(w http.ResponseWriter, r *http.Request) {
		if len(c.secret) == 0 {
			http.Error(w, "cron is not configured", http.StatusServiceUnavailable)
			return
		}
		token, ok := bearerToken(r.Header.Get("Authorization"))
		got := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			unauthorized(w, "Bearer")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), cronTimeout)
		defer cancel()
		w.Header().Set("Cache-Control", "no-store")
		next(w, r.WithContext(ctx))
	}
}

func (c cronRoutes) purge(w http.ResponseWriter, r *http.Request) {
	res, err := c.svc.Purge(r.Context(), c.clock.Now().Add(-c.retention))
	if err != nil {
		c.logger.Error(r.Context(), "cron purge failed", slog.Error(err))
		http.Error(w, "purge failed", http.StatusInternalServerError)
		return
	}
	tokens, err := c.login.Purge(r.Context())
	if err != nil {
		c.logger.Error(r.Context(), "cron purge of the login server failed", slog.Error(err))
		http.Error(w, "purge failed", http.StatusInternalServerError)
		return
	}
	secrets, err := c.sources.PurgeSourceSecrets(r.Context(), c.clock.Now())
	if err != nil {
		c.logger.Error(r.Context(), "cron purge of the secrets of webhook sources failed", slog.Error(err))
		http.Error(w, "purge failed", http.StatusInternalServerError)
		return
	}
	if secrets > 0 {
		c.logger.Info(r.Context(), "replaced secrets of webhook sources deleted", slog.F("count", secrets))
	}
	writeJSON(w, struct {
		Deleted              int64 `json:"deleted"`
		PurgedThrough        int64 `json:"purged_through"`
		ExpiredSubscriptions int64 `json:"expired_subscriptions"`
		EndedDeliveries      int64 `json:"ended_deliveries"`
		RawEventsCleared     int64 `json:"raw_events_cleared"`
		RawEventsDeleted     int64 `json:"raw_events_deleted"`
		ExpiredLeases        int64 `json:"expired_leases"`
		RawFailures          int64 `json:"raw_failures"`
		ExpiredAccessTokens  int64 `json:"expired_access_tokens"`
		ExpiredAuthRequests  int64 `json:"expired_auth_requests"`
		EndedSessions        int64 `json:"ended_sessions"`
		UnusedConnections    int64 `json:"unused_connections"`
		UnusedAccessChecks   int64 `json:"unused_access_checks"`
	}{
		res.Deleted, res.PurgedThrough, res.ExpiredSubscriptions, res.EndedDeliveries,
		res.Raw.Cleared, res.Raw.Deleted, res.Raw.ExpiredLeases, res.RawFailures,
		tokens.ExpiredAccessTokens, tokens.ExpiredAuthRequests, tokens.EndedSessions, tokens.UnusedConnections, tokens.UnusedAccessChecks,
	})
}

func (c cronRoutes) deliver(w http.ResponseWriter, r *http.Request) {
	if !c.delivers {
		http.Error(w, "delivery is not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := c.svc.DeliverDue(r.Context())
	if err != nil {
		c.logger.Error(r.Context(), "cron delivery failed", slog.Error(err))
		http.Error(w, "delivery failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, struct {
		Enqueued               int                         `json:"enqueued"`
		Gaps                   int                         `json:"gaps"`
		GapsSent               int                         `json:"gaps_sent"`
		GapsFailed             int                         `json:"gaps_failed"`
		GapsLapsed             int                         `json:"gaps_lapsed"`
		Claimed                int                         `json:"claimed"`
		Sent                   int                         `json:"sent"`
		Delivered              int                         `json:"delivered"`
		Retried                int                         `json:"retried"`
		GaveUp                 map[faucet.GiveUpReason]int `json:"gave_up"`
		Superseded             int                         `json:"superseded"`
		PreviousSecretsCleared int                         `json:"previous_secrets_cleared"`
		Incomplete             bool                        `json:"incomplete"`
		RawFailures            int                         `json:"raw_failures"`
	}{res.Enqueued, res.Gaps, res.GapsSent, res.GapsFailed, res.GapsLapsed, res.Claimed, res.Sent, res.Delivered, res.Retried, res.GaveUp, res.Superseded, res.PreviousSecretsCleared, res.Incomplete, res.RawFailures})
}

// redeliver answers with the counts of the run, also when the run failed: the
// run records each outcome as it makes it, and the reply must count them all.
// A failed run is a 500 with an error member that names nothing, because the
// error can carry a host or a cursor. The log has it.
func (c cronRoutes) redeliver(w http.ResponseWriter, r *http.Request) {
	if c.redeliverer == nil {
		http.Error(w, "redelivery is not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := c.redeliverer.Run(r.Context())
	status, failure := http.StatusOK, ""
	if err != nil {
		c.logger.Error(r.Context(), "cron redelivery failed", slog.Error(err))
		status, failure = http.StatusInternalServerError, "redelivery failed"
	}
	type gaveUp struct {
		Limit   int `json:"limit"`
		Expired int `json:"expired"`
	}
	writeJSONStatus(w, status, struct {
		Busy      bool   `json:"busy"`
		Pages     int    `json:"pages"`
		Attempts  int    `json:"attempts"`
		Tracked   int    `json:"tracked"`
		Asked     int    `json:"asked"`
		Recovered int    `json:"recovered"`
		GaveUp    gaveUp `json:"gave_up"`
		Gaps      int    `json:"gaps"`
		Pending   int    `json:"pending"`
		Ranges    int    `json:"ranges"`
		Error     string `json:"error,omitempty"`
	}{res.Busy, res.Pages, res.Attempts, res.Tracked, res.Asked, res.Recovered, gaveUp{res.GaveUpLimit, res.GaveUpExpired}, res.Gaps, res.Pending, res.Ranges, failure})
}

func (c cronRoutes) syncMembers(w http.ResponseWriter, r *http.Request) {
	if c.members == nil {
		http.Error(w, "membership sync is not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := c.members.Sync(r.Context(), c.memberStore)
	if err != nil {
		c.logger.Error(r.Context(), "cron membership sync failed", slog.Error(err))
		http.Error(w, "membership sync failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, struct {
		CheckedAt time.Time `json:"checked_at"`
		Members   int       `json:"members"`
	}{res.CheckedAt, res.Members})
}

func writeJSON(w http.ResponseWriter, v any) { writeJSONStatus(w, http.StatusOK, v) }

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
