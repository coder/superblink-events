package pgstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
	"github.com/coder/superblink-events/internal/pgtest"
)

// An instance of the build before this column counts no send and sets no count
// back, so a subscription can hold a count while it owes no gap. A gap that
// starts then, a purge gap or a lost gap, starts its count at 0, so the count
// that was left cannot shorten it.
func TestAGapThatStartsWhileNoneIsOwedStartsItsCountOfSendsAnew(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	args := json.RawMessage(`{"repo":"octo/repo"}`)
	url := "https://hooks.example.test/gaps"
	sub, err := store.UpsertSubscription(ctx, faucet.Subscription{
		KeyHash: faucet.NewSubscriptionKeyHash("octocat", url, "ci.run_completed", args), Principal: "octocat", CallbackURL: url,
		EventType: "ci.run_completed", EventTypes: []string{"ci.run_completed"}, Arguments: args, Target: faucet.RepoTarget(42),
		SecretEnc: []byte("sealed"), ExpiresAt: now.Add(time.Hour),
	}, now, 10)
	require.NoError(t, err)
	leaveCount := func() {
		t.Helper()
		_, err := db.ExecContext(ctx, `UPDATE faucet_subscriptions SET gap_attempts = 4`)
		require.NoError(t, err)
	}
	claimFirst := func(what string) {
		t.Helper()
		claim, ok, err := store.ClaimGap(ctx, now, faucet.DeliveryLease, nil)
		require.NoError(t, err)
		require.True(t, ok, "the %s is owed", what)
		require.EqualValues(t, 1, claim.Ref.Attempt, "the %s starts its count anew", what)
		require.NoError(t, store.FinishGap(ctx, claim.Ref))
	}

	ev, _, err := store.InsertEvent(ctx, faucet.Event{Source: "github", DeliveryID: "gaps-1", Type: "ci.run_completed", RepoID: 42, OwnerID: 7, RepoName: "octo/repo", Data: json.RawMessage(`{}`)})
	require.NoError(t, err)
	leaveCount()
	won, err := store.EnqueueDeliveries(ctx, now, faucet.Enqueue{Key: sub.KeyHash, ExpectedScannedThrough: sub.Cursor, NewScannedThrough: ev.ID, GapThrough: ev.ID,
		Deliveries: []faucet.NewDelivery{{EventID: ev.ID, MessageID: "msg_gaps_1"}}})
	require.NoError(t, err)
	require.True(t, won)
	claimFirst("purge gap")

	leaveCount()
	delivery, ok, err := store.ClaimDelivery(ctx, now, faucet.DeliveryLease, nil)
	require.NoError(t, err)
	require.True(t, ok)
	res, err := store.FinishDelivery(ctx, delivery.Ref, now, faucet.Finish{Kind: faucet.FinishGiveUp, Gap: true})
	require.NoError(t, err)
	require.True(t, res.GapOwed)
	claimFirst("lost gap")
}
