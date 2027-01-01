package faucet_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

const testToken = "ghp_test0123456789abcdefghijklmnopqrstuv"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type githubStub struct {
	*httptest.Server
	requests atomic.Int64
	tokens   chan string
}

func newGitHubStub(t *testing.T, handler http.HandlerFunc) *githubStub {
	t.Helper()
	stub := &githubStub{tokens: make(chan string, 64)}
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.requests.Add(1)
		stub.tokens <- r.Header.Get("Authorization")
		handler(w, r)
	}))
	t.Cleanup(stub.Close)
	return stub
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}
}

func principal(t *testing.T) faucet.Principal {
	t.Helper()
	p, err := faucet.NewPrincipal("octocat", testToken)
	require.NoError(t, err)
	return p
}

func requireNoToken(t *testing.T, what string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		require.Zero(t, strings.Count(text, testToken), "token in %s", what)
	}
}

func TestTokenAuthorizerRepoID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		wantID  int64
		wantErr error
		anyErr  bool
	}{
		{name: "OK", status: http.StatusOK, body: `{"id": 1296269, "name": "r"}`, wantID: 1296269},
		{name: "NotFound", status: http.StatusNotFound, body: `{"message":"Not Found"}`, wantErr: faucet.ErrNoAccess},
		{name: "Forbidden", status: http.StatusForbidden, body: `{"message":"no"}`, wantErr: faucet.ErrNoAccess},
		{name: "ForbiddenWithQuotaLeft", status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "4999"}, body: `{"message":"Resource not accessible by integration"}`, wantErr: faucet.ErrNoAccess},
		{name: "PrimaryRateLimit", status: http.StatusForbidden, headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1700000000"}, body: `{"message":"Forbidden"}`, anyErr: true},
		{name: "SecondaryRateLimitWithRetryAfter", status: http.StatusForbidden, headers: map[string]string{"Retry-After": "60"}, body: `{"message":"Forbidden"}`, anyErr: true},
		{name: "SecondaryRateLimitByMessage", status: http.StatusForbidden, body: `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`, anyErr: true},
		{name: "AbuseDetectionByMessage", status: http.StatusForbidden, body: `{"message":"You have triggered an abuse detection mechanism. Please wait a few minutes before you try again."}`, anyErr: true},
		{name: "TooManyRequests", status: http.StatusTooManyRequests, headers: map[string]string{"X-RateLimit-Remaining": "0"}, body: `{"message":"API rate limit exceeded"}`, anyErr: true},
		{name: "Unauthorized", status: http.StatusUnauthorized, body: `{"message":"Bad credentials"}`, wantErr: faucet.ErrInvalidToken},
		{name: "ServerError", status: http.StatusInternalServerError, body: `boom`, anyErr: true},
		{name: "BadGateway", status: http.StatusBadGateway, body: ``, anyErr: true},
		{name: "OKWithGarbage", status: http.StatusOK, body: `<html>`, anyErr: true},
		{name: "OKWithoutID", status: http.StatusOK, body: `{"name":"r"}`, anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/repos/octo-org/hello.world", r.URL.Path)
				require.Equal(t, http.MethodGet, r.Method)
				for name, value := range tt.headers {
					w.Header().Set(name, value)
				}
				reply(tt.status, tt.body)(w, r)
			})
			authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}

			id, err := authz.RepoID(context.Background(), principal(t), "octo-org/hello.world")
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
				require.Zero(t, id)
			case tt.anyErr:
				require.Error(t, err)
				require.NotErrorIs(t, err, faucet.ErrNoAccess)
				require.Zero(t, id)
			default:
				require.NoError(t, err)
				require.Equal(t, tt.wantID, id)
			}
			if err != nil {
				requireNoToken(t, "error", err.Error())
			}
			require.Equal(t, "Bearer "+testToken, <-stub.tokens)
		})
	}
}

func TestTokenAuthorizerRejectsBadRepoBeforeCallingGitHub(t *testing.T) {
	t.Parallel()

	stub := newGitHubStub(t, reply(http.StatusOK, `{"id": 1}`))
	authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}

	bad := []string{
		"", "o", "o/", "/r", "o/r/x", "o r/x", "o/r x", "o/r?x=1", "o/r#f", "o/r\n", "o/.", "o/..",
		"../r", "o/%2e%2e", "o\\r/x", "-o/r", "_o/r", "o.b/r", "o/r%2fx", "ö/r", "o/ü",
		strings.Repeat("o", 40) + "/r", "o/" + strings.Repeat("r", 101), "http://evil.example/x/y",
	}
	for _, repo := range bad {
		_, err := authz.RepoID(context.Background(), principal(t), repo)
		require.Error(t, err, "%q", repo)
		require.NotErrorIs(t, err, faucet.ErrNoAccess, "%q", repo)
	}
	require.Zero(t, stub.requests.Load(), "a bad repo must never reach GitHub")

	for _, repo := range []string{"a/b", "octocat/Hello-World", "o_x/r.js", "o/.github", "o/_x", strings.Repeat("o", 39) + "/" + strings.Repeat("r", 100)} {
		_, err := authz.RepoID(context.Background(), principal(t), repo)
		require.NoError(t, err, "%q", repo)
	}
}

func TestTokenAuthorizerNeedsAToken(t *testing.T) {
	t.Parallel()

	stub := newGitHubStub(t, reply(http.StatusOK, `{"id": 1, "login": "x"}`))
	authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}

	noToken, err := faucet.NewPrincipal("octocat", "")
	require.NoError(t, err)
	_, err = authz.RepoID(context.Background(), noToken, "o/r")
	require.ErrorIs(t, err, faucet.ErrNoAccess, "GitHub cannot vouch for a caller without a GitHub token, and asking again does not change that")
	_, err = authz.RepoIDFresh(context.Background(), noToken, "o/r")
	require.ErrorIs(t, err, faucet.ErrNoAccess)
	_, err = authz.RepoID(context.Background(), faucet.Principal{}, "o/r")
	require.ErrorIs(t, err, faucet.ErrNoAccess)
	require.Zero(t, stub.requests.Load(), "an unauthenticated request would be answered for public repositories")
}

func TestTokenAuthorizerSendsTheTokenOnlyToBaseURL(t *testing.T) {
	t.Parallel()

	t.Run("CrossHostRedirectIsRefused", func(t *testing.T) {
		t.Parallel()

		elsewhere := newGitHubStub(t, reply(http.StatusOK, `{"id": 99}`))
		stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusMovedPermanently)
		})
		authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}

		id, err := authz.RepoID(context.Background(), principal(t), "o/r")
		require.Error(t, err)
		require.Zero(t, id)
		requireNoToken(t, "error", err.Error())
		require.Zero(t, elsewhere.requests.Load(), "the redirect target must not be called")
	})

	t.Run("SchemeDowngradeOnTheSameHostIsRefused", func(t *testing.T) {
		t.Parallel()

		var schemes []string
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			schemes = append(schemes, r.URL.Scheme)
			if len(schemes) == 1 {
				return &http.Response{StatusCode: http.StatusMovedPermanently, Header: http.Header{"Location": {"http://api.github.test/repos/o/r"}}, Body: http.NoBody, Request: r}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id": 1}`)), Request: r}, nil
		})}
		authz := faucet.TokenAuthorizer{BaseURL: "https://api.github.test", Client: client}

		_, err := authz.RepoID(context.Background(), principal(t), "o/r")
		require.Error(t, err)
		require.Equal(t, []string{"https"}, schemes, "the token is never sent over http, whatever the host says")
	})

	t.Run("SameHostRedirectIsFollowed", func(t *testing.T) {
		t.Parallel()

		stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/old/name" {
				http.Redirect(w, r, "/repositories/1296269", http.StatusMovedPermanently)
				return
			}
			require.Equal(t, "/repositories/1296269", r.URL.Path)
			reply(http.StatusOK, `{"id": 1296269}`)(w, r)
		})
		authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}

		id, err := authz.RepoID(context.Background(), principal(t), "old/name")
		require.NoError(t, err)
		require.EqualValues(t, 1296269, id)
		require.Equal(t, "Bearer "+testToken, <-stub.tokens)
		require.Equal(t, "Bearer "+testToken, <-stub.tokens)
	})

	t.Run("RedirectLoopStops", func(t *testing.T) {
		t.Parallel()

		stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		})
		authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}

		_, err := authz.RepoID(context.Background(), principal(t), "o/r")
		require.Error(t, err)
		require.LessOrEqual(t, stub.requests.Load(), int64(5))
	})

	t.Run("CallerClientIsNotModified", func(t *testing.T) {
		t.Parallel()

		stub := newGitHubStub(t, reply(http.StatusOK, `{"id": 1}`))
		client := stub.Client()
		authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: client}

		_, err := authz.RepoID(context.Background(), principal(t), "o/r")
		require.NoError(t, err)
		require.Nil(t, client.CheckRedirect)
	})
}

func TestTokenAuthorizerStopsOnCancel(t *testing.T) {
	t.Parallel()

	stub := newGitHubStub(t, reply(http.StatusOK, `{"id": 1}`))
	authz := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := authz.RepoID(ctx, principal(t), "o/r")
	require.ErrorIs(t, err, context.Canceled)
	requireNoToken(t, "error", err.Error())
}

func TestTokenAuthorizerValidatesBaseURL(t *testing.T) {
	t.Parallel()

	good := []string{
		"https://api.github.com", "https://api.github.com/", "https://ghe.example.com/api/v3/",
		"http://127.0.0.1:8080", "http://localhost:1", "http://[::1]:8080",
	}
	for _, u := range good {
		require.NoError(t, faucet.TokenAuthorizer{BaseURL: u}.Validate(), u)
	}

	const userinfo = "hunter2-not-a-real-secret"
	bad := []string{
		"", "api.github.com", "/relative", "https://", "ftp://api.github.com", "http://api.github.com",
		"http://127.0.0.1.example.com", "https://user:" + userinfo + "@api.github.com",
		"https://api.github.com?x=1", "https://api.github.com?", "https://api.github.com#frag",
		"http://" + userinfo + "%zz",
	}
	for _, u := range bad {
		err := faucet.TokenAuthorizer{BaseURL: u}.Validate()
		require.Error(t, err, u)
		require.Zero(t, strings.Count(err.Error(), userinfo), "the error must not echo the URL")
	}

	_, err := faucet.TokenAuthorizer{BaseURL: "http://example.com"}.RepoID(context.Background(), principal(t), "o/r")
	require.Error(t, err, "RepoID must refuse to send a token over plain http to a remote host")
}

func TestTokenAuthorizerBaseURLPathIsKept(t *testing.T) {
	t.Parallel()

	stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/repos/o/r", r.URL.Path)
		reply(http.StatusOK, `{"id": 5}`)(w, r)
	})
	authz := faucet.TokenAuthorizer{BaseURL: stub.URL + "/api/v3/", Client: stub.Client()}

	id, err := authz.RepoID(context.Background(), principal(t), "o/r")
	require.NoError(t, err)
	require.EqualValues(t, 5, id)
}

func TestPrincipalNeverPrintsItsToken(t *testing.T) {
	t.Parallel()

	_, err := faucet.NewPrincipal("", testToken)
	require.Error(t, err)

	p := principal(t)
	require.Equal(t, "octocat", p.Login)
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x"} {
		requireNoToken(t, verb, fmt.Sprintf(verb, p), fmt.Sprintf(verb, &p), fmt.Sprintf(verb, []faucet.Principal{p}), fmt.Sprintf(verb, map[string]faucet.Principal{"k": p}))
	}
	asJSON, err := json.Marshal(p)
	require.NoError(t, err)
	requireNoToken(t, "json", string(asJSON))
	require.Contains(t, fmt.Sprint(p), "octocat")
}

func TestAnOAuthUserKeepsItsSessionAndConnection(t *testing.T) {
	t.Parallel()

	p, err := faucet.NewOAuthUser("alice", faucet.OAuthSession{SessionID: "sess_active", ConnectionID: "conn_alice"}, []faucet.Scope{faucet.ScopeEventsRead})
	require.NoError(t, err)
	session, ok := p.OAuthSession()
	require.True(t, ok)
	require.Equal(t, "sess_active", session.SessionID)
	require.Equal(t, "conn_alice", session.ConnectionID, "the access checks of PR 5 are kept per connection")
	require.Equal(t, "alice", p.Login)
	_, ok = principal(t).OAuthSession()
	require.False(t, ok, "a caller with a GitHub token has no OAuth session")
}

func TestAServiceIsNamedAfterItsClientAndKeepsItsGrants(t *testing.T) {
	t.Parallel()

	grants := []string{"repo:octo/repo"}
	p, err := faucet.NewService(faucet.ServiceClient{ClientID: "ci-bot", Grants: grants}, []faucet.Scope{faucet.ScopeEventsSubscribe})
	require.NoError(t, err)
	require.Equal(t, "svc:ci-bot", p.Login)
	grants[0] = "all"

	client, ok := p.ServiceClient()
	require.True(t, ok)
	require.Equal(t, faucet.ServiceClient{ClientID: "ci-bot", Grants: []string{"repo:octo/repo"}}, client, "the caller's slice does not reach the principal")
	client.Grants[0] = "all"
	again, _ := p.ServiceClient()
	require.Equal(t, []string{"repo:octo/repo"}, again.Grants, "a returned slice does not reach the principal")
	_, ok = p.OAuthSession()
	require.False(t, ok)
}

func TestPrincipalKindsNeedTheirFields(t *testing.T) {
	t.Parallel()

	read := []faucet.Scope{faucet.ScopeEventsRead}
	session := faucet.OAuthSession{SessionID: "s", ConnectionID: "c"}
	for name, build := range map[string]func() (faucet.Principal, error){
		"oauth user without a login": func() (faucet.Principal, error) { return faucet.NewOAuthUser("", session, read) },
		"oauth user without a session": func() (faucet.Principal, error) {
			return faucet.NewOAuthUser("a", faucet.OAuthSession{ConnectionID: "c"}, read)
		},
		"oauth user without a connection": func() (faucet.Principal, error) {
			return faucet.NewOAuthUser("a", faucet.OAuthSession{SessionID: "s"}, read)
		},
		"oauth user without a scope":       func() (faucet.Principal, error) { return faucet.NewOAuthUser("a", session, nil) },
		"oauth user with an unknown scope": func() (faucet.Principal, error) { return faucet.NewOAuthUser("a", session, []faucet.Scope{"repo"}) },
		"service without a client ID":      func() (faucet.Principal, error) { return faucet.NewService(faucet.ServiceClient{}, read) },
		"service without a scope": func() (faucet.Principal, error) {
			return faucet.NewService(faucet.ServiceClient{ClientID: "x"}, []faucet.Scope{})
		},
		"service with an unknown scope": func() (faucet.Principal, error) {
			return faucet.NewService(faucet.ServiceClient{ClientID: "x"}, []faucet.Scope{"events:*"})
		},
		"service with an empty grant": func() (faucet.Principal, error) {
			return faucet.NewService(faucet.ServiceClient{ClientID: "x", Grants: []string{""}}, read)
		},
		"service with a NUL in a grant": func() (faucet.Principal, error) {
			return faucet.NewService(faucet.ServiceClient{ClientID: "x", Grants: []string{"all\x00"}}, read)
		},
	} {
		_, err := build()
		require.Error(t, err, name)
	}
}

func TestNoPrincipalKindPrintsMoreThanItsLogin(t *testing.T) {
	t.Parallel()

	user, err := faucet.NewOAuthUser("alice", faucet.OAuthSession{SessionID: "sess_secretish", ConnectionID: "conn_x"}, []faucet.Scope{faucet.ScopeEventsRead})
	require.NoError(t, err)
	service, err := faucet.NewService(faucet.ServiceClient{ClientID: "bot", Grants: []string{"all"}}, []faucet.Scope{faucet.ScopeEventsRead})
	require.NoError(t, err)
	for _, p := range []faucet.Principal{principal(t), user, service} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			require.Equal(t, fmt.Sprintf("Principal{Login:%q}", p.Login), fmt.Sprintf(verb, p))
		}
	}
}

func TestPrincipalsAreComparable(t *testing.T) {
	t.Parallel()

	build := func() (faucet.Principal, faucet.Principal, faucet.Principal) {
		service, err := faucet.NewService(faucet.ServiceClient{ClientID: "bot", Grants: []string{"repo:o/r", "org:o"}}, []faucet.Scope{faucet.ScopeEventsRead})
		require.NoError(t, err)
		user, err := faucet.NewOAuthUser("alice", faucet.OAuthSession{SessionID: "s", ConnectionID: "c"}, []faucet.Scope{faucet.ScopeEventsRead})
		require.NoError(t, err)
		return principal(t), user, service
	}
	a1, b1, c1 := build()
	a2, b2, c2 := build()
	require.True(t, a1 == a2 && b1 == b2 && c1 == c2, "a principal is a value, as before kinds")
	seen := map[faucet.Principal]bool{a1: true, b1: true, c1: true}
	require.Len(t, seen, 3)
	other, err := faucet.NewService(faucet.ServiceClient{ClientID: "bot", Grants: []string{"repo:o/r"}}, []faucet.Scope{faucet.ScopeEventsRead})
	require.NoError(t, err)
	require.False(t, other == c1, "other grants make another principal")
	client, _ := c2.ServiceClient()
	require.Equal(t, []string{"repo:o/r", "org:o"}, client.Grants)
}

func TestOnlyAServiceHasALoginWithAColon(t *testing.T) {
	t.Parallel()

	_, err := faucet.NewPrincipal("svc:bot", testToken)
	require.Error(t, err, "a GitHub login holds no colon, so a token caller cannot pose as a service")
	_, err = faucet.NewOAuthUser("svc:bot", faucet.OAuthSession{SessionID: "s", ConnectionID: "c"}, []faucet.Scope{faucet.ScopeEventsRead})
	require.Error(t, err)
	_, err = faucet.NewOAuthUser("a:b", faucet.OAuthSession{SessionID: "s", ConnectionID: "c"}, []faucet.Scope{faucet.ScopeEventsRead})
	require.Error(t, err)
	p, err := faucet.NewService(faucet.ServiceClient{ClientID: "bot"}, []faucet.Scope{faucet.ScopeEventsRead})
	require.NoError(t, err)
	require.Equal(t, "svc:bot", p.Login)
}

func TestUserByLoginFindsTheUserWhoHoldsTheLogin(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"a user":                {http.StatusOK, `{"id":583231,"login":"Octocat","type":"User"}`, ""},
		"an organization":       {http.StatusOK, `{"id":7,"login":"octocat","type":"Organization"}`, "there is no GitHub user octocat"},
		"nobody":                {http.StatusNotFound, `{}`, "there is no GitHub user octocat"},
		"an answer without ID":  {http.StatusOK, `{"login":"octocat","type":"User"}`, "without an ID"},
		"a GitHub that is down": {http.StatusBadGateway, ``, "502"},
		"the rate limit":        {http.StatusTooManyRequests, `{}`, "rate limit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/users/octocat", r.URL.Path)
				reply(tt.status, tt.body)(w, r)
			})
			id, login, err := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}.UserByLogin(context.Background(), "octocat")
			require.Empty(t, <-stub.tokens, "the lookup sends no token")
			if tt.want != "" {
				require.ErrorContains(t, err, tt.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(583231), id)
			require.Equal(t, "Octocat", login)
		})
	}
	_, _, err := faucet.TokenAuthorizer{BaseURL: "https://api.github.test"}.UserByLogin(context.Background(), "../repos/a")
	require.ErrorContains(t, err, "is no GitHub login")
}
