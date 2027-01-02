package oauth_test

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/oauth"
)

var bothScopes = []faucet.Scope{faucet.ScopeEventsRead, faucet.ScopeEventsSubscribe}

// A client sends its secret in HTTP Basic authentication, URL-encoded first
// as RFC 6749 section 2.3.1 says. A secret in standard base64 holds '+', '/'
// and '=', which that encoding changes, so the server would see another
// secret. The secret is base64url, which it leaves alone.
func TestNewClientMintsASecretThatBasicEncodingLeavesAlone(t *testing.T) {
	t.Parallel()

	form := regexp.MustCompile(`^fcs_[A-Za-z0-9_-]{43}$`)
	seen := map[string]bool{}
	for range 2000 {
		c, secret, err := oauth.NewClient("ci-watcher", "https://faucet.example.com/github/mcp", bothScopes, []string{"repo:coder/faucet"}, time.Now())
		require.NoError(t, err)
		require.Regexp(t, form, secret)
		require.Equal(t, secret, url.QueryEscape(secret))
		hash := oauth.HashToken(secret)
		require.Equal(t, &hash, c.SecretHash, "the client keeps the hash of the secret")
		require.False(t, seen[secret])
		seen[secret] = true
	}
}

func TestNewClientRefusesAClientThatCannotWork(t *testing.T) {
	t.Parallel()

	const resource = "https://faucet.example.com/github/mcp"
	grants := []string{"repo:coder/faucet"}
	for name, mk := range map[string]func() (oauth.Client, string, error){
		"no grant": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, nil, time.Now())
		},
		"an org grant of a repository": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"org:coder/faucet"}, time.Now())
		},
		"an org grant of no login": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"org:"}, time.Now())
		},
		"an org grant of no account": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"org:coder"}, time.Now())
		},
		"an org grant of account 0": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"org:coder#0"}, time.Now())
		},
		"an org grant of account 07": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"org:coder#07"}, time.Now())
		},
		"an org grant of an account and no login": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"org:#7"}, time.Now())
		},
		"all of a repository": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"all:coder/faucet"}, time.Now())
		},
		"a bare repo": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"coder/faucet"}, time.Now())
		},
		"a grant of ..": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, bothScopes, []string{"repo:coder/.."}, time.Now())
		},
		"no scope": func() (oauth.Client, string, error) { return oauth.NewClient("ci", resource, nil, grants, time.Now()) },
		"an unknown one": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci", resource, []faucet.Scope{"events:all"}, grants, time.Now())
		},
		"no resource": func() (oauth.Client, string, error) { return oauth.NewClient("ci", "", bothScopes, grants, time.Now()) },
		"an empty ID": func() (oauth.Client, string, error) {
			return oauth.NewClient("", resource, bothScopes, grants, time.Now())
		},
		"a hyphen at end": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci-", resource, bothScopes, grants, time.Now())
		},
		"a percent": func() (oauth.Client, string, error) {
			return oauth.NewClient("ci%2D1", resource, bothScopes, grants, time.Now())
		},
		"65 bytes": func() (oauth.Client, string, error) {
			return oauth.NewClient(strings.Repeat("a", 65), resource, bothScopes, grants, time.Now())
		},
	} {
		_, secret, err := mk()
		require.Error(t, err, name)
		require.Empty(t, secret, name)
	}
	_, _, err := oauth.NewClient(strings.Repeat("a", 64), resource, bothScopes, grants, time.Now())
	require.NoError(t, err, "64 bytes is the longest ID")
	c, _, err := oauth.NewClient("ci", resource, bothScopes, []string{"repo:coder/faucet", "org:coder#7", "all"}, time.Now())
	require.NoError(t, err, "a grant names a repository, an account or every repository")
	require.Equal(t, []string{"repo:coder/faucet", "org:coder#7", "all"}, c.Grants)
}

func TestNewSecretlessClientMakesAClientWithNoSecret(t *testing.T) {
	t.Parallel()
	const resource = "https://faucet.example.com/github/mcp"
	c, err := oauth.NewSecretlessClient("digest-bot", resource, bothScopes, []string{"repo:coder/faucet"}, time.Now())
	require.NoError(t, err)
	require.Nil(t, c.SecretHash)
	require.NoError(t, c.Validate())
	require.Equal(t, []string{"repo:coder/faucet"}, c.Grants)

	_, err = oauth.NewSecretlessClient("digest-bot", resource, bothScopes, nil, time.Now())
	require.ErrorContains(t, err, "a client needs at least one grant")
	_, err = oauth.NewSecretlessClient("Digest-Bot", resource, bothScopes, []string{"repo:coder/faucet"}, time.Now())
	require.ErrorContains(t, err, "a client ID is")
	c.SecretHash = &oauth.TokenHash{}
	require.ErrorContains(t, c.Validate(), "a client's secret hash cannot be zero")
}

// An operator writes an org grant by login, and the client holds it for the
// account that holds the login now, under the login that faucet holds.
func TestBindGrantsNamesTheAccountThatHoldsTheLoginNow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owners := fakeRepos{owners: map[string]faucet.Owner{"coder": {ID: 7, Login: "Coder"}}}

	bound, err := oauth.BindGrants(ctx, owners, []string{"repo:coder/faucet", "org:coder", "all"})
	require.NoError(t, err)
	require.Equal(t, []string{"repo:coder/faucet", "org:Coder#7", "all"}, bound)

	_, err = oauth.BindGrants(ctx, owners, []string{"org:octo"})
	require.ErrorIs(t, err, faucet.ErrUnknownOwner)
	require.ErrorContains(t, err, "Superblink Events has received no webhook delivery from octo or a repository of it, so it cannot tell which account org:octo names")
	bound, err = oauth.BindGrants(ctx, owners, []string{"org:CODER#7"})
	require.NoError(t, err, "an operator can name the account that holds the login")
	require.Equal(t, []string{"org:Coder#7"}, bound)
	_, err = oauth.BindGrants(ctx, owners, []string{"org:coder#8"})
	require.ErrorContains(t, err, "org:coder#8 names account 8, and Superblink Events' latest delivery gives coder to account 7")
	for _, grant := range []string{"org:coder#07", "org:coder#", "org:#7", "org:coder/faucet", "repo:coder", "repo:coder/faucet#", "repo:coder/faucet#07", "repo:#7", "everything"} {
		_, err = oauth.BindGrants(ctx, owners, []string{grant})
		require.ErrorContains(t, err, "is not repo:<owner>/<name>, repo:<owner>/<name>#<repository ID>, org:<login>, org:<login>#<account ID>, members:<account ID>, source:<name>, source:<name>#<source ID> or all", grant)
	}
}

// An operator writes a repo grant by name, and the client holds it for the
// repository that the name finds now. One that no delivery has named yet keeps
// the name alone, so that an operator can grant it ahead.
func TestBindGrantsNamesTheRepositoryThatTheNameFindsNow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	board := faucet.Repository{ID: 42, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/Board"}
	repos := fakeRepos{repos: map[string]faucet.Repository{"coder/Board": board, "coder/coord": board}}

	bound, err := oauth.BindGrants(ctx, repos, []string{"repo:CODER/board", "repo:coder/coord", "repo:coder/board#42", "repo:coder/later"})
	require.NoError(t, err)
	require.Equal(t, []string{"repo:coder/Board#42", "repo:coder/Board#42", "repo:coder/Board#42", "repo:coder/later"}, bound)
	_, err = oauth.BindGrants(ctx, repos, []string{"repo:coder/board#41"})
	require.ErrorContains(t, err, "repo:coder/board#41 names repository 41, and coder/board is repository 42 now")
	_, err = oauth.BindGrants(ctx, repos, []string{"repo:coder/later#50"})
	require.ErrorIs(t, err, faucet.ErrUnknownRepository)
}

// An update keeps a repo grant that the client holds, and refuses a name that
// would move it to another repository unseen.
func TestRebindGrantsKeepsTheRepositoriesThatTheClientHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repos := fakeRepos{repos: map[string]faucet.Repository{"coder/coord": {ID: 43, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/coord"}}}
	held := []string{"repo:coder/coord#42", "repo:coder/later"}

	got, err := oauth.RebindGrants(ctx, repos, held, []string{"repo:coder/coord#42", "repo:coder/later"})
	require.NoError(t, err)
	require.Equal(t, held, got)
	_, err = oauth.RebindGrants(ctx, repos, held, []string{"repo:coder/coord"})
	require.ErrorContains(t, err, "the client holds repo:coder/coord#42, and coder/coord is repository 43 now: write repo:coder/coord#42 to keep that grant, or repo:coder/coord#43 for the repository that holds the name now")
	got, err = oauth.RebindGrants(ctx, repos, held, []string{"repo:coder/coord#43"})
	require.NoError(t, err, "naming the repository is a choice")
	require.Equal(t, []string{"repo:coder/coord#43"}, got)
	_, err = oauth.RebindGrants(ctx, fakeRepos{}, held, []string{"repo:coder/coord"})
	require.ErrorContains(t, err, "no repository holds the name coder/coord now, and the client holds repo:coder/coord#42")
}
