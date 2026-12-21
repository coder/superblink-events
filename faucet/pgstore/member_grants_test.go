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
	ctx, now := t.Context(), time.Now().UTC()
	store := pgstore.New(newDatabase(t, pgtest.URL(t)))
	client, err := oauth.NewSecretlessClient("ci", "https://example.org/github/mcp", faucet.AllScopes(), []string{"all", "members:7"}, now)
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
	require.Error(t, err)
	ok, err := store.EnqueueDeliveries(ctx, now, faucet.Enqueue{Key: private.KeyHash, NewScannedThrough: 1,
		Deliveries: []faucet.NewDelivery{{EventID: 1, MessageID: "msg_example"}}})
	require.NoError(t, err)
	require.True(t, ok)
	_, err = store.UpdateClient(ctx, client.ID, oauth.ClientUpdate{Grants: []string{"all"}})
	require.NoError(t, err)
	_, claimed, err := store.ClaimDelivery(ctx, now, time.Minute, nil)
	require.NoError(t, err)
	require.False(t, claimed)
	_, err = store.UpsertSubscription(ctx, private, now, 10)
	require.Error(t, err, "a subscription that passed the initial check before revocation cannot renew")
	ended, err := store.DeleteSubscription(ctx, private.Principal, private.KeyHash)
	require.NoError(t, err)
	require.False(t, ended)
	ended, err = store.DeleteSubscription(ctx, public.Principal, public.KeyHash)
	require.NoError(t, err)
	require.True(t, ended)
}
