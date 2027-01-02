package faucet_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

// rename gives the repository that testRepo named the name to, and testRepo to
// another repository, as the harness's authorizer sees it.
func (d *deliverHarness) rename(to string) {
	d.authz.mu.Lock()
	defer d.authz.mu.Unlock()
	d.authz.repos[to] = d.authz.repos[testRepo]
	d.authz.repos[testRepo] = otherRepoID
}

func (d *deliverHarness) targets() []faucet.Target {
	var targets []faucet.Target
	for _, row := range d.rows() {
		targets = append(targets, row.Target)
	}
	return targets
}

// A subscriber that was down while its subscription expired comes back to the
// repository that it subscribed to, although another one has the name by now.
// An unsubscribe and a long absence forget the repository.
func TestALapsedSubscriptionComesBackToItsRepository(t *testing.T) {
	t.Parallel()
	for name, subscribe := range map[string]func(d *deliverHarness, ep hookEndpoint){
		"curated": func(d *deliverHarness, ep hookEndpoint) { d.subscribeEndpoint(ep) },
		"raw":     func(d *deliverHarness, ep hookEndpoint) { d.subscribeRaw("github.push", ep) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newRawDeliverHarness(t)
			ep := d.endpoint("/hook")
			subscribe(d, ep)
			d.rename("octo/renamed")
			purge := func() {
				t.Helper()
				_, err := d.svc.Purge(d.ctx, d.clock.Now().Add(-time.Hour))
				require.NoError(t, err)
			}

			d.advance(29 * 24 * time.Hour)
			purge()
			require.Empty(t, d.rows())
			subscribe(d, ep)
			require.Equal(t, []faucet.Target{faucet.RepoTarget(repoID)}, d.targets())

			d.advance(31 * 24 * time.Hour)
			purge()
			subscribe(d, ep)
			require.Equal(t, []faucet.Target{faucet.RepoTarget(otherRepoID)}, d.targets(), "the name means its holder again")
		})
	}
}

func TestAnUnsubscribeForgetsTheRepository(t *testing.T) {
	t.Parallel()
	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.rename("octo/renamed")
	require.Nil(t, d.unsubscribe(ep.args, d.rcv.url(ep.path)))
	d.subscribeEndpoint(ep)
	require.Equal(t, []faucet.Target{faucet.RepoTarget(otherRepoID)}, d.targets())
}

// A renewal checks the access to the repository that the subscription is bound
// to, and access to the one that has the name by now does not stand in for it.
func TestARenewalIsRefusedWhenItsRepositoryCannotBeRead(t *testing.T) {
	t.Parallel()
	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.authz.mu.Lock()
	d.authz.repos[testRepo] = otherRepoID
	d.authz.mu.Unlock()

	denied := d.subscribeError(subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret))
	require.EqualValues(t, codeForbidden, denied.Code)
	require.Empty(t, d.rows())
	d.subscribeEndpoint(ep)
	require.Equal(t, []faucet.Target{faucet.RepoTarget(otherRepoID)}, d.targets(), "the refused subscription is gone, so this one is new")
}

// The repos of a raw poll lease are repositories too, so a delivery that comes
// under a new name between two polls is stored for it.
func TestAPollLeaseFollowsTheRepositoriesItNames(t *testing.T) {
	t.Parallel()
	github := newNamesStub(t)
	h := newRawPollHarness(t, asCaller(newServicePrincipal(t), orgGrants()), func(d *faucet.Deps) { d.RecordRepositories, d.Redelivered = true, noRedeliveries }, askingGitHub(github))
	push := func(delivery string, r ownedRepo) string {
		return h.deliver("push", delivery, raw(map[string]any{"ref": "refs/heads/main", "repository": r.repository()}))
	}
	renamed := ownedRepo{id: coderA.id, fullName: "coder/renamed", ownerID: coderA.ownerID}
	require.Equal(t, "ignored", push("before", coderA))
	narrowed := args("owner", "coder", "repos", []string{"Coder/A", "coder/later"})
	opened := h.pollRaw("github.push", narrowed, "")

	h.clock.Advance(time.Second)
	require.Equal(t, "stored", push("after", renamed))
	require.Equal(t, "ignored", push("other", coderB))
	require.Equal(t, "stored", push("later", ownedRepo{id: 909, fullName: "coder/later", ownerID: coderA.ownerID}),
		"a name that no delivery had carried matches the first one that does")
	page := h.pollRaw("github.push", narrowed, opened.Cursor)
	require.Equal(t, []string{"after", "later"}, page.eventIDs())
}

// GitHub answers for a repository ID under /repositories, whatever the
// repository is called.
func TestTokenAuthorizerRepoByIDFresh(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		denied bool
		failed bool
	}{
		"readable":               {status: http.StatusOK, body: `{"id":42}`},
		"not found":              {status: http.StatusNotFound, body: `{}`, denied: true},
		"another repository":     {status: http.StatusOK, body: `{"id":43}`, failed: true},
		"GitHub does not answer": {status: http.StatusBadGateway, body: `{}`, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			paths := make(chan string, 1)
			stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				reply(tc.status, tc.body)(w, r)
			})
			err := faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}.RepoByIDFresh(context.Background(), principal(t), repoID, testRepo)
			switch {
			case tc.denied:
				require.ErrorIs(t, err, faucet.ErrNoAccess)
			case tc.failed:
				require.Error(t, err)
				require.NotErrorIs(t, err, faucet.ErrNoAccess)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, "/repositories/42", <-paths)
		})
	}
}
