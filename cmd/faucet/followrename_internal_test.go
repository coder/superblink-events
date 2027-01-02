package main

import (
	"bytes"
	"context"
	"testing"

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

// A kept delivery from before a transfer, sent again under a new GUID, gives
// the former owner's org grant no access to the repository.
func TestAReplayFromBeforeATransferGivesTheFormerOwnerNothing(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	before := deliveredRepo{id: 711, fullName: "coder/secret"}
	after := deliveredRepo{id: 711, fullName: "acme/secret"}
	srv.deliverRunOf(t, "before-1", before)
	secret := srv.client(t, "org-watcher", "/github/mcp", bothScopes, "org:coder")
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	org := connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, "org-watcher", secret))
	waitFor(ctx, t, org, map[string]any{"repo": "coder/secret"})

	srv.deliverRunOwnedBy(t, "after-1", after, 88, "acme")
	srv.deliverRunOf(t, "replay-1", before)
	for _, name := range []string{"coder/secret", "acme/secret"} {
		require.Contains(t, waitError(ctx, t, org, map[string]any{"repo": name}), "no grant of this service names "+name)
	}
}
