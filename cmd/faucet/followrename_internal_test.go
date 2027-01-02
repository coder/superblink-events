package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

// A subscription names its repository once. It follows that repository
// through a rename that faucet learns from any delivery, renews under the
// name that it was made with, and never moves to the repository that takes
// the name next. A subscription made after that means the new holder.
func TestASubscriptionFollowsItsRepositoryAndNotItsName(t *testing.T) {
	t.Parallel()
	hooks := newCallbacks(t)
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	allow, err := faucet.NewCallbackAllowlist([]string{hooks.URL}, true)
	require.NoError(t, err)
	srv := newLoginServer(t, func(c *loginConfig) {
		c.webhook = &faucet.WebhookDeps{Key: key, Callbacks: allow, AllowInsecureLoopback: true}
	})
	coord := deliveredRepo{id: 701, fullName: "coder/coord"}
	board := deliveredRepo{id: 701, fullName: "coder/superblink-board"}
	taker := deliveredRepo{id: 702, fullName: "coder/coord"}
	srv.deliverRunOf(t, "coord-1", coord)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	orgSecret := srv.client(t, "org-watcher", "/github/mcp", bothScopes, "org:coder")
	repoSecret := srv.client(t, "repo-watcher", "/github/mcp", bothScopes, "repo:coder/coord")
	org := connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, "org-watcher", orgSecret))
	repo := connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, "repo-watcher", repoSecret))
	byRepo := map[string]any{"repo": "coder/coord"}
	byFilter := map[string]any{"owner": "coder", "repos": []string{"coder/coord"}}
	renew := func() {
		t.Helper()
		subscribeOwner(ctx, t, org, hooks.URL+"/repo", byRepo)
		subscribeOwner(ctx, t, org, hooks.URL+"/filter", byFilter)
		subscribeOwner(ctx, t, repo, hooks.URL+"/granted", byRepo)
	}
	requireRuns := func(want ...string) {
		t.Helper()
		_, err := srv.svc.DeliverDue(ctx)
		require.NoError(t, err)
		for _, path := range []string{"/repo", "/filter", "/granted"} {
			require.Equal(t, want, hooks.runsOf(path), path)
		}
	}
	renew()

	srv.deliverRunOf(t, "board-1", board)
	requireRuns(runOf(board))
	renew()
	srv.deliverRunOf(t, "board-2", board)
	requireRuns(runOf(board), runOf(board))

	srv.deliverRunOf(t, "taker-1", taker)
	requireRuns(runOf(board), runOf(board))
	renew()
	srv.deliverRunOf(t, "taker-2", taker)
	srv.deliverRunOf(t, "board-3", board)
	requireRuns(runOf(board), runOf(board), runOf(board))

	subscribeOwner(ctx, t, org, hooks.URL+"/new", byRepo)
	subscribeOwner(ctx, t, org, hooks.URL+"/new-filter", byFilter)
	srv.deliverRunOf(t, "taker-3", taker)
	requireRuns(runOf(board), runOf(board), runOf(board))
	for _, path := range []string{"/new", "/new-filter"} {
		require.Equal(t, []string{runOf(taker)}, hooks.runsOf(path), path)
	}

	// The grant was bound to the repository, not to its name.
	waitFor(ctx, t, repo, map[string]any{"repo": "coder/superblink-board"})
	require.Contains(t, waitError(ctx, t, repo, byRepo), "the grant repo:coder/coord names a repository that has another name now")
}

// After a transfer, a delivery that names the former owner is one that someone
// kept, or the repository came back. Neither owner's org grant covers the
// repository then, and a subscription under one ends at its renewal. A grant of
// the repository itself goes on.
func TestNoOrgGrantCoversARepositoryWhoseOwnerIsInDoubt(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	atCoder := deliveredRepo{id: 711, fullName: "coder/secret"}
	atAcme := deliveredRepo{id: 711, fullName: "acme/secret"}
	srv.deliverRunOf(t, "coder-1", atCoder)
	srv.deliverRunOwnedBy(t, "acme-0", deliveredRepo{id: 712, fullName: "acme/other"}, 88, "acme")
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	sessions := map[string]*mcp.ClientSession{}
	for id, grant := range map[string]string{"coder-org": "org:coder", "acme-org": "org:acme", "repo-only": "repo:coder/secret"} {
		secret := srv.client(t, id, "/github/mcp", bothScopes, grant)
		sessions[id] = connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, id, secret))
	}
	secretRepo := map[string]any{"repo": "coder/secret"}
	waitFor(ctx, t, sessions["coder-org"], secretRepo)

	srv.deliverRunOwnedBy(t, "acme-1", atAcme, 88, "acme")
	waitFor(ctx, t, sessions["acme-org"], secretRepo)
	require.Contains(t, waitError(ctx, t, sessions["coder-org"], secretRepo), "no grant of this service names coder/secret")

	srv.deliverRunOf(t, "coder-2", atCoder)
	for _, id := range []string{"coder-org", "acme-org"} {
		for _, name := range []string{"coder/secret", "acme/secret"} {
			require.Contains(t, waitError(ctx, t, sessions[id], map[string]any{"repo": name}), "no grant of this service names "+name, id)
		}
	}
	waitFor(ctx, t, sessions["repo-only"], secretRepo)
}

// A repository that was deleted and made again under its name has a new ID.
// Once GitHub's repository event tells of the deletion, a renewal takes the new
// one. Without it the renewal keeps the repository that it had, because a
// rename looks the same. A grant of the deleted one covers no other, so a
// subscription under it ends, and does not stay silent.
func TestASubscriptionTakesTheRepositoryThatReplacedADeletedOne(t *testing.T) {
	t.Parallel()
	for name, deleted := range map[string]bool{"deleted": true, "not known to be deleted": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hooks := newCallbacks(t)
			key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{1}, 32))
			require.NoError(t, err)
			allow, err := faucet.NewCallbackAllowlist([]string{hooks.URL}, true)
			require.NoError(t, err)
			srv := newLoginServer(t, func(c *loginConfig) {
				c.webhook = &faucet.WebhookDeps{Key: key, Callbacks: allow, AllowInsecureLoopback: true}
			})
			first := deliveredRepo{id: 721, fullName: "coder/app"}
			again := deliveredRepo{id: 722, fullName: "coder/app"}
			srv.deliverRunOf(t, "first-1", first)
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			connect := func(id, grant string) *mcp.ClientSession {
				return connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, id, srv.client(t, id, "/github/mcp", bothScopes, grant)))
			}
			org, granted := connect("org-watcher", "org:coder"), connect("repo-watcher", "repo:coder/app")
			byRepo := map[string]any{"repo": "coder/app"}
			byFilter := map[string]any{"owner": "coder", "repos": []string{"coder/app"}}
			renew := func() {
				t.Helper()
				subscribeOwner(ctx, t, org, hooks.URL+"/repo", byRepo)
				subscribeOwner(ctx, t, org, hooks.URL+"/filter", byFilter)
			}
			requireRuns := func(byRepo, byFilter int) {
				t.Helper()
				_, err := srv.svc.DeliverDue(ctx)
				require.NoError(t, err)
				require.Len(t, hooks.runsOf("/repo"), byRepo)
				require.Len(t, hooks.runsOf("/filter"), byFilter)
				require.Empty(t, hooks.runsOf("/granted"))
			}
			renew()
			subscribeOwner(ctx, t, granted, hooks.URL+"/granted", byRepo)

			if deleted {
				srv.postRepositoryDeleted(t, "gone", first)
			}
			// No repository has the name yet, so the renewal has nothing to take.
			renew()
			subscribeOwner(ctx, t, granted, hooks.URL+"/granted", byRepo)
			requireRuns(0, 0)

			srv.deliverRunOf(t, "again-1", again)
			requireRuns(0, 0)
			renew()
			srv.deliverRunOf(t, "again-2", again)
			if !deleted {
				requireRuns(0, 0)
				subscribeOwner(ctx, t, granted, hooks.URL+"/granted", byRepo)
				return
			}
			// The renewal goes on from the same point in time on the line of the new
			// repository, so the event before it comes too. The line of the owner
			// was read past it already.
			requireRuns(2, 1)
			require.ErrorContains(t, trySubscribe(ctx, granted, hooks.URL+"/granted", byRepo), "names a repository that has another name now, and coder/app is another one")
			require.Equal(t, []string{""}, hooks.runsOf("/granted"), "the notice that the subscription ended, which names no run")
		})
	}
}

// postRepositoryDeleted posts GitHub's repository event for the deletion of
// repo, a repository of coder.
func (s *loginServer) postRepositoryDeleted(t *testing.T, delivery string, repo deliveredRepo) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"action": "deleted", "repository": map[string]any{
		"id": repo.id, "full_name": repo.fullName, "owner": map[string]any{"id": coderID, "login": "coder", "type": "Organization"},
	}})
	require.NoError(t, err)
	s.postAnswered(t, "repository", delivery, body, http.StatusAccepted)
}
