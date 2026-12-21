package pgstore_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/oauth"
	"github.com/coder/superblink-events/faucet/pgstore"
	"github.com/coder/superblink-events/internal/pgtest"
)

func TestMembershipRevocationEndsOnlyPrivateSubscriptions(t *testing.T) {
	t.Parallel()
	for _, revoke := range []string{
		"membership", "unrelated repository", "subscribe scope", "disable", "case only",
		"concurrent renewal", "concurrent target removal", "expired during renewal",
	} {
		t.Run(revoke, func(t *testing.T) {
			t.Parallel()
			testMembershipRevocation(t, revoke)
		})
	}
}

func testMembershipRevocation(t *testing.T, revoke string) {
	t.Helper()
	ctx, now := t.Context(), time.Now().UTC()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	client, err := oauth.NewSecretlessClient("ci", "https://example.org/github/mcp", faucet.AllScopes(), []string{"all", "members:7", "repo:other/project"}, now)
	require.NoError(t, err)
	require.NoError(t, store.InsertClient(ctx, client))

	sub := func(args string) faucet.Subscription {
		s := faucet.Subscription{
			Principal: faucet.ServiceLogin(client.ID), CallbackURL: "https://example.org/events",
			EventType: "pr.activity", EventTypes: []string{"pr.opened"}, Arguments: []byte(args),
			Target: faucet.AllTarget(), SecretEnc: []byte{1}, ExpiresAt: now.Add(time.Hour),
		}
		s.KeyHash = faucet.NewSubscriptionKeyHash(s.Principal, s.CallbackURL, s.EventType, s.Arguments)
		return s
	}
	public := sub(`{"all":true}`)
	private := sub(`{"all":true,"membership":{"org_id":7,"author":true,"sender":true}}`)
	for _, s := range []faucet.Subscription{public, private} {
		_, err := store.UpsertSubscription(ctx, s, now, 10)
		require.NoError(t, err)
	}
	_, err = store.UpsertSubscription(ctx, sub(`{"all":true,"membership":{"org_id":8,"sender":true}}`), now, 10)
	require.ErrorIs(t, err, faucet.ErrMembershipAccess)
	ok, err := store.EnqueueDeliveries(ctx, now, faucet.Enqueue{Key: private.KeyHash, NewScannedThrough: 1,
		Deliveries: []faucet.NewDelivery{{EventID: 1, MessageID: "msg_example"}}})
	require.NoError(t, err)
	require.True(t, ok)
	switch revoke {
	case "membership":
		_, err = store.UpdateClient(ctx, client.ID, oauth.ClientUpdate{Grants: []string{"all"}})
	case "unrelated repository":
		_, err = store.UpdateClient(ctx, client.ID, oauth.ClientUpdate{Grants: []string{"all", "members:7"}})
	case "subscribe scope":
		_, err = store.UpdateClient(ctx, client.ID, oauth.ClientUpdate{Scopes: []faucet.Scope{faucet.ScopeEventsRead}})
	case "disable":
		_, err = store.DisableClient(ctx, client.ID, now)
	case "case only":
		grants, err := oauth.RebindGrants(ctx, store, client.Grants, []string{"all", "members:7", "repo:Other/Project"})
		require.NoError(t, err)
		_, err = store.UpdateClient(ctx, client.ID, oauth.ClientUpdate{Grants: grants})
		require.NoError(t, err)
		_, claimed, err := store.ClaimDelivery(ctx, now, time.Minute, nil)
		require.NoError(t, err)
		require.True(t, claimed, "changing the case of a repository name removes no grant or queued delivery")
		return
	case "concurrent renewal", "concurrent target removal", "expired during renewal":
		tx, beginErr := db.BeginTx(ctx, nil)
		require.NoError(t, beginErr)
		t.Cleanup(func() { _ = tx.Rollback() })
		// Hold the client first, as an operator update does. A renewal must
		// wait here before trying to remove an expired subscription.
		_, err = tx.ExecContext(ctx, `SELECT client_id FROM faucet_service_clients WHERE client_id = $1 FOR NO KEY UPDATE`, client.ID)
		require.NoError(t, err)
		if revoke == "expired during renewal" {
			now = private.ExpiresAt
			private.ExpiresAt = now.Add(time.Hour)
		}
		renewed := make(chan error, 1)
		go func() {
			_, err := store.UpsertSubscription(ctx, private, now, 10)
			renewed <- err
		}()
		require.Eventually(t, func() bool {
			var blocked bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&blocked)
			return err == nil && blocked
		}, 10*time.Second, 20*time.Millisecond, "renewal never waited on the uncommitted revocation")
		if revoke == "concurrent target removal" {
			_, err = tx.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY['repo:other/project','members:7'] WHERE client_id = $1`, client.ID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY['all'] WHERE client_id = $1`, client.ID)
		}
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
		require.ErrorIs(t, <-renewed, faucet.ErrMembershipAccess)
	}
	require.NoError(t, err)
	_, claimed, err := store.ClaimDelivery(ctx, now, time.Minute, nil)
	require.NoError(t, err)
	require.False(t, claimed)
	if revoke != "unrelated repository" {
		_, err = store.UpsertSubscription(ctx, private, now, 10)
		require.ErrorIs(t, err, faucet.ErrMembershipAccess)
	}
	ended, err := store.DeleteSubscription(ctx, private.Principal, private.KeyHash)
	require.NoError(t, err)
	require.False(t, ended)
	ended, err = store.DeleteSubscription(ctx, public.Principal, public.KeyHash)
	require.NoError(t, err)
	require.True(t, ended)
}

func TestMembershipWriteRechecksTheResolvedTarget(t *testing.T) {
	t.Parallel()
	ctx, now := t.Context(), time.Now().UTC()
	db := newDatabase(t, pgtest.URL(t))
	db.SetMaxOpenConns(1) // All lookups must use the transaction's connection.
	store := pgstore.New(db)
	require.NoError(t, store.RecordOwner(ctx, faucet.Owner{ID: 7, Login: "coder"}))
	require.NoError(t, store.RecordRepository(ctx, faucet.Repository{ID: 42, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/project"}, now))
	client, err := oauth.NewSecretlessClient("ci", "https://example.org/github/mcp", faucet.AllScopes(), []string{"org:before-rename#7", "members:7"}, now)
	require.NoError(t, err)
	require.NoError(t, store.InsertClient(ctx, client))
	write := func(target faucet.Target, arguments string) error {
		s := faucet.Subscription{
			Principal: faucet.ServiceLogin(client.ID), CallbackURL: "https://example.org/events",
			EventType: "pr.activity", EventTypes: []string{"pr.opened"}, Arguments: []byte(arguments),
			Target: target, SecretEnc: []byte{1}, ExpiresAt: now.Add(time.Hour),
		}
		s.KeyHash = faucet.NewSubscriptionKeyHash(s.Principal, s.CallbackURL, s.EventType, s.Arguments)
		_, err := store.UpsertSubscription(ctx, s, now, 10)
		return err
	}
	const owner = `{"owner":"coder","membership":{"org_id":7,"author":true}}`
	const repo = `{"repo":"coder/project","membership":{"org_id":7,"sender":true}}`
	require.NoError(t, write(faucet.OwnerTarget(7), owner))
	require.NoError(t, write(faucet.RepoTarget(42), repo))
	// A stale renewal names the same subscription key but a different
	// numeric target. Neither denial may end the new target's subscription.
	require.ErrorIs(t, write(faucet.OwnerTarget(8), owner), faucet.ErrMembershipAccess)
	require.ErrorIs(t, write(faucet.RepoTarget(43), repo), faucet.ErrMembershipAccess)
	remaining, err := store.DeleteSubscriptionsOf(ctx, faucet.ServiceLogin(client.ID))
	require.NoError(t, err)
	require.EqualValues(t, 2, remaining)
	_, err = store.UpdateClient(ctx, client.ID, oauth.ClientUpdate{Grants: []string{"repo:Coder/Project", "members:7"}})
	require.NoError(t, err)
	require.ErrorIs(t, write(faucet.OwnerTarget(7), owner), faucet.ErrMembershipAccess)
	require.NoError(t, write(faucet.RepoTarget(42), repo))
}
