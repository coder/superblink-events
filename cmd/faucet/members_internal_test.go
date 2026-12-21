package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

func TestMembersConfigurationFailsClosed(t *testing.T) {
	t.Parallel()
	values := map[string]string{envMembersOrg: "coder#7", envMembersAppID: "31", envMembersKey: "not-a-key", envCronSecret: testCronSecret}
	for _, omit := range []string{envMembersOrg, envMembersAppID, envMembersKey, envCronSecret, ""} {
		_, err := loadConfig(func(name string) string {
			switch name {
			case envDatabaseURL:
				return "postgres://localhost/faucet"
			case envSecret:
				return testSecret
			case envPublicURL:
				return testOrigin
			case omit:
				return ""
			}
			return values[name]
		})
		require.Error(t, err)
		require.ErrorContains(t, err, envMembersKey)
		require.NotContains(t, err.Error(), values[envMembersKey])
	}
}

func TestMembersCronPublishesOnlyACompleteRoster(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/coder/installation":
			_, _ = io.WriteString(w, `{"id":2,"account":{"type":"Organization","login":"coder","id":7},"permissions":{"members":"read"}}`)
		case "/app/installations/2/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"test-only","permissions":{"members":"read"}}`)
		case "/orgs/coder/members":
			if fail.Load() {
				http.Error(w, "private response", http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `[{"id":9}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	getenv, store := newClientsDatabase(t)
	settings := map[string]string{envSecret: testSecret, envPublicURL: testOrigin, envAPIURL: github.URL, envCronSecret: testCronSecret, envMembersOrg: "coder#7", envMembersAppID: "31", envMembersKey: base64.StdEncoding.EncodeToString(encoded)}
	cfg, err := loadConfig(func(k string) string {
		if v, ok := settings[k]; ok {
			return v
		}
		return getenv(k)
	})
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "coder"}, cfg.memberOrg)
	cron := cronRoutes{secret: []byte(cfg.cronSecret), members: cfg.members, memberStore: store}
	call := func(enabled, auth bool, want int) {
		t.Helper()
		r := chi.NewRouter()
		c := cron
		if !enabled {
			c.members = nil
		}
		c.mount(r)
		request := httptest.NewRequest(http.MethodGet, "/cron/members", nil)
		if auth {
			request.Header.Set("Authorization", "Bearer "+testCronSecret)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, request)
		require.Equal(t, want, rr.Code)
		require.NotContains(t, rr.Body.String(), "private response")
		if want == http.StatusOK {
			require.Contains(t, rr.Body.String(), `"members":1`)
		}
	}
	call(true, false, http.StatusUnauthorized)
	call(false, true, http.StatusServiceUnavailable)
	call(true, true, http.StatusOK)
	fail.Store(true)
	call(true, true, http.StatusInternalServerError)
	ctx := t.Context()
	_, _, err = store.InsertEvent(ctx, faucet.Event{Source: "github", DeliveryID: "one", RepoID: 42, OwnerID: 7, Type: "pr.opened", Data: []byte(`{"sender_id":9}`)})
	require.NoError(t, err)
	page, err := store.PollEvents(ctx, faucet.PollQuery{EventFilter: faucet.EventFilter{Target: faucet.RepoTarget(42), Fields: []faucet.FieldFilter{{Field: "sender_member_of", Values: []string{"7"}, Types: []string{"pr.opened"}}}}, Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
}

func TestMembershipGrantCanBeAddedAndRemovedWithoutChangingRepositoryAccess(t *testing.T) {
	t.Parallel()
	getenv, store := newClientsDatabase(t)
	_, _, err := clients(t, getenv, "create", "-resource", "https://faucet.example.com/github/mcp", "-no-secret", "-grant", "repo:coder/coder", "-grant", "members:7", "triage")
	require.NoError(t, err)
	client, err := store.Client(t.Context(), "triage")
	require.NoError(t, err)
	require.Equal(t, []string{"repo:coder/coder", "members:7"}, client.Grants)
	_, _, err = clients(t, getenv, "update", "triage", "-grant", "repo:coder/coder")
	require.NoError(t, err)
	client, err = store.Client(t.Context(), "triage")
	require.NoError(t, err)
	require.Equal(t, []string{"repo:coder/coder"}, client.Grants)
}
