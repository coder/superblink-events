package oauth_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/oauth"
)

func sourceNames() fakeRepos {
	return fakeRepos{
		owners:  map[string]faucet.Owner{"coder": {ID: 7, Login: "coder"}},
		sources: map[string]faucet.Source{"notes": {ID: 3, Name: "notes"}, "security": {ID: 4, Name: "security"}},
		readers: map[int64][]int64{3: {583231}},
	}
}

func TestBindGrantsNamesTheSourceThatHoldsTheNameNow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	names := sourceNames()

	bound, err := oauth.BindGrants(ctx, names, []string{"source:notes", "source:security#4", "all"})
	require.NoError(t, err)
	require.Equal(t, []string{"source:notes#3", "source:security#4", "all"}, bound)
	_, err = oauth.BindGrants(ctx, names, []string{"source:gone"})
	require.ErrorIs(t, err, faucet.ErrUnknownSource)
	_, err = oauth.BindGrants(ctx, names, []string{"source:notes#2"})
	require.ErrorContains(t, err, "source:notes#2 names source 2, which is gone, and notes is source 3 now")
	for _, grant := range []string{"source:", "source:#3", "source:notes#", "source:notes#03", "source:notes#0", "source:Notes", "source:github"} {
		_, err = oauth.BindGrants(ctx, names, []string{grant})
		require.ErrorContains(t, err, "is not repo:<owner>/<name>", grant)
	}

	held := []string{"source:notes#1", "repo:coder/faucet"}
	got, err := oauth.RebindGrants(ctx, names, held, []string{"source:notes#1", "source:security"})
	require.NoError(t, err)
	require.Equal(t, []string{"source:notes#1", "source:security#4"}, got, "a held grant stays as it is, and a new one is bound")
	got, err = oauth.RebindGrants(ctx, names, held, []string{"source:notes"})
	require.NoError(t, err)
	require.Equal(t, []string{"source:notes#3"}, got, "the source that held the name is gone for good")

	_, err = oauth.NewSecretlessClient("ci", resource, bothScopes, []string{"source:notes"}, time.Now())
	require.ErrorContains(t, err, "names no source ID", "a client holds only bound grants")
}

func TestAServiceReadsOnlyTheSourcesThatItsGrantsName(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	names := sourceNames()
	store := newFakeStore()
	service := func(id string, grants ...string) faucet.Principal {
		t.Helper()
		bound, err := oauth.BindGrants(ctx, names, grants)
		require.NoError(t, err)
		c, err := oauth.NewSecretlessClient(id, resource, bothScopes, bound, time.Now())
		require.NoError(t, err)
		require.NoError(t, store.InsertClient(ctx, c))
		p, err := oauth.ServiceResolver(store)(ctx, id, bothScopes)
		require.NoError(t, err)
		return p
	}
	access, err := oauth.NewSourceAccess(store, names)
	require.NoError(t, err)

	reader := service("reader", "source:notes")
	id, err := access.SourceID(ctx, reader, "notes")
	require.NoError(t, err)
	require.EqualValues(t, 3, id)
	_, denied := access.SourceID(ctx, reader, "security")
	_, unknown := access.SourceID(ctx, reader, "nothing")
	require.ErrorIs(t, denied, faucet.ErrNoAccess)
	require.Equal(t, denied, unknown, "a caller cannot tell which sources there are")

	_, err = access.SourceID(ctx, service("everything", "all", "org:coder"), "notes")
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess, "all covers no source")

	github, err := oauth.NewServiceAccess(store, names)
	require.NoError(t, err)
	_, err = github.RepoIDFresh(ctx, reader, "coder/faucet")
	require.ErrorIs(t, err, faucet.ErrNoAccess, "a source grant covers no repository")
	_, err = github.OwnerIDFresh(ctx, reader, "coder")
	require.ErrorIs(t, err, faucet.ErrNoAccess)
	require.ErrorIs(t, github.CoversAllFresh(ctx, reader), faucet.ErrNoAccess)

	names.sources["notes"] = faucet.Source{ID: 9, Name: "notes"}
	_, err = access.SourceID(ctx, reader, "notes")
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess, "the grant does not pass to a later source of the name")
	names.sources["notes"] = faucet.Source{ID: 3, Name: "notes"}

	_, err = store.UpdateClient(ctx, "reader", oauth.ClientUpdate{Grants: []string{"all"}})
	require.NoError(t, err)
	_, err = access.SourceID(ctx, reader, "notes")
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess, "the grants are read again at every call")
	_, err = store.DisableClient(ctx, "reader", time.Now())
	require.NoError(t, err)
	_, err = access.SourceID(ctx, reader, "notes")
	require.ErrorIs(t, err, faucet.ErrInvalidToken)
}

func TestAUserReadsTheSourcesWhoseReadersHoldTheirGitHubID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	names := sourceNames()
	access, err := oauth.NewSourceAccess(newFakeStore(), names)
	require.NoError(t, err)
	user := func(connection string) faucet.Principal {
		t.Helper()
		p, err := faucet.NewOAuthUser("octocat", faucet.OAuthSession{SessionID: "s", ConnectionID: connection}, bothScopes)
		require.NoError(t, err)
		return p
	}

	octocat := user(oauth.ConnectionID(oauth.ProviderGitHub, 583231))
	id, err := access.SourceID(ctx, octocat, "notes")
	require.NoError(t, err)
	require.EqualValues(t, 3, id)
	_, err = access.SourceID(ctx, octocat, "security")
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess)

	token, err := faucet.NewPrincipal("octocat", "")
	require.NoError(t, err)
	for name, p := range map[string]faucet.Principal{
		"the login under another ID":   user(oauth.ConnectionID(oauth.ProviderGitHub, 583232)),
		"another provider":             user("gitlab:583231"),
		"an ID in another spelling":    user("github:0583231"),
		"a caller with a GitHub token": token,
		"nobody":                       {},
	} {
		_, err = access.SourceID(ctx, p, "notes")
		require.ErrorIs(t, err, faucet.ErrNoSourceAccess, name)
	}

	names.readers[3] = nil
	_, err = access.SourceID(ctx, octocat, "notes")
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess, "a deny counts from the next call")
}

func TestTheGrantOfASourceGoesWithNoOther(t *testing.T) {
	t.Parallel()
	for name, grants := range map[string][]string{"": {"repo:coder/faucet", "org:coder#7", "members:7", "all"}, "notes": {"source:notes#3"}} {
		got, err := oauth.SourceOfGrants(grants)
		require.NoError(t, err)
		require.Equal(t, name, got)
	}
	for _, grants := range [][]string{{"source:notes#3", "all"}, {"all", "source:notes#3"}, {"source:notes#3", "source:security#4"}} {
		_, err := oauth.SourceOfGrants(grants)
		require.ErrorContains(t, err, "source:notes#3 needs a client of its own", "%v", grants)
	}
}
