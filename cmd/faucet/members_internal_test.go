package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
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
	settings := map[string]string{
		envDatabaseURL: "postgres://localhost/faucet", envSecret: testSecret, envPublicURL: testOrigin,
		envAPIURL: github.URL, envCronSecret: loginCronSecret, envMembersOrg: "coder#7",
		envMembersAppID: "31", envMembersKey: base64.StdEncoding.EncodeToString(encoded),
	}
	cfg, err := loadConfig(func(k string) string { return settings[k] })
	require.NoError(t, err)
	srv := newLoginServer(t, func(c *loginConfig) {
		c.githubAPI, c.members, c.memberOrg = cfg.githubAPI, cfg.members, cfg.memberOrg
	})
	ctx := t.Context()
	syncMembers := func(auth bool, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/cron/members", nil)
		require.NoError(t, err)
		if auth {
			req.Header.Set("Authorization", "Bearer "+cfg.cronSecret)
		}
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, resp.StatusCode)
		require.NotContains(t, string(body), "private response")
		if want == http.StatusOK {
			require.Contains(t, string(body), `"members":1`)
		}
	}
	syncMembers(false, http.StatusUnauthorized)
	syncMembers(true, http.StatusOK)
	fail.Store(true)
	syncMembers(true, http.StatusInternalServerError)

	// The failed refresh must leave the complete roster in effect. GitHub
	// reports the same association for the private member and the outsider.
	for id, login := range map[int64]string{8: "outsider", 9: "private-member"} {
		var payload map[string]any
		require.NoError(t, json.Unmarshal(recordedPayload(t, "pull_request_opened"), &payload))
		payload["repository"] = map[string]any{
			"id": 42, "name": "project", "full_name": "coder/project",
			"owner": map[string]any{"id": 7, "login": "coder", "type": "Organization"},
		}
		pr := payload["pull_request"].(map[string]any)
		pr["author_association"] = "CONTRIBUTOR"
		pr["user"] = map[string]any{"id": id, "login": login}
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		srv.post(t, "pull_request", login, body)
	}
	secret := srv.client(t, "watcher", "/github/mcp", bothScopes, "repo:coder/project", "members:7")
	session, err := srv.connectService(ctx, t, "/github/mcp", "watcher", secret)
	require.NoError(t, err)
	res, err := call(ctx, session, "coder/project", map[string]any{
		"types": []string{"pr.activity"}, "author_member_of": []string{"coder"}, "timeout_s": 1,
	})
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(t, res))
	var out struct {
		Events []struct {
			Data map[string]any `json:"data"`
		} `json:"events"`
	}
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Events, 1)
	require.EqualValues(t, 9, out.Events[0].Data["author_id"])
	require.NotContains(t, out.Events[0].Data, "author_member_of")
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
