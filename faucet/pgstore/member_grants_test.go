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
	for _, revoke := range []string{"membership", "unrelated repository", "subscribe scope", "disable", "concurrent renewal"} {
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
	private := sub(`{"all":true,"author_member_of":["7"],"sender_member_of":["7"]}`)
	for _, s := range []faucet.Subscription{public, private} {
		_, err := store.UpsertSubscription(ctx, s, now, 10)
		require.NoError(t, err)
	}
	_, err = store.UpsertSubscription(ctx, sub(`{"all":true,"sender_member_of":["8"]}`), now, 10)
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
	case "concurrent renewal":
		tx, beginErr := db.BeginTx(ctx, nil)
		require.NoError(t, beginErr)
		t.Cleanup(func() { _ = tx.Rollback() })
		_, err = tx.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY['all'] WHERE client_id = $1`, client.ID)
		require.NoError(t, err)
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
