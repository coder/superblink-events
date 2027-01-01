package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth/extauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/sloghuman"
	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/membership"
	"github.com/coder/superblink-events/faucet/oauth"
	"github.com/coder/superblink-events/faucet/pgstore"
	"github.com/coder/superblink-events/internal/pgtest"
)

// loginServer is faucet as run() builds it with FAUCET_PUBLIC_URL set to the
// server's own URL, over a scratch database.
type loginServer struct {
	*httptest.Server
	db    *sql.DB
	store *pgstore.Store
	svc   *faucet.Service
	logs  *syncBuffer
}

// loginConfig is what newLoginServer changes from its defaults.
type loginConfig struct {
	webhook   *faucet.WebhookDeps
	members   *membership.Syncer
	memberOrg faucet.Owner
	// logins wraps the store that the login server reads.
	logins func(*pgstore.Store) loginStore
	// rawEvents are the events that the server offers raw, push without it.
	rawEvents []string
	// accounts are the logins that GitHub gives accounts by ID now.
	accounts map[int64]string
	// githubAPI replaces the API that newGitHubNames serves for accounts.
	githubAPI string
	// maxOpenConns caps the database pool, as main does. Zero leaves it open.
	maxOpenConns int
}

// newGitHubNames serves the GitHub API that faucet asks, with no token, for
// the login of an account: accounts by ID, and 404 for any other account and
// any repository, as GitHub answers for a private one.
func newGitHubNames(t *testing.T, accounts map[int64]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id int64
		login, ok := "", false
		if _, err := fmt.Sscanf(r.URL.Path, "/user/%d", &id); err == nil && r.Header.Get("Authorization") == "" {
			login, ok = accounts[id]
		}
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found","status":"404"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "login": login, "type": "Organization"})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func newLoginServer(t *testing.T, configure ...func(*loginConfig)) *loginServer {
	t.Helper()
	cfg := loginConfig{rawEvents: []string{"push"}}
	for _, c := range configure {
		c(&cfg)
	}
	adminURL := pgtest.URL(t)
	db := newScratchDatabase(t, adminURL)
	if cfg.maxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.maxOpenConns)
	}
	require.NoError(t, pgstore.Migrate(context.Background(), db))
	store := pgstore.New(db)
	githubAPI := cfg.githubAPI
	if githubAPI == "" {
		githubAPI = newGitHubNames(t, cfg.accounts)
	}

	srv := httptest.NewUnstartedServer(nil)
	publicURL, err := parseOrigin("http://" + srv.Listener.Addr().String())
	require.NoError(t, err)
	clock := quartz.NewReal()
	logs := &syncBuffer{}
	logger := slog.Make(sloghuman.Sink(logs)).Leveled(slog.LevelDebug)
	var logins loginStore = store
	if cfg.logins != nil {
		logins = cfg.logins(store)
	}
	tokens, login, checks, err := newLogin(publicURL, nil, logins, nil, clock, logger)
	require.NoError(t, err)
	svc, _, err := newServices(config{
		secret: testSecret, publicURL: publicURL, webhook: cfg.webhook, rawEvents: cfg.rawEvents, githubAPI: githubAPI,
		memberOrg: cfg.memberOrg,
	}, store, checks, clock, logger)
	require.NoError(t, err)
	cron := cronRoutes{
		secret: []byte(loginCronSecret), svc: svc, retention: 24 * time.Hour, login: login, sources: store, clock: clock, logger: logger,
		members: cfg.members, memberStore: store,
	}
	sources, err := newSourceReceiver(cfg.webhook, store, svc, clock, logger)
	require.NoError(t, err)
	srv.Config.Handler = newRouter(svc, sources, tokens, login, cron, logger)
	srv.Start()
	t.Cleanup(srv.Close)
	return &loginServer{Server: srv, db: db, store: store, svc: svc, logs: logs}
}

// client stores a client that an operator made for the endpoint at path,
// granted grants, and returns its secret.
func (s *loginServer) client(t *testing.T, id, path string, scopes []faucet.Scope, grants ...string) string {
	t.Helper()
	bound, err := oauth.BindGrants(context.Background(), s.store, grants)
	require.NoError(t, err)
	c, secret, err := oauth.NewClient(id, s.URL+path, scopes, bound, time.Now())
	require.NoError(t, err)
	require.NoError(t, s.store.InsertClient(context.Background(), c))
	return secret
}

// deliver posts the workflow_run fixture of octo-org/octo-repo, signed, as
// GitHub does.
func (s *loginServer) deliver(t *testing.T, delivery string) {
	t.Helper()
	body, err := os.ReadFile("../../faucet/testdata/workflow_run_completed.json")
	require.NoError(t, err)
	s.post(t, "workflow_run", delivery, body)
}

// post posts body as a delivery of event, signed as GitHub does, and needs a
// 200.
func (s *loginServer) post(t *testing.T, event, delivery string, body []byte) {
	t.Helper()
	s.postAnswered(t, event, delivery, body, http.StatusOK)
}

// postAnswered posts a signed delivery and requires that faucet answers it
// with status.
func (s *loginServer) postAnswered(t *testing.T, event, delivery string, body []byte, status int) {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(testSecret))
	_, _ = mac.Write(body)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.URL+"/webhook/github", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	resp, err := s.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, status, resp.StatusCode)
}

// connectService connects to the endpoint at path as go-sdk's client
// credentials handler does, with only the URL, the client ID and the secret.
func (s *loginServer) connectService(ctx context.Context, t *testing.T, path, id, secret string) (*mcp.ClientSession, error) {
	t.Helper()
	handler, err := extauth.NewClientCredentialsHandler(&extauth.ClientCredentialsHandlerConfig{
		Credentials: &oauthex.ClientCredentials{ClientID: id, ClientSecretAuth: &oauthex.ClientSecretAuth{ClientSecret: secret}},
		HTTPClient:  s.Client(),
	})
	require.NoError(t, err)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "service-agent", Version: "0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: s.URL + path, HTTPClient: s.Client(), OAuthHandler: handler, DisableStandaloneSSE: true,
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = session.Close() })
	}
	return session, err
}

func (s *loginServer) get(t *testing.T, path string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, s.URL+path, nil)
	require.NoError(t, err)
	resp, err := s.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, body
}

var bothScopes = []faucet.Scope{faucet.ScopeEventsRead, faucet.ScopeEventsSubscribe}

const loginCronSecret = "cron-secret-0123456789abcdef"

// An access token is worth nothing once it expires, so the purge deletes it.
func TestThePurgeDeletesExpiredAccessTokens(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	ctx := context.Background()
	token := func(name string, expires time.Time) oauth.AccessToken {
		return oauth.AccessToken{
			Hash: oauth.HashToken(name), ExpiresAt: expires, Scopes: bothScopes,
			Resource: srv.URL + "/github/mcp", SubjectKind: oauth.SubjectService, Subject: "ci-watcher",
		}
	}
	expired, live := token("fct_expired", time.Now().Add(-time.Minute)), token("fct_live", time.Now().Add(time.Hour))
	for _, at := range []oauth.AccessToken{expired, live} {
		require.NoError(t, srv.store.InsertAccessToken(ctx, at))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/cron/purge", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+loginCronSecret)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var reply map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&reply))
	require.EqualValues(t, 1, reply["expired_access_tokens"])
	for _, count := range []string{"expired_auth_requests", "ended_sessions", "unused_connections", "unused_access_checks"} {
		require.EqualValues(t, 0, reply[count], count)
	}

	_, err = srv.store.AccessToken(ctx, expired.Hash)
	require.ErrorIs(t, err, oauth.ErrUnknownToken)
	_, err = srv.store.AccessToken(ctx, live.Hash)
	require.NoError(t, err)
}

// A service agent logs in with the client credentials that an operator made,
// and no GitHub token. go-sdk's handler finds faucet's login server from the
// 401, sends no resource and asks for every scope of the challenge.
func TestAServiceLogsInWithClientCredentialsAloneAndWaitsForAnEvent(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	secret := srv.client(t, "ci-watcher", "/github/mcp", []faucet.Scope{faucet.ScopeEventsRead}, "repo:octo-org/octo-repo")
	srv.deliver(t, "d-1")

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	session, err := srv.connectService(ctx, t, "/github/mcp", "ci-watcher", secret)
	require.NoError(t, err)
	res, err := call(ctx, session, "octo-org/octo-repo", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(t, res))
	var out struct {
		Events []struct {
			Type   string `json:"type"`
			RepoID int64  `json:"repo_id"`
		} `json:"events"`
	}
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Events, 1)
	require.Equal(t, int64(300029405), out.Events[0].RepoID)
	requireNoTokenPiece(t, srv.logs.String(), []string{secret})
}

// The /mcp alias is its own resource with its own metadata document, so
// go-sdk's check that the document names the URL it called passes.
func TestTheMCPAliasHasItsOwnDiscovery(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	for _, path := range mcpPaths {
		prm, err := oauthex.GetProtectedResourceMetadata(ctx, srv.URL+"/.well-known/oauth-protected-resource"+path, srv.URL+path, srv.Client())
		require.NoError(t, err, path)
		require.Equal(t, []string{srv.URL}, prm.AuthorizationServers)
		require.Equal(t, []string{"events:read", "events:subscribe"}, prm.ScopesSupported)

		status, header, body := srv.get(t, "/.well-known/oauth-protected-resource"+path)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "*", header.Get("Access-Control-Allow-Origin"), "a browser client may read it")
		require.JSONEq(t, `{"resource":"`+srv.URL+path+`","authorization_servers":["`+srv.URL+`"],"scopes_supported":["events:read","events:subscribe"]}`, string(body))
	}
	status, _, body := srv.get(t, "/.well-known/oauth-authorization-server")
	require.Equal(t, http.StatusOK, status)
	var meta map[string]any
	require.NoError(t, json.Unmarshal(body, &meta))
	require.Equal(t, srv.URL, meta["issuer"])
	require.Equal(t, srv.URL+"/oauth/token", meta["token_endpoint"])
	require.Equal(t, srv.URL+"/oauth/authorize", meta["authorization_endpoint"])
	status, _, body = srv.get(t, "/oauth/authorize?response_type=code")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), "unsupported_response_type")

	secret := srv.client(t, "old-agent", "/mcp", bothScopes, "repo:octo-org/octo-repo")
	srv.deliver(t, "d-1")
	session, err := srv.connectService(ctx, t, "/mcp", "old-agent", secret)
	require.NoError(t, err)
	res, err := call(ctx, session, "octo-org/octo-repo", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(t, res))

	_, err = srv.connectService(ctx, t, "/github/mcp", "old-agent", secret)
	require.Error(t, err, "a client's tokens are for its one resource")
}

func TestEvery401NamesTheMetadataOfItsPath(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	for _, path := range mcpPaths {
		ts := &testServer{Server: srv.Server, mcpPath: path}
		want := `Bearer resource_metadata="` + srv.URL + `/.well-known/oauth-protected-resource` + path + `", scope="events:read events:subscribe"`
		for _, header := range []string{"", "Bearer", "Basic YWxpY2U6c2VjcmV0", "Bearer ghp_stale0123456789abcdefghijklmnopqrstu", "Bearer fct_unknown", "Bearer " + newFaucetToken(t, "fct_")} {
			status, challenge, body := rawPost(t, ts, header)
			require.Equal(t, http.StatusUnauthorized, status, "%s %q", path, header)
			require.Equal(t, want, challenge, "%s %q", path, header)
			require.Equal(t, "unauthorized\n", body)
		}
	}
}

func TestAServiceIsCheckedByItsGrantsAndTheReposThatDeliveriesNamed(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	secret := srv.client(t, "ci-watcher", "/github/mcp", bothScopes, "repo:octo-org/octo-repo", "repo:octo-org/next")
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	session, err := srv.connectService(ctx, t, "/github/mcp", "ci-watcher", secret)
	require.NoError(t, err)

	res, err := call(ctx, session, "octo-org/octo-repo", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.NoError(t, err)
	require.True(t, res.IsError, "no delivery has named the repository yet")
	require.Contains(t, toolText(t, res), "Superblink Events has received no webhook delivery from octo-org/octo-repo yet")

	srv.deliver(t, "d-1")
	res, err = call(ctx, session, "Octo-Org/Octo-Repo", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(t, res))

	res, err = call(ctx, session, "octo-org/other", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, toolText(t, res), "no grant of this service names octo-org/other")
}

// A client made for another server's endpoint gets no token here, and the
// server logs a warning that names the client and the endpoint.
func TestAClientForAnotherServerGetsNoToken(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	c, secret, err := oauth.NewClient("elsewhere", "https://faucet.example.com/github/mcp", bothScopes, []string{"repo:octo-org/octo-repo"}, time.Now())
	require.NoError(t, err)
	require.NoError(t, srv.store.InsertClient(context.Background(), c))
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	_, err = srv.connectService(ctx, t, "/github/mcp", "elsewhere", secret)
	require.ErrorContains(t, err, "which this server does not serve")
	requireLoggedAt(t, srv.logs.String(), "a client is for an endpoint that this server does not serve", "[warn]")
}

func TestDisablingAClientFailsItsTokenOnTheNextRequest(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	secret := srv.client(t, "ci-watcher", "/github/mcp", bothScopes, "repo:octo-org/octo-repo")
	srv.deliver(t, "d-1")
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	session, err := srv.connectService(ctx, t, "/github/mcp", "ci-watcher", secret)
	require.NoError(t, err)
	_, err = call(ctx, session, "octo-org/octo-repo", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.NoError(t, err)

	_, err = srv.store.DisableClient(ctx, "ci-watcher", time.Now())
	require.NoError(t, err)
	_, err = call(ctx, session, "octo-org/octo-repo", map[string]any{"cursor": "v2.0", "timeout_s": 1})
	require.Error(t, err, "the next request is refused, and the handler gets no new token")
}

// A client computes the resource from the URL it was given, byte for
// byte, so faucet refuses to start with a public URL in any other form.
func TestLoadConfigTakesThePublicURLOnlyInTheFormAClientComputes(t *testing.T) {
	t.Parallel()
	load := func(publicURL string) (config, error) {
		return loadConfig(func(name string) string {
			return map[string]string{envDatabaseURL: "postgres://localhost/faucet", envSecret: testSecret, envPublicURL: publicURL}[name]
		})
	}
	_, err := load("")
	require.ErrorContains(t, err, envPublicURL+" is required", "every caller logs in at the public URL, so the server needs it")

	for _, good := range []string{"https://faucet.example.com", "https://faucet.example.com:8443", "http://127.0.0.1:8080", "http://localhost:3000"} {
		cfg, err := load(good)
		require.NoError(t, err, good)
		require.Equal(t, good, cfg.publicURL.String())
	}
	for _, bad := range []string{
		"https://faucet.example.com/", "https://faucet.example.com/api", "http://faucet.example.com", "https://Faucet.example.com",
		"https://faucet.example.com:443", "https://faucet.example.com.", "faucet.example.com", "https://faucet.example.com?x=1",
	} {
		_, err := load(bad)
		require.ErrorContains(t, err, envPublicURL, bad)
	}
}

// A client ID that no client can have, such as one with a NUL byte or a byte
// that is not UTF-8, which Postgres refuses to compare, is a failed client
// authentication, not a server error.
func TestATokenRequestWithAnImpossibleClientIDIsUnauthorized(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	for _, credentials := range []string{"a%00b:secret", "%ff:secret", "ci%2Fwatcher:secret", "%E2%82%AC:secret"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/oauth/token", strings.NewReader("grant_type=client_credentials"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials)))
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s: %s", credentials, body)
		require.Contains(t, string(body), `"invalid_client"`, credentials)
	}
}

// A browser client reads the discovery documents across origins after a
// preflight, and the token endpoint takes POST only.
func TestTheLoginRoutesAnswerTheirMethods(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	do := func(method, path string) (int, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("Origin", "https://agent.example.com")
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		req.Header.Set("Access-Control-Request-Headers", "mcp-protocol-version")
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header
	}
	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/github/mcp", "/.well-known/oauth-protected-resource/mcp"} {
		status, header := do(http.MethodOptions, path)
		require.Equal(t, http.StatusNoContent, status, path)
		require.Equal(t, "*", header.Get("Access-Control-Allow-Origin"), path)
		require.Contains(t, header.Get("Access-Control-Allow-Headers"), "MCP-Protocol-Version", path)
		status, _ = do(http.MethodPost, path)
		require.Equal(t, http.StatusMethodNotAllowed, status, path)
	}
	for _, path := range []string{"/oauth/token", "/oauth/revoke"} {
		status, header := do(http.MethodGet, path)
		require.Equal(t, http.StatusMethodNotAllowed, status, path)
		require.Equal(t, http.MethodPost, header.Get("Allow"), path)
	}
}

// A service revokes its access token at /oauth/revoke (RFC 7009), and the
// token is gone.
func TestAServiceRevokesItsAccessToken(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	secret := srv.client(t, "ci-watcher", "/github/mcp", []faucet.Scope{faucet.ScopeEventsRead}, "repo:octo-org/octo-repo")
	token := srv.token(t, "ci-watcher", secret)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/oauth/revoke", strings.NewReader(url.Values{"token": {token}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("ci-watcher", secret)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err = srv.store.AccessToken(context.Background(), oauth.HashToken(token))
	require.ErrorIs(t, err, oauth.ErrUnknownToken)
}

// countingClients counts the reads of a client.
type countingClients struct {
	*pgstore.Store
	reads atomic.Int64
}

func (c *countingClients) Client(ctx context.Context, id string) (oauth.Client, error) {
	c.reads.Add(1)
	return c.Store.Client(ctx, id)
}

// deadlineClients records the deadline of each read of a client, which the
// token endpoint makes for a client credentials grant. The zero time is no
// deadline.
type deadlineClients struct {
	*pgstore.Store
	mu        sync.Mutex
	deadlines []time.Time
}

func (c *deadlineClients) Client(ctx context.Context, id string) (oauth.Client, error) {
	deadline, _ := ctx.Deadline()
	c.mu.Lock()
	c.deadlines = append(c.deadlines, deadline)
	c.mu.Unlock()
	return c.Store.Client(ctx, id)
}

// The token endpoint ends a request before the server's write deadline, so
// that a refresh which runs long fails before its rotation instead of
// rotating after the client got no answer.
func TestTheTokenEndpointEndsARequestBeforeTheWriteDeadline(t *testing.T) {
	t.Parallel()
	require.Less(t, tokenTimeout, serverWriteTimeout)
	clients := &deadlineClients{}
	srv := newLoginServer(t, func(c *loginConfig) {
		c.logins = func(store *pgstore.Store) loginStore {
			clients.Store = store
			return clients
		}
	})
	secret := srv.client(t, "ci-watcher", "/github/mcp", bothScopes, "repo:octo-org/octo-repo")

	start := time.Now()
	srv.token(t, "ci-watcher", secret)
	end := time.Now()
	clients.mu.Lock()
	defer clients.mu.Unlock()
	require.Len(t, clients.deadlines, 1)
	deadline := clients.deadlines[0]
	require.False(t, deadline.IsZero(), "the token endpoint runs under a deadline")
	require.True(t, deadline.Before(start.Add(serverWriteTimeout)), "the deadline %v comes before the write deadline", deadline.Sub(start))
	require.False(t, deadline.Before(start.Add(tokenTimeout)), "the deadline %v is the token endpoint's", deadline.Sub(start))
	require.False(t, deadline.After(end.Add(tokenTimeout)), "the deadline %v is the token endpoint's", deadline.Sub(start))
}

// token asks the token endpoint for a token of the client, as a client
// credentials handler does.
func (s *loginServer) token(t *testing.T, id, secret string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.URL+"/oauth/token", strings.NewReader("grant_type=client_credentials"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(id, secret)
	resp, err := s.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return body.AccessToken
}

func subscribeTo(ctx context.Context, session *mcp.ClientSession, repo string) error {
	_, err := mcp.CallCustomMethod[*subscribeParams, *eventsResult](ctx, session, "events/subscribe", &subscribeParams{
		Name: "ci.run_completed", Arguments: map[string]any{"repo": repo},
		Delivery: map[string]any{"mode": "webhook", "url": "https://hooks.example.com/cb", "secret": "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))},
	})
	return err
}

// Every renewal of a service checks access again at its source, through
// the Authorizer that run() composes: the client's row, past the grants that
// the token check read. TestABrowserUserAsksGitHubOnceForReadsAndAtEveryRenewal
// checks the other kind of caller, a person who logged in through a browser.
func TestARenewalOfAServiceChecksAccessAgain(t *testing.T) {
	t.Parallel()
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	allow, err := faucet.NewCallbackAllowlist([]string{"https://hooks.example.com"}, false)
	require.NoError(t, err)
	counted := &countingClients{}
	srv := newLoginServer(t, func(c *loginConfig) {
		c.webhook = &faucet.WebhookDeps{Key: key, Callbacks: allow}
		c.logins = func(store *pgstore.Store) loginStore {
			counted.Store = store
			return counted
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)

	secret := srv.client(t, "ci-watcher", "/github/mcp", bothScopes, "repo:octo-org/octo-repo")
	srv.deliver(t, "d-1")
	service := connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, "ci-watcher", secret))
	before := counted.reads.Load()
	require.NoError(t, subscribeTo(ctx, service, "octo-org/octo-repo"))
	require.EqualValues(t, 2, counted.reads.Load()-before, "the token check reads the client, and the renewal reads it again")
}

// faucet clients update changes what a token of the client can do on its next
// request: the token takes the new grants and holds only the scopes that it
// was issued with and the client holds now, so a new scope needs a new token.
func TestUpdatingAClientReachesItsTokenOnTheNextRequest(t *testing.T) {
	t.Parallel()
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	allow, err := faucet.NewCallbackAllowlist([]string{"https://hooks.example.com"}, false)
	require.NoError(t, err)
	srv := newLoginServer(t, func(c *loginConfig) { c.webhook = &faucet.WebhookDeps{Key: key, Callbacks: allow} })
	publicURL, err := parseOrigin(srv.URL)
	require.NoError(t, err)
	update := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := clientsCommand(context.Background(), append([]string{"update", "ci-watcher"}, args...), srv.store, publicURL, publicURL, time.Now(), &stdout, &stderr)
		require.NoError(t, err, stderr.String())
		return stdout.String()
	}
	secret := srv.client(t, "ci-watcher", "/github/mcp", bothScopes, "repo:octo-org/octo-repo")
	srv.deliver(t, "d-1")
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	ts := &testServer{Server: srv.Server, mcpPath: "/github/mcp"}
	session := connectSubscriber(ctx, t, ts, srv.token(t, "ci-watcher", secret))
	poll := func(s *mcp.ClientSession) error {
		_, err := mcp.CallCustomMethod[*eventsParams, *eventsResult](ctx, s, "events/poll", pollParams("octo-org/octo-repo", nil))
		return err
	}
	require.NoError(t, poll(session))
	require.NoError(t, subscribeTo(ctx, session, "octo-org/octo-repo"))

	require.Contains(t, update("-scope", "events:read"), "Superblink Events deleted its membership subscriptions and 1 other subscriptions", "a client that cannot subscribe keeps no subscription")
	require.NoError(t, poll(session), "the token keeps the scope that the client holds")
	require.Error(t, subscribeTo(ctx, session, "octo-org/octo-repo"), "the token drops the scope that the client lost")
	narrow := connectSubscriber(ctx, t, ts, srv.token(t, "ci-watcher", secret))

	require.NotContains(t, update("-grant", "repo:octo-org/other"), "deleted", "an update of the grants alone deletes no subscription")
	require.Error(t, poll(session), "the token takes the new grants")

	update("-scope", "events:read,events:subscribe", "-grant", "repo:octo-org/octo-repo")
	require.NoError(t, poll(session))
	require.NoError(t, subscribeTo(ctx, session, "octo-org/octo-repo"), "the token holds a scope that it was issued with again")
	require.Error(t, subscribeTo(ctx, narrow, "octo-org/octo-repo"), "a token gains no scope that it was not issued with")
	renewed := connectSubscriber(ctx, t, ts, srv.token(t, "ci-watcher", secret))
	require.NoError(t, subscribeTo(ctx, renewed, "octo-org/octo-repo"), "a new token holds the new scope")
}
