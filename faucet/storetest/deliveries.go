package storetest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

const testLease = faucet.DeliveryLease

var deliverySubtests = []subtest{
	{"ScanTargetsListsLiveSubscriptionsBehindTheHead", scanTargetsListsLiveSubscriptionsBehindTheHead},
	{"ScanTargetsSkipsSubscriptionsAtThePendingCap", scanTargetsSkipsSubscriptionsAtThePendingCap},
	{"ScanTargetsPassesOverThePrincipalsItIsToldTo", scanTargetsPassesOverThePrincipalsItIsToldTo},
	{"ScanTargetsNeedsAnEventOfTheSubscriptionsRepositoryAndType", scanTargetsNeedsAnEventOfTheSubscriptionsRepositoryAndType},
	{"ScanTargetsIncludesASubscriptionThatAPurgeOvertook", scanTargetsIncludesASubscriptionThatAPurgeOvertook},
	{"ScanTargetsMatchEveryStoredTypeOfTheSubscription", scanTargetsMatchEveryStoredTypeOfTheSubscription},
	{"EnqueueDeliveriesMovesThePositionOnlyForTheCaller", enqueueDeliveriesMovesThePositionOnlyForTheCaller},
	{"EnqueueDeliveriesWinsOnceUnderConcurrency", enqueueDeliveriesWinsOnceUnderConcurrency},
	{"EnqueueDeliveriesValidatesInput", enqueueDeliveriesValidatesInput},
	{"ClaimDeliveryReturnsTheDeliveryWithItsEventSecretAndWatermark", claimDeliveryReturnsTheDeliveryWithItsEventSecretAndWatermark},
	{"ClaimsCarryThePreviousSecret", claimsCarryThePreviousSecret},
	{"ClaimDeliveryPassesOverTheOriginsItIsToldTo", claimDeliveryPassesOverTheOriginsItIsToldTo},
	{"ClaimsSkipTheOriginThatCallbackOriginNamesForAnyWayOfWritingTheURL", claimsSkipTheOriginThatCallbackOriginNamesForAnyWayOfWritingTheURL},
	{"ClaimGapHandsOutARecordedGapToOneCallerUntilItIsFinished", claimGapHandsOutARecordedGapToOneCallerUntilItIsFinished},
	{"FinishGapIgnoresAnOlderIncarnationAndKeepsANewerGap", finishGapIgnoresAnOlderIncarnationAndKeepsANewerGap},
	{"EnqueueDeliveriesKeepsAnOwedGapAndItsHigherMark", enqueueDeliveriesKeepsAnOwedGapAndItsHigherMark},
	{"ClaimGapSkipsExpiredSubscriptions", claimGapSkipsExpiredSubscriptions},
	{"FailGapSetsWhenTheNextSendIsDueOnlyForTheCurrentSend", failGapSetsWhenTheNextSendIsDueOnlyForTheCurrentSend},
	{"FailGapLapsesTheSubscriptionAfterTheLastSend", failGapLapsesTheSubscriptionAfterTheLastSend},
	{"FinishGapStartsTheCountOfSendsAnew", finishGapStartsTheCountOfSendsAnew},
	{"FinishDeliveryGiveUpOwesAGapBelowWhatTheSubscriberStillLacks", finishDeliveryGiveUpOwesAGapBelowWhatTheSubscriberStillLacks},
	{"ClaimGapRaisesTheCursorOfALostGapToThePurgeMark", claimGapRaisesTheCursorOfALostGapToThePurgeMark},
	{"ClaimGapMergesAPurgeGapAndALostGapAtThePurgeMark", claimGapMergesAPurgeGapAndALostGapAtThePurgeMark},
	{"FinishGapKeepsALostGapThatAGiveUpRaisedWhileTheEnvelopeWasOut", finishGapKeepsALostGapThatAGiveUpRaisedWhileTheEnvelopeWasOut},
	{"FinishDeliveryRaisesNoGapForAnAttemptItRefuses", finishDeliveryRaisesNoGapForAnAttemptItRefuses},
	{"ClaimGapPassesOverALostGapOfAnExpiredOrRecreatedSubscription", claimGapPassesOverALostGapOfAnExpiredOrRecreatedSubscription},
	{"ClaimDeliveryHoldsTheWatermarkAtAnOwedLostGap", claimDeliveryHoldsTheWatermarkAtAnOwedLostGap},
	{"ClaimDeliveryHoldsTheWatermarkBelowThePurgeMarkWhileAPurgeGapIsOwed", claimDeliveryHoldsTheWatermarkBelowThePurgeMarkWhileAPurgeGapIsOwed},
	{"ClaimDeliveryGivesOneAttemptToOneCaller", claimDeliveryGivesOneAttemptToOneCaller},
	{"ClaimDeliveryLeaseRunsOutAndTheNextAttemptCounts", claimDeliveryLeaseRunsOutAndTheNextAttemptCounts},
	{"ClaimDeliverySkipsExpiredSubscriptions", claimDeliverySkipsExpiredSubscriptions},
	{"ClaimDeliveryReturnsNoEventAfterAPurge", claimDeliveryReturnsNoEventAfterAPurge},
	{"FinishDeliveryNeedsTheCurrentAttempt", finishDeliveryNeedsTheCurrentAttempt},
	{"FinishDeliveryIgnoresAnAttemptOfAnOlderIncarnation", finishDeliveryIgnoresAnAttemptOfAnOlderIncarnation},
	{"FinishDeliveryRetryReschedulesAndRecordsTheFailure", finishDeliveryRetryReschedulesAndRecordsTheFailure},
	{"FinishDeliveryDeliveredEndsTheDeliveryAndClearsTheFailure", finishDeliveryDeliveredEndsTheDeliveryAndClearsTheFailure},
	{"FinishDeliveryGiveUpRecordsOnlyWhatTheEndpointSaid", finishDeliveryGiveUpRecordsOnlyWhatTheEndpointSaid},
	{"FinishDeliveryDeadDeletesTheSubscriptionOnlyForTheSameSealedSecret", finishDeliveryDeadDeletesTheSubscriptionOnlyForTheSameSealedSecret},
	{"FinishDeliveryDeadOwesAGapWhenARenewalKeptTheSubscription", finishDeliveryDeadOwesAGapWhenARenewalKeptTheSubscription},
	{"FinishDeliveryDeadThatDeletesTheSubscriptionOwesNoGap", finishDeliveryDeadThatDeletesTheSubscriptionOwesNoGap},
	{"FinishDeliveryValidatesInput", finishDeliveryValidatesInput},
	{"WatermarkStaysBelowTheLowestUnsentEvent", watermarkStaysBelowTheLowestUnsentEvent},
	{"ExpireDeliveriesLeavesLiveSubscriptionsAndHeldClaims", expireDeliveriesLeavesLiveSubscriptionsAndHeldClaims},
	{"DeletingASubscriptionEndsItsDeliveries", deletingASubscriptionEndsItsDeliveries},
	{"DeleteSubscriptionsOfEndsEveryRowOfThePrincipal", deleteSubscriptionsOfEndsEveryRowOfThePrincipal},
	{"ScanPositionStartsAtTheCursorAndSurvivesARefresh", scanPositionStartsAtTheCursorAndSurvivesARefresh},
	{"PurgeLeavesBelowTheMarkOnlyTheSubscriptionsThatLostEvents", purgeLeavesBelowTheMarkOnlyTheSubscriptionsThatLostEvents},
	{"PurgeMovesASubscriptionPastEventsOfAnotherTypeOfItsRepository", purgeMovesASubscriptionPastEventsOfAnotherTypeOfItsRepository},
	{"PurgeReadsTheStoredTypesAndNotTheEventName", purgeReadsTheStoredTypesAndNotTheEventName},
	{"ClaimDeliveryCarriesTheRepositoryTheSubscriptionIsGrantedNow", claimDeliveryCarriesTheRepositoryTheSubscriptionIsGrantedNow},
}

// rig is one subscription of repository 42 at cursor 0, and a log of events.
type rig struct {
	t       *testing.T
	s       faucet.Store
	ctx     context.Context
	now     time.Time
	sub     faucet.Subscription
	events  []faucet.Event
	scanned int64
}

func newRig(t *testing.T, s faucet.Store, events int) *rig {
	t.Helper()
	r := &rig{t: t, s: s, ctx: context.Background(), now: subscriptionBase}
	r.sub = subscriptionAt(1, r.now.Add(time.Hour))
	r.sub.Cursor = 0
	_, err := s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	for range events {
		r.addEvent()
	}
	return r
}

func (r *rig) addEvent() faucet.Event {
	r.t.Helper()
	ev, _, err := r.s.InsertEvent(r.ctx, newEvent(fmt.Sprintf("delivery-%d", len(r.events)+1)))
	require.NoError(r.t, err)
	r.events = append(r.events, ev)
	return ev
}

func messageIDOf(ev faucet.Event) string { return fmt.Sprintf("msg_%d", ev.ID) }

func (r *rig) enqueue(events ...faucet.Event) {
	r.t.Helper()
	e := faucet.Enqueue{Key: r.sub.KeyHash, ExpectedScannedThrough: r.scanned, NewScannedThrough: events[len(events)-1].ID}
	for _, ev := range events {
		e.Deliveries = append(e.Deliveries, faucet.NewDelivery{EventID: ev.ID, MessageID: messageIDOf(ev)})
	}
	won, err := r.s.EnqueueDeliveries(r.ctx, r.now, e)
	require.NoError(r.t, err)
	require.True(r.t, won)
	r.scanned = e.NewScannedThrough
}

func (r *rig) recordGap(through int64) {
	r.t.Helper()
	e := faucet.Enqueue{Key: r.sub.KeyHash, ExpectedScannedThrough: r.scanned, NewScannedThrough: through, GapThrough: through}
	won, err := r.s.EnqueueDeliveries(r.ctx, r.now, e)
	require.NoError(r.t, err)
	require.True(r.t, won)
	r.scanned = through
}

func (r *rig) claim(now time.Time) (faucet.DeliveryClaim, bool) {
	r.t.Helper()
	claim, ok, err := r.s.ClaimDelivery(r.ctx, now, testLease, nil)
	require.NoError(r.t, err)
	return claim, ok
}

func (r *rig) mustClaim(now time.Time) faucet.DeliveryClaim {
	r.t.Helper()
	claim, ok := r.claim(now)
	require.True(r.t, ok, "a delivery is due at %s", now)
	return claim
}

func (r *rig) finish(ref faucet.DeliveryRef, now time.Time, f faucet.Finish) faucet.FinishResult {
	r.t.Helper()
	res, err := r.s.FinishDelivery(r.ctx, ref, now, f)
	require.NoError(r.t, err)
	return res
}

func (r *rig) targets(now time.Time, maxPending int32) []faucet.ScanTarget {
	r.t.Helper()
	targets, err := r.s.ScanTargets(r.ctx, now, maxPending, 100)
	require.NoError(r.t, err)
	return targets
}

// status reads the subscription's recorded delivery status through a refresh,
// which keeps it.
func (r *rig) status() faucet.DeliveryStatus {
	r.t.Helper()
	row, err := r.s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(r.t, err)
	return row.Status
}

func (r *rig) pending() int32 {
	r.t.Helper()
	r.addEvent()
	for _, target := range r.targets(r.now, faucet.MaxPendingDeliveries) {
		if target.KeyHash == r.sub.KeyHash {
			return target.Pending
		}
	}
	r.t.Fatal("the subscription is not a scan target")
	return 0
}

func scanTargetsListsLiveSubscriptionsBehindTheHead(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	head := r.events[2].ID

	caughtUp := subscriptionAt(2, r.now.Add(time.Hour))
	caughtUp.Cursor = head
	lapsed := subscriptionAt(3, r.now.Add(time.Minute))
	lapsed.Cursor = 0
	ahead := subscriptionAt(4, r.now.Add(time.Hour))
	ahead.Cursor = r.events[0].ID
	for _, sub := range []faucet.Subscription{caughtUp, lapsed, ahead} {
		_, err := s.UpsertSubscription(r.ctx, sub, r.now, 10)
		require.NoError(t, err)
	}

	later := r.now.Add(2 * time.Minute)
	targets := r.targets(later, 10)
	require.Len(t, targets, 2, "the caught up subscription and the lapsed one are not targets")
	require.Equal(t, r.sub.KeyHash, targets[0].KeyHash, "the subscription furthest behind comes first")
	require.Equal(t, ahead.KeyHash, targets[1].KeyHash)
	require.Equal(t, r.sub.Principal, targets[0].Principal, "a target names the principal that owns it")
	first := targets[0]
	require.Equal(t, []string{"ci.run_completed"}, first.EventTypes)
	require.JSONEq(t, `{"repo":"octo/repo"}`, string(first.Arguments))
	require.Equal(t, faucet.RepoTarget(42), first.Target)
	require.EqualValues(t, 0, first.ScannedThrough)
	require.Zero(t, first.Pending)

	limited, err := s.ScanTargets(r.ctx, later, 10, 1)
	require.NoError(t, err)
	require.Len(t, limited, 1, "the limit applies")
	require.Equal(t, r.sub.KeyHash, limited[0].KeyHash)

	r.enqueue(r.events...)
	targets = r.targets(later, 10)
	require.Len(t, targets, 1, "a subscription that has read to the head is not a target")
	require.Equal(t, ahead.KeyHash, targets[0].KeyHash)
}

func scanTargetsPassesOverThePrincipalsItIsToldTo(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	other := newSubscription("hubot", "https://hooks.example.test/hubot", r.now.Add(time.Hour))
	other.Cursor = 0
	_, err := s.UpsertSubscription(r.ctx, other, r.now, 10)
	require.NoError(t, err)

	keys := func(skip ...string) []faucet.SubscriptionKeyHash {
		t.Helper()
		targets, err := s.ScanTargets(r.ctx, r.now, 10, 100, skip...)
		require.NoError(t, err)
		var out []faucet.SubscriptionKeyHash
		for _, target := range targets {
			out = append(out, target.KeyHash)
		}
		return out
	}
	require.ElementsMatch(t, []faucet.SubscriptionKeyHash{r.sub.KeyHash, other.KeyHash}, keys())
	require.Equal(t, []faucet.SubscriptionKeyHash{other.KeyHash}, keys(r.sub.Principal))
	require.Empty(t, keys(r.sub.Principal, "hubot"))
}

func scanTargetsSkipsSubscriptionsAtThePendingCap(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	r.enqueue(r.events[:2]...)
	r.addEvent()

	require.Len(t, r.targets(r.now, 3), 1, "two unsent deliveries are under a cap of 3")
	targets := r.targets(r.now, 2)
	require.Empty(t, targets, "a subscription with as many unsent deliveries as the cap is not a target")
	targets = r.targets(r.now, 3)
	require.Len(t, targets, 1)
	require.EqualValues(t, 2, targets[0].Pending)
}

func scanTargetsNeedsAnEventOfTheSubscriptionsRepositoryAndType(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	other := func(repoID int64, eventType string) {
		t.Helper()
		ev := newEvent(fmt.Sprintf("other-%d-%s", repoID, eventType))
		ev.RepoID, ev.Type = repoID, eventType
		_, _, err := s.InsertEvent(r.ctx, ev)
		require.NoError(t, err)
	}

	other(43, "ci.run_completed")
	other(42, "pr.closed")
	require.Empty(t, r.targets(r.now, 10), "events of another repository or another type are nothing to read")

	other(42, "ci.run_completed")
	targets := r.targets(r.now, 10)
	require.Len(t, targets, 1, "an event of the subscription's repository and type is")
	require.EqualValues(t, 0, targets[0].ScannedThrough)
}

func scanTargetsIncludesASubscriptionThatAPurgeOvertook(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	_, err := s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)

	targets := r.targets(r.now, 10)
	require.Len(t, targets, 1, "the purge mark is the head, and the subscription is below it")
	require.EqualValues(t, 0, targets[0].ScannedThrough)
}

// newFamilyRig is a rig whose subscription has an event name that is no stored
// type, and two stored types.
func newFamilyRig(t *testing.T, s faucet.Store) *rig {
	t.Helper()
	r := &rig{t: t, s: s, ctx: context.Background(), now: subscriptionBase}
	r.sub = subscriptionAt(1, r.now.Add(time.Hour))
	r.sub.EventType, r.sub.EventTypes, r.sub.Cursor = "ci.runs", []string{"ci.run_completed", "ci.run_requested"}, 0
	r.sub.KeyHash = faucet.NewSubscriptionKeyHash(r.sub.Principal, r.sub.CallbackURL, r.sub.EventType, r.sub.Arguments)
	_, err := s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	return r
}

func (r *rig) addEventOf(eventType string) faucet.Event {
	r.t.Helper()
	ev := newEvent(fmt.Sprintf("%s-%d", eventType, len(r.events)+1))
	ev.Type = eventType
	stored, _, err := r.s.InsertEvent(r.ctx, ev)
	require.NoError(r.t, err)
	r.events = append(r.events, stored)
	time.Sleep(2 * time.Millisecond)
	return stored
}

func scanTargetsMatchEveryStoredTypeOfTheSubscription(t *testing.T, s faucet.Store) {
	r := newFamilyRig(t, s)
	r.addEventOf("pr.closed")
	require.Empty(t, r.targets(r.now, 10), "an event of a type that the subscription does not store is nothing to read")

	ev := r.addEventOf("ci.run_requested")
	targets := r.targets(r.now, 10)
	require.Len(t, targets, 1, "an event of any stored type of the subscription is")
	require.Equal(t, r.sub.EventTypes, targets[0].EventTypes)

	r.enqueue(ev)
	claim := r.mustClaim(r.now)
	require.Equal(t, "ci.runs", claim.EventType, "a claim names the subscription's event name")
	require.Equal(t, "ci.run_requested", claim.Event.Type, "and carries the stored type of the event")
}

func enqueueDeliveriesMovesThePositionOnlyForTheCaller(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 4)
	e := faucet.Enqueue{
		Key:                    r.sub.KeyHash,
		ExpectedScannedThrough: 0,
		NewScannedThrough:      r.events[2].ID,
		Deliveries: []faucet.NewDelivery{
			{EventID: r.events[0].ID, MessageID: "msg_a"},
			{EventID: r.events[2].ID, MessageID: "msg_b"},
		},
	}

	won, err := s.EnqueueDeliveries(r.ctx, r.now, e)
	require.NoError(t, err)
	require.True(t, won)
	targets := r.targets(r.now, 10)
	require.Len(t, targets, 1)
	require.Equal(t, r.events[2].ID, targets[0].ScannedThrough, "the position moved to the last event read, matching or not")
	require.EqualValues(t, 2, targets[0].Pending)

	again := e
	again.Deliveries = []faucet.NewDelivery{{EventID: r.events[1].ID, MessageID: "msg_c"}}
	won, err = s.EnqueueDeliveries(r.ctx, r.now, again)
	require.NoError(t, err)
	require.False(t, won, "a caller that read from a position the subscription has left queues nothing")
	require.EqualValues(t, 2, r.targets(r.now, 10)[0].Pending)

	empty := faucet.Enqueue{Key: r.sub.KeyHash, ExpectedScannedThrough: r.events[2].ID, NewScannedThrough: r.events[3].ID}
	won, err = s.EnqueueDeliveries(r.ctx, r.now, empty)
	require.NoError(t, err)
	require.True(t, won, "a read that found nothing still moves the position")
	require.Empty(t, r.targets(r.now, 10), "the subscription has read to the head")

	r.addEvent()
	lapsed := faucet.Enqueue{Key: r.sub.KeyHash, ExpectedScannedThrough: r.events[3].ID, NewScannedThrough: r.events[4].ID}
	won, err = s.EnqueueDeliveries(r.ctx, r.now.Add(2*time.Hour), lapsed)
	require.NoError(t, err)
	require.False(t, won, "an expired subscription queues nothing")

	unknown := faucet.Enqueue{Key: faucet.SubscriptionKeyHash{1}, ExpectedScannedThrough: 0, NewScannedThrough: 1}
	won, err = s.EnqueueDeliveries(r.ctx, r.now, unknown)
	require.NoError(t, err)
	require.False(t, won, "an unknown subscription queues nothing")
}

func enqueueDeliveriesWinsOnceUnderConcurrency(t *testing.T, s faucet.Store) {
	const callers = 8
	r := newRig(t, s, 3)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)
	start := make(chan struct{})
	for n := range callers {
		wg.Go(func() {
			e := faucet.Enqueue{Key: r.sub.KeyHash, ExpectedScannedThrough: 0, NewScannedThrough: r.events[2].ID}
			for _, ev := range r.events {
				e.Deliveries = append(e.Deliveries, faucet.NewDelivery{EventID: ev.ID, MessageID: fmt.Sprintf("msg_%d_%d", n, ev.ID)})
			}
			<-start
			won, err := s.EnqueueDeliveries(r.ctx, r.now, e)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("caller %d: %v", n, err)
			}
			if won {
				wins++
			}
		})
	}
	close(start)
	wg.Wait()
	require.Equal(t, 1, wins, "one caller moves the position and queues the deliveries")
	require.EqualValues(t, 3, r.pending(), "the deliveries are queued once")
}

func enqueueDeliveriesValidatesInput(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	a, b := r.events[0].ID, r.events[1].ID
	bad := map[string]faucet.Enqueue{
		"position moves back":     {Key: r.sub.KeyHash, ExpectedScannedThrough: b, NewScannedThrough: a},
		"negative position":       {Key: r.sub.KeyHash, ExpectedScannedThrough: -1, NewScannedThrough: a},
		"event below the old":     {Key: r.sub.KeyHash, ExpectedScannedThrough: a, NewScannedThrough: b, Deliveries: []faucet.NewDelivery{{EventID: a, MessageID: "msg_a"}}},
		"event above the new":     {Key: r.sub.KeyHash, ExpectedScannedThrough: 0, NewScannedThrough: a, Deliveries: []faucet.NewDelivery{{EventID: b, MessageID: "msg_a"}}},
		"message ID not a header": {Key: r.sub.KeyHash, ExpectedScannedThrough: 0, NewScannedThrough: a, Deliveries: []faucet.NewDelivery{{EventID: a, MessageID: "msg a"}}},
		"empty message ID":        {Key: r.sub.KeyHash, ExpectedScannedThrough: 0, NewScannedThrough: a, Deliveries: []faucet.NewDelivery{{EventID: a}}},
	}
	for name, e := range bad {
		won, err := s.EnqueueDeliveries(r.ctx, r.now, e)
		require.Error(t, err, name)
		require.False(t, won, name)
	}
	require.Zero(t, r.pending(), "a refused request queues nothing")
}

func claimDeliveryReturnsTheDeliveryWithItsEventSecretAndWatermark(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)

	first := r.mustClaim(r.now)
	require.Equal(t, r.sub.KeyHash, first.Ref.Key)
	require.Equal(t, r.events[0].ID, first.Ref.EventID, "the earliest event is due first")
	require.EqualValues(t, 1, first.Ref.Attempt)
	require.Equal(t, messageIDOf(r.events[0]), first.MessageID)
	require.True(t, r.now.Equal(first.EnqueuedAt))
	require.Equal(t, r.sub.EventType, first.EventType)
	require.Equal(t, r.sub.CallbackURL, first.CallbackURL)
	require.Equal(t, r.sub.SecretEnc, first.SecretEnc)
	require.Equal(t, faucet.RepoTarget(42), first.Target)
	require.Equal(t, r.events[0].RepoPosition-1, first.Watermark)
	require.NotNil(t, first.Event)
	requireSameEvent(t, r.events[0], *first.Event)

	second := r.mustClaim(r.now)
	require.Equal(t, r.events[1].ID, second.Ref.EventID)
	require.Equal(t, r.events[0].RepoPosition-1, second.Watermark, "the first event is unsent, so the watermark stays below it")

	_, ok := r.claim(r.now)
	require.False(t, ok, "both deliveries are held")
}

func claimDeliveryGivesOneAttemptToOneCaller(t *testing.T, s faucet.Store) {
	const callers = 8
	r := newRig(t, s, 1)
	r.enqueue(r.events...)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed []faucet.DeliveryClaim
	)
	start := make(chan struct{})
	for n := range callers {
		wg.Go(func() {
			<-start
			claim, ok, err := s.ClaimDelivery(r.ctx, r.now, testLease, nil)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("caller %d: %v", n, err)
			}
			if ok {
				claimed = append(claimed, claim)
			}
		})
	}
	close(start)
	wg.Wait()
	require.Len(t, claimed, 1, "one caller holds the attempt")
	require.EqualValues(t, 1, claimed[0].Ref.Attempt)
}

func claimDeliveryLeaseRunsOutAndTheNextAttemptCounts(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	first := r.mustClaim(r.now)

	_, ok := r.claim(r.now.Add(testLease - time.Second))
	require.False(t, ok, "the lease still holds")

	retaken := r.mustClaim(r.now.Add(testLease))
	require.EqualValues(t, 2, retaken.Ref.Attempt, "a claim whose run never finished used its attempt")
	require.Equal(t, first.MessageID, retaken.MessageID, "the message ID is the same on every attempt")

	res := r.finish(first.Ref, r.now.Add(testLease), faucet.Finish{Kind: faucet.FinishDelivered})
	require.False(t, res.Accepted, "the first run is late, and the second owns the delivery")
	res = r.finish(retaken.Ref, r.now.Add(testLease), faucet.Finish{Kind: faucet.FinishDelivered})
	require.True(t, res.Accepted)
}

func claimDeliverySkipsExpiredSubscriptions(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)

	_, ok := r.claim(r.sub.ExpiresAt)
	require.False(t, ok, "an expired subscription gets no attempt")
	claim, ok := r.claim(r.sub.ExpiresAt.Add(-time.Second))
	require.True(t, ok, "one second before its expiry it does")
	require.EqualValues(t, 1, claim.Ref.Attempt, "the refused claim took no attempt")
}

func claimDeliveryReturnsNoEventAfterAPurge(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	_, err := s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)

	claim := r.mustClaim(r.now)
	require.Nil(t, claim.Event, "the purge deleted the event, and the claim says so")
	require.Equal(t, r.events[0].ID, claim.Ref.EventID)
}

func finishDeliveryNeedsTheCurrentAttempt(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)

	for _, attempt := range []int32{2, claim.Ref.Attempt + 5} {
		stale := claim.Ref
		stale.Attempt = attempt
		res := r.finish(stale, r.now, faucet.Finish{Kind: faucet.FinishDelivered})
		require.False(t, res.Accepted, "attempt %d is not the current one", attempt)
		require.Zero(t, res.Removed)
		res = r.finish(stale, r.now, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: r.now.Add(time.Hour), Failure: faucet.CallbackTimeout})
		require.False(t, res.Accepted, "a late retry of attempt %d does not move the lease or the next attempt", attempt)
	}
	unclaimed := claim.Ref
	unclaimed.Attempt = 0
	_, err := s.FinishDelivery(r.ctx, unclaimed, r.now, faucet.Finish{Kind: faucet.FinishDelivered})
	require.Error(t, err, "attempt 0 is no attempt, and a delivery that no one has claimed is at 0")
	require.Equal(t, faucet.DeliveryStatus{}, r.status(), "a refused finish writes no status")
	reborn := claim.Ref
	reborn.MessageID = "msg_of_another_delivery"
	require.False(t, r.finish(reborn, r.now, faucet.Finish{Kind: faucet.FinishDelivered}).Accepted,
		"a row with another message ID is not the delivery that the claim saw")
	again := r.mustClaim(r.now.Add(testLease))
	require.EqualValues(t, 2, again.Ref.Attempt, "the delivery is still queued")

	gone := claim.Ref
	gone.EventID = claim.Ref.EventID + 1000
	require.False(t, r.finish(gone, r.now, faucet.Finish{Kind: faucet.FinishDelivered}).Accepted, "an unknown delivery")
}

func finishDeliveryIgnoresAnAttemptOfAnOlderIncarnation(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	older := r.mustClaim(r.now)

	deleted, err := s.DeleteSubscription(r.ctx, r.sub.Principal, r.sub.KeyHash)
	require.NoError(t, err)
	require.True(t, deleted)
	r.now = r.now.Add(time.Second)
	_, err = s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	r.scanned = 0
	r.enqueue(r.events...)
	newer := r.mustClaim(r.now)
	require.Equal(t, older.Ref.MessageID, newer.Ref.MessageID)
	require.Equal(t, older.Ref.Attempt, newer.Ref.Attempt)

	res := r.finish(older.Ref, r.now, faucet.Finish{Kind: faucet.FinishGiveUp})
	require.False(t, res.Accepted, "the result of the older incarnation's attempt ends nothing of the new one")
	require.Zero(t, res.Removed)
	require.True(t, r.finish(newer.Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered}).Accepted,
		"the delivery was still queued for the new incarnation's own attempt")
}

func finishDeliveryRetryReschedulesAndRecordsTheFailure(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	first := r.mustClaim(r.now)

	retryAt := r.now.Add(15 * time.Second)
	res := r.finish(first.Ref, r.now, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: retryAt, Failure: faucet.CallbackHTTP5xx})
	require.True(t, res.Accepted)
	require.Zero(t, res.Removed, "a retry ends nothing")
	status := r.status()
	require.Equal(t, faucet.CallbackHTTP5xx, status.LastError)
	require.True(t, r.now.Equal(status.FailedSince), "failedSince is the first failure, got %s", status.FailedSince)
	require.True(t, status.LastDeliveryAt.IsZero())

	_, ok := r.claim(retryAt.Add(-time.Second))
	require.False(t, ok, "the retry is not due yet, and the lease was released")
	second := r.mustClaim(retryAt)
	require.EqualValues(t, 2, second.Ref.Attempt)

	later := retryAt.Add(time.Minute)
	r.finish(second.Ref, retryAt, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: later, Failure: faucet.CallbackTimeout})
	status = r.status()
	require.Equal(t, faucet.CallbackTimeout, status.LastError, "lastError is the latest failure")
	require.True(t, r.now.Equal(status.FailedSince), "failedSince keeps the first failure")
}

func finishDeliveryDeliveredEndsTheDeliveryAndClearsTheFailure(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	first := r.mustClaim(r.now)
	r.finish(first.Ref, r.now, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: r.now.Add(time.Second), Failure: faucet.CallbackHTTP4xx})
	require.Equal(t, faucet.CallbackHTTP4xx, r.status().LastError)

	deliveredAt := r.now.Add(time.Minute)
	second := r.mustClaim(deliveredAt)
	require.Equal(t, r.events[1].ID, second.Ref.EventID, "the first event waits for its retry")
	res := r.finish(second.Ref, deliveredAt, faucet.Finish{Kind: faucet.FinishDelivered})
	require.True(t, res.Accepted)
	require.EqualValues(t, 1, res.Removed)
	status := r.status()
	require.True(t, deliveredAt.Equal(status.LastDeliveryAt), "lastDeliveryAt is the time of the 2xx, got %s", status.LastDeliveryAt)
	require.Empty(t, status.LastError, "a 2xx clears the failure")
	require.True(t, status.FailedSince.IsZero())

	res = r.finish(second.Ref, deliveredAt, faucet.Finish{Kind: faucet.FinishDelivered})
	require.False(t, res.Accepted, "a delivery ends once")
	next := r.mustClaim(deliveredAt)
	require.Equal(t, r.events[0].ID, next.Ref.EventID, "the delivery that ended is not claimed again")
	require.EqualValues(t, 2, next.Ref.Attempt)
}

func finishDeliveryGiveUpRecordsOnlyWhatTheEndpointSaid(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)

	ours := r.mustClaim(r.now)
	res := r.finish(ours.Ref, r.now, faucet.Finish{Kind: faucet.FinishGiveUp})
	require.True(t, res.Accepted)
	require.EqualValues(t, 1, res.Removed)
	require.False(t, res.GapOwed, "a give-up that asks for no gap records none")
	require.Equal(t, faucet.DeliveryStatus{}, r.status(), "a give-up that Superblink Events chose says nothing about the endpoint")

	theirs := r.mustClaim(r.now)
	require.Equal(t, r.events[1].ID, theirs.Ref.EventID)
	res = r.finish(theirs.Ref, r.now, faucet.Finish{Kind: faucet.FinishGiveUp, Failure: faucet.CallbackHTTP4xx})
	require.True(t, res.Accepted)
	status := r.status()
	require.Equal(t, faucet.CallbackHTTP4xx, status.LastError)
	require.False(t, status.FailedSince.IsZero())
	_, ok := r.claim(r.now.Add(time.Hour))
	require.False(t, ok, "both deliveries ended")
}

func finishDeliveryDeadDeletesTheSubscriptionOnlyForTheSameSealedSecret(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)

	refreshed := r.sub
	refreshed.SecretEnc = []byte("sealed-2")
	_, err := s.UpsertSubscription(r.ctx, refreshed, r.now, 10)
	require.NoError(t, err)

	res := r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishDead, Unreadable: claim.SecretEnc})
	require.True(t, res.Accepted)
	require.EqualValues(t, 1, res.Removed, "a refresh sealed a new secret, so only this delivery ends")
	other := r.mustClaim(r.now)
	require.Equal(t, []byte("sealed-2"), other.SecretEnc, "the subscription is still there with its new secret")

	res = r.finish(other.Ref, r.now, faucet.Finish{Kind: faucet.FinishDead, Unreadable: other.SecretEnc})
	require.True(t, res.Accepted)
	require.EqualValues(t, 2, res.Removed, "the subscription is deleted, and with it the delivery that was still queued")
	deleted, err := s.DeleteSubscription(r.ctx, r.sub.Principal, r.sub.KeyHash)
	require.NoError(t, err)
	require.False(t, deleted, "the subscription was already deleted")
	_, ok := r.claim(r.now.Add(time.Hour))
	require.False(t, ok, "nothing is left to claim")
}

// A dead delivery whose subscription a renewal sealed a new secret for ends
// alone, and the subscription that stays lost its event: it is owed a gap, as
// for a give-up that loses its event, signed with the secret that the renewal
// sealed.
func finishDeliveryDeadOwesAGapWhenARenewalKeptTheSubscription(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)
	require.Equal(t, r.events[0].ID, claim.Ref.EventID)

	renewed := r.sub
	renewed.SecretEnc = []byte("sealed-2")
	_, err := s.UpsertSubscription(r.ctx, renewed, r.now, 10)
	require.NoError(t, err)

	res := r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishDead, Unreadable: claim.SecretEnc, Gap: true})
	require.Equal(t, faucet.FinishResult{Accepted: true, Removed: 1, GapOwed: true}, res, "a renewal sealed a new secret, so only this delivery ends, and the gap is recorded")
	gap := r.mustClaimGap()
	require.Equal(t, r.sub.KeyHash, gap.Ref.Key)
	require.Zero(t, gap.Ref.Through, "no purge gap is owed")
	require.Equal(t, r.events[0].ID, gap.Ref.LostThrough, "the gap is owed through the event of the dead delivery")
	require.Equal(t, r.events[0].RepoPosition-1, gap.Cursor, "the cursor lies below the lost event")
	require.Equal(t, []byte("sealed-2"), gap.SecretEnc, "the gap carries the secret that the renewal sealed")
	require.Equal(t, r.events[1].ID, r.mustClaim(r.now).Ref.EventID, "the subscription keeps its other deliveries")
}

// A dead delivery that deletes its subscription leaves no one to tell: no gap
// is owed, to it or to the subscription that a subscribe makes in its place.
func finishDeliveryDeadThatDeletesTheSubscriptionOwesNoGap(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)

	res := r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishDead, Unreadable: claim.SecretEnc, Gap: true})
	require.Equal(t, faucet.FinishResult{Accepted: true, Removed: 2}, res, "the subscription is deleted with the delivery that was still queued, and no gap is recorded")
	_, ok := r.claimGap()
	require.False(t, ok, "a deleted subscription is owed no gap")

	r.now = r.now.Add(time.Second)
	_, err := s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	_, ok = r.claimGap()
	require.False(t, ok, "the subscription made again lost nothing")
}

func finishDeliveryValidatesInput(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)

	bad := map[string]faucet.Finish{
		"no kind":                        {},
		"unknown kind":                   {Kind: 99},
		"retry without a time":           {Kind: faucet.FinishRetry, Failure: faucet.CallbackTimeout},
		"retry without failure":          {Kind: faucet.FinishRetry, RetryAt: r.now},
		"retry with a made-up failure":   {Kind: faucet.FinishRetry, RetryAt: r.now, Failure: "boom"},
		"delivered with a failure":       {Kind: faucet.FinishDelivered, Failure: faucet.CallbackTimeout},
		"give-up with a made-up failure": {Kind: faucet.FinishGiveUp, Failure: "boom"},
		"dead without the secret":        {Kind: faucet.FinishDead},
		"retry that owes a gap":          {Kind: faucet.FinishRetry, RetryAt: r.now, Failure: faucet.CallbackTimeout, Gap: true},
		"delivery that owes a gap":       {Kind: faucet.FinishDelivered, Gap: true},
	}
	for name, f := range bad {
		res, err := s.FinishDelivery(r.ctx, claim.Ref, r.now, f)
		require.Error(t, err, name)
		require.False(t, res.Accepted, name)
	}
	res := r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered})
	require.True(t, res.Accepted, "the refused calls left the attempt unfinished")
}

func watermarkStaysBelowTheLowestUnsentEvent(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	r.enqueue(r.events...)

	first := r.mustClaim(r.now)
	r.finish(first.Ref, r.now, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: r.now.Add(10 * time.Minute), Failure: faucet.CallbackHTTP5xx})

	second := r.mustClaim(r.now)
	require.Equal(t, r.events[1].ID, second.Ref.EventID)
	require.Equal(t, r.events[0].RepoPosition-1, second.Watermark, "an earlier event is still unsent")
	r.finish(second.Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered})

	third := r.mustClaim(r.now)
	require.Equal(t, r.events[2].ID, third.Ref.EventID)
	require.Equal(t, r.events[0].RepoPosition-1, third.Watermark)
	r.finish(third.Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered})

	again := r.mustClaim(r.now.Add(11 * time.Minute))
	require.Equal(t, r.events[0].RepoPosition-1, again.Watermark, "the lowest unsent event is the one that waits")
	require.EqualValues(t, 2, again.Ref.Attempt)
	r.finish(again.Ref, r.now.Add(11*time.Minute), faucet.Finish{Kind: faucet.FinishDelivered})

	next := r.addEvent()
	r.enqueue(next)
	last := r.mustClaim(r.now.Add(11 * time.Minute))
	require.Equal(t, next.RepoPosition-1, last.Watermark, "with nothing older unsent, the watermark reaches the event before this one")
}

func expireDeliveriesLeavesLiveSubscriptionsAndHeldClaims(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	expiresAt := r.now.Add(20 * time.Second)
	short := subscriptionAt(2, expiresAt)
	short.Cursor = 0
	_, err := s.UpsertSubscription(r.ctx, short, r.now, 10)
	require.NoError(t, err)
	for i, queued := range []struct {
		sub faucet.Subscription
		at  time.Time
	}{{short, r.now}, {r.sub, r.now.Add(time.Second)}} {
		won, err := s.EnqueueDeliveries(r.ctx, queued.at, faucet.Enqueue{
			Key: queued.sub.KeyHash, ExpectedScannedThrough: 0, NewScannedThrough: r.events[1].ID,
			Deliveries: []faucet.NewDelivery{
				{EventID: r.events[0].ID, MessageID: fmt.Sprintf("msg_a%d", i)},
				{EventID: r.events[1].ID, MessageID: fmt.Sprintf("msg_b%d", i)},
			},
		})
		require.NoError(t, err)
		require.True(t, won)
	}
	held := r.mustClaim(r.now)
	require.Equal(t, short.KeyHash, held.Ref.Key)

	deleted, err := s.ExpireDeliveries(r.ctx, expiresAt.Add(-time.Second))
	require.NoError(t, err)
	require.Zero(t, deleted, "nothing has expired yet")
	deleted, err = s.ExpireDeliveries(r.ctx, expiresAt)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted, "the expired subscription's delivery that no claim holds")

	res := r.finish(held.Ref, expiresAt, faucet.Finish{Kind: faucet.FinishDelivered})
	require.True(t, res.Accepted, "the held claim finishes as usual")
	deleted, err = s.ExpireDeliveries(r.ctx, expiresAt)
	require.NoError(t, err)
	require.Zero(t, deleted)
	claim := r.mustClaim(expiresAt.Add(testLease))
	require.Equal(t, r.sub.KeyHash, claim.Ref.Key, "the live subscription's deliveries are still queued")
}

func deletingASubscriptionEndsItsDeliveries(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)

	deleted, err := s.DeleteSubscription(r.ctx, r.sub.Principal, r.sub.KeyHash)
	require.NoError(t, err)
	require.True(t, deleted)
	_, ok := r.claim(r.now)
	require.False(t, ok, "an unsubscribed subscription's deliveries are gone")

	_, err = s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	_, ok = r.claim(r.now)
	require.False(t, ok, "a new subscription with the same key does not inherit them")

	r.scanned = 0
	r.enqueue(r.events...)
	expired, err := s.DeleteExpiredSubscriptions(r.ctx, r.sub.ExpiresAt)
	require.NoError(t, err)
	require.EqualValues(t, 1, expired)
	_, ok = r.claim(r.now)
	require.False(t, ok, "an expired subscription's deliveries go with it")
}

func deleteSubscriptionsOfEndsEveryRowOfThePrincipal(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	lapsed := subscriptionAt(2, r.now.Add(time.Minute))
	other := newSubscription("svc:triage", "https://hooks.example.test/other", r.now.Add(time.Hour))
	for _, sub := range []faucet.Subscription{lapsed, other} {
		_, err := s.UpsertSubscription(r.ctx, sub, r.now, 10)
		require.NoError(t, err)
	}

	n, err := s.DeleteSubscriptionsOf(r.ctx, r.sub.Principal)
	require.NoError(t, err)
	require.EqualValues(t, 2, n, "the live row and the one that lapses")
	_, ok := r.claim(r.now)
	require.False(t, ok, "their deliveries go with them")
	deleted, err := s.DeleteSubscription(r.ctx, other.Principal, other.KeyHash)
	require.NoError(t, err)
	require.True(t, deleted, "another principal's subscription stays")

	n, err = s.DeleteSubscriptionsOf(r.ctx, r.sub.Principal)
	require.NoError(t, err)
	require.Zero(t, n)
}

func scanPositionStartsAtTheCursorAndSurvivesARefresh(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	started := subscriptionAt(2, r.now.Add(time.Hour))
	started.Cursor = r.events[0].ID
	_, err := s.UpsertSubscription(r.ctx, started, r.now, 10)
	require.NoError(t, err)

	positions := func() map[faucet.SubscriptionKeyHash]int64 {
		got := map[faucet.SubscriptionKeyHash]int64{}
		for _, target := range r.targets(r.now, 10) {
			got[target.KeyHash] = target.ScannedThrough
		}
		return got
	}
	require.Equal(t, map[faucet.SubscriptionKeyHash]int64{r.sub.KeyHash: 0, started.KeyHash: r.events[0].ID}, positions(),
		"a new subscription reads the log after its cursor")

	won, err := s.EnqueueDeliveries(r.ctx, r.now, faucet.Enqueue{Key: started.KeyHash, ExpectedScannedThrough: r.events[0].ID, NewScannedThrough: r.events[1].ID})
	require.NoError(t, err)
	require.True(t, won)
	refresh := started
	refresh.Cursor = 0
	_, err = s.UpsertSubscription(r.ctx, refresh, r.now, 10)
	require.NoError(t, err)
	require.Equal(t, r.events[1].ID, positions()[started.KeyHash], "a refresh of a live subscription keeps its read position")

	lapsedAt := r.now.Add(2 * time.Hour)
	replaced := started
	replaced.Cursor = r.events[2].ID
	replaced.ExpiresAt = lapsedAt.Add(time.Hour)
	_, err = s.UpsertSubscription(r.ctx, replaced, lapsedAt, 10)
	require.NoError(t, err)
	for _, target := range r.targets(lapsedAt, 10) {
		require.NotEqual(t, started.KeyHash, target.KeyHash, "a replaced row starts at its new cursor, which is the head")
	}
}

func claimsCarryThePreviousSecret(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	rotated := r.sub
	rotated.SecretEnc = []byte("sealed-2")
	rotated.RotationGrace = 5 * time.Minute
	_, err := s.UpsertSubscription(r.ctx, rotated, r.now, 10)
	require.NoError(t, err)
	until := r.now.Add(5 * time.Minute)

	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)
	require.Equal(t, []byte("sealed-2"), claim.SecretEnc)
	require.Equal(t, []byte("sealed-1"), claim.PreviousSecretEnc, "the claim carries the secret that the delivery is also signed with")
	require.True(t, until.Equal(claim.PreviousSecretUntil), "got %s", claim.PreviousSecretUntil)

	r.recordGap(r.scanned)
	gap, ok, err := s.ClaimGap(r.ctx, r.now, testLease, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("sealed-2"), gap.SecretEnc)
	require.Equal(t, []byte("sealed-1"), gap.PreviousSecretEnc, "the gap claim carries the secret that the envelope is also signed with")
	require.True(t, until.Equal(gap.PreviousSecretUntil), "got %s", gap.PreviousSecretUntil)
}

// purgeLeavesBelowTheMarkOnlyTheSubscriptionsThatLostEvents pins what a gap
// means: a subscription is left below the purge mark only if the purge deleted
// an event of its repository and event type that it had not read. A
// subscription that lost none is moved to the mark, and one that was already
// below the mark stays there however many later purges pass it.
func purgeLeavesBelowTheMarkOnlyTheSubscriptionsThatLostEvents(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	quiet := r.sub
	lossy := subscriptionAt(2, r.now.Add(time.Hour))
	lossy.Target = faucet.RepoTarget(77)
	lossy.Cursor = 0
	_, err := s.UpsertSubscription(r.ctx, lossy, r.now, 10)
	require.NoError(t, err)

	insert := func(deliveryID string, repoID int64) faucet.Event {
		t.Helper()
		ev := newEvent(deliveryID)
		ev.RepoID = repoID
		stored, inserted, err := s.InsertEvent(r.ctx, ev)
		require.NoError(t, err)
		require.True(t, inserted)
		time.Sleep(2 * time.Millisecond)
		return stored
	}
	positions := func() map[faucet.SubscriptionKeyHash]int64 {
		t.Helper()
		got := map[faucet.SubscriptionKeyHash]int64{}
		for _, target := range r.targets(r.now, 10) {
			got[target.KeyHash] = target.ScannedThrough
		}
		return got
	}
	other1, other2 := insert("other-1", 77), insert("other-2", 77)
	survivor := insert("survivor", 42)
	later := insert("later", 99)

	res, err := s.Purge(r.ctx, survivor.ReceivedAt)
	require.NoError(t, err)
	require.Equal(t, faucet.PurgeResult{Deleted: 2, PurgedThrough: other2.ID}, res)
	require.Equal(t, map[faucet.SubscriptionKeyHash]int64{quiet.KeyHash: other2.ID, lossy.KeyHash: 0}, positions(),
		"the subscription of repository 42 lost nothing and moves to the mark, the one of repository 77 lost events and stays below it")
	require.Less(t, other1.ID, other2.ID)

	res, err = s.Purge(r.ctx, later.ReceivedAt.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, faucet.PurgeResult{Deleted: 2, PurgedThrough: later.ID}, res)
	require.Equal(t, map[faucet.SubscriptionKeyHash]int64{quiet.KeyHash: other2.ID, lossy.KeyHash: 0}, positions(),
		"the second purge deleted the survivor of repository 42, so that subscription now lost an event, and the first loss of the other is not forgotten")
}

func claimDeliveryPassesOverTheOriginsItIsToldTo(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	other := newSubscription("octocat", "https://other.example.test/hook", r.now.Add(time.Hour))
	other.Cursor = 0
	_, err := s.UpsertSubscription(r.ctx, other, r.now, 10)
	require.NoError(t, err)
	won, err := s.EnqueueDeliveries(r.ctx, r.now, faucet.Enqueue{
		Key: other.KeyHash, NewScannedThrough: r.events[0].ID,
		Deliveries: []faucet.NewDelivery{{EventID: r.events[0].ID, MessageID: "msg_other"}},
	})
	require.NoError(t, err)
	require.True(t, won)

	skip := []string{faucet.CallbackOrigin(r.sub.CallbackURL)}
	claim, ok, err := s.ClaimDelivery(r.ctx, r.now, testLease, skip)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, other.KeyHash, claim.Ref.Key, "the delivery of the skipped origin is passed over, although it is due first")
	_, ok, err = s.ClaimDelivery(r.ctx, r.now, testLease, skip)
	require.NoError(t, err)
	require.False(t, ok, "only a delivery of the skipped origin is left")
	claim, ok, err = s.ClaimDelivery(r.ctx, r.now, testLease, []string{})
	require.NoError(t, err)
	require.True(t, ok, "with nothing to skip it is claimed")
	require.Equal(t, r.sub.KeyHash, claim.Ref.Key)
}

// The workers' cap counts a callback by faucet.CallbackOrigin, so a store must
// match the skip list by the same rule. A stored URL that is not in canonical
// form (an older row, or a Store of the host's) must still be held to the cap.
func claimsSkipTheOriginThatCallbackOriginNamesForAnyWayOfWritingTheURL(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	now := subscriptionBase
	for _, c := range []struct{ name, authority, origin string }{
		{"Canonical", "https://example.com", "https://example.com"},
		{"MixedCaseHost", "https://Example.COM", "https://example.com"},
		{"UpperCaseScheme", "HTTPS://example.com", "https://example.com"},
		{"UserInfo", "https://user:pass@example.com:8443", "https://example.com:8443"},
		{"EscapedAtInUserInfo", "https://Us%40er@EXAMPLE.com", "https://example.com"},
		{"AtInUserInfo", "https://a@b@example.com", "https://example.com"},
		{"IPv6", "https://[2001:DB8::1]:8443", "https://[2001:db8::1]:8443"},
	} {
		require.Equal(t, c.origin, faucet.CallbackOrigin(c.authority+"/hook"), c.name)
		skip := []string{c.origin}

		deliverySub := newSubscription(c.name+"-delivery", c.authority+"/delivery", now.Add(time.Hour))
		deliverySub.Cursor = 0
		_, err := s.UpsertSubscription(ctx, deliverySub, now, 10)
		require.NoError(t, err, c.name)
		ev, _, err := s.InsertEvent(ctx, newEvent("origin-"+c.name))
		require.NoError(t, err, c.name)
		won, err := s.EnqueueDeliveries(ctx, now, faucet.Enqueue{
			Key: deliverySub.KeyHash, NewScannedThrough: ev.ID,
			Deliveries: []faucet.NewDelivery{{EventID: ev.ID, MessageID: "msg_" + c.name}},
		})
		require.NoError(t, err, c.name)
		require.True(t, won, c.name)
		_, ok, err := s.ClaimDelivery(ctx, now, testLease, skip)
		require.NoError(t, err, c.name)
		require.False(t, ok, "%s: a delivery whose callback has the skipped origin is passed over", c.name)
		claim, ok, err := s.ClaimDelivery(ctx, now, testLease, []string{})
		require.NoError(t, err, c.name)
		require.True(t, ok, "%s: the delivery is due, so the skip list was the only thing that held it back", c.name)
		require.Equal(t, deliverySub.KeyHash, claim.Ref.Key, c.name)

		gapSub := newSubscription(c.name+"-gap", c.authority+"/gap", now.Add(time.Hour))
		gapSub.Cursor = 0
		_, err = s.UpsertSubscription(ctx, gapSub, now, 10)
		require.NoError(t, err, c.name)
		won, err = s.EnqueueDeliveries(ctx, now, faucet.Enqueue{Key: gapSub.KeyHash, NewScannedThrough: 5, GapThrough: 5})
		require.NoError(t, err, c.name)
		require.True(t, won, c.name)
		_, ok, err = s.ClaimGap(ctx, now, testLease, skip)
		require.NoError(t, err, c.name)
		require.False(t, ok, "%s: a gap whose callback has the skipped origin is passed over", c.name)
		gap, ok, err := s.ClaimGap(ctx, now, testLease, []string{})
		require.NoError(t, err, c.name)
		require.True(t, ok, "%s: the gap is owed, so the skip list was the only thing that held it back", c.name)
		require.Equal(t, gapSub.KeyHash, gap.Ref.Key, c.name)
	}
}

func claimGapHandsOutARecordedGapToOneCallerUntilItIsFinished(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	claimAt := func(now time.Time, skip []string) (faucet.GapClaim, bool) {
		t.Helper()
		claim, ok, err := s.ClaimGap(r.ctx, now, testLease, skip)
		require.NoError(t, err)
		return claim, ok
	}
	_, ok := claimAt(r.now, nil)
	require.False(t, ok, "no gap is owed")

	r.recordGap(5)
	claim, ok := claimAt(r.now, nil)
	require.True(t, ok)
	require.Equal(t, r.sub.KeyHash, claim.Ref.Key)
	require.EqualValues(t, 5, claim.Ref.Through)
	require.True(t, r.now.Equal(claim.Ref.Incarnation), "got %s", claim.Ref.Incarnation)
	require.Equal(t, r.sub.CallbackURL, claim.CallbackURL, "the claim carries where the envelope goes")
	require.Equal(t, r.sub.SecretEnc, claim.SecretEnc, "and the sealed secret that signs it, as of the claim")

	_, ok = claimAt(r.now, nil)
	require.False(t, ok, "a claimed gap is held for its lease")
	later := r.now.Add(testLease)
	_, ok = claimAt(later, []string{faucet.CallbackOrigin(r.sub.CallbackURL)})
	require.False(t, ok, "a skipped origin gets no gap")
	_, ok = claimAt(later, nil)
	require.True(t, ok, "a run that died leaves the gap to the next run after the lease")

	require.NoError(t, s.FinishGap(r.ctx, claim.Ref))
	_, ok = claimAt(later.Add(10*testLease), nil)
	require.False(t, ok, "a finished gap is not owed any more")
}

func finishGapIgnoresAnOlderIncarnationAndKeepsANewerGap(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	claim := func() faucet.GapClaim {
		t.Helper()
		claim, ok, err := s.ClaimGap(r.ctx, r.now, testLease, nil)
		require.NoError(t, err)
		require.True(t, ok, "a gap is owed")
		return claim
	}
	r.recordGap(5)
	first := claim()
	r.recordGap(9)
	require.NoError(t, s.FinishGap(r.ctx, first.Ref))
	second := claim()
	require.EqualValues(t, 9, second.Ref.Through, "a gap that grew while it was in flight stays owed, at its new mark, with no lease")

	deleted, err := s.DeleteSubscription(r.ctx, r.sub.Principal, r.sub.KeyHash)
	require.NoError(t, err)
	require.True(t, deleted)
	r.now = r.now.Add(time.Second)
	_, err = s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	r.scanned = 0
	r.recordGap(second.Ref.Through)
	require.NoError(t, s.FinishGap(r.ctx, second.Ref))
	third := claim()
	require.EqualValues(t, second.Ref.Through, third.Ref.Through, "the end of an older incarnation's gap leaves the new subscription's gap owed, also at the same mark")
}

func enqueueDeliveriesKeepsAnOwedGapAndItsHigherMark(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events[0])
	r.recordGap(r.scanned)
	r.enqueue(r.events[1])
	first, ok, err := s.ClaimGap(r.ctx, r.now, testLease, nil)
	require.NoError(t, err)
	require.True(t, ok, "a later enqueue with no gap does not clear the gap that is owed")
	require.EqualValues(t, r.events[0].ID, first.Ref.Through)
	require.NoError(t, s.FinishGap(r.ctx, first.Ref))

	r.recordGap(r.scanned)
	lower := faucet.Enqueue{Key: r.sub.KeyHash, ExpectedScannedThrough: r.scanned, NewScannedThrough: r.scanned, GapThrough: r.events[0].ID}
	won, err := s.EnqueueDeliveries(r.ctx, r.now, lower)
	require.NoError(t, err)
	require.True(t, won)
	second, ok, err := s.ClaimGap(r.ctx, r.now, testLease, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, r.events[1].ID, second.Ref.Through, "a lower mark does not lower the one that is owed")
}

func claimGapSkipsExpiredSubscriptions(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	r.recordGap(5)

	_, ok, err := s.ClaimGap(r.ctx, r.sub.ExpiresAt, testLease, nil)
	require.NoError(t, err)
	require.False(t, ok, "an expired subscription is owed no gap: it is gone, and a purge deletes it")
	claim, ok, err := s.ClaimGap(r.ctx, r.sub.ExpiresAt.Add(-time.Second), testLease, nil)
	require.NoError(t, err)
	require.True(t, ok, "one second before its expiry it is")
	require.EqualValues(t, 5, claim.Ref.Through, "the refused claim took no lease")
}

func purgeMovesASubscriptionPastEventsOfAnotherTypeOfItsRepository(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	insert := func(deliveryID, eventType string) faucet.Event {
		t.Helper()
		ev := newEvent(deliveryID)
		ev.Type = eventType
		stored, inserted, err := s.InsertEvent(r.ctx, ev)
		require.NoError(t, err)
		require.True(t, inserted)
		time.Sleep(2 * time.Millisecond)
		return stored
	}
	otherType := insert("other-type", "pr.closed")
	survivor := insert("survivor", "ci.run_completed")

	_, err := s.Purge(r.ctx, survivor.ReceivedAt)
	require.NoError(t, err)
	targets := r.targets(r.now, 10)
	require.Len(t, targets, 1)
	require.Equal(t, otherType.ID, targets[0].ScannedThrough,
		"the purge deleted no event of the subscription's type, so it moves to the mark and no gap is owed")

	lost := insert("lost", "ci.run_completed")
	_, err = s.Purge(r.ctx, lost.ReceivedAt.Add(time.Hour))
	require.NoError(t, err)
	for _, target := range r.targets(r.now, 10) {
		require.Equal(t, otherType.ID, target.ScannedThrough, "a purge of an event of its own type leaves it below the mark: that is a gap")
	}
}

func purgeReadsTheStoredTypesAndNotTheEventName(t *testing.T, s faucet.Store) {
	r := newFamilyRig(t, s)
	otherType := r.addEventOf("pr.closed")
	survivor := r.addEventOf("ci.run_completed")

	_, err := s.Purge(r.ctx, survivor.ReceivedAt)
	require.NoError(t, err)
	targets := r.targets(r.now, 10)
	require.Len(t, targets, 1)
	require.Equal(t, otherType.ID, targets[0].ScannedThrough, "the purge deleted no event of a stored type, so no gap is owed")

	r.scanned = otherType.ID
	r.enqueue(survivor)
	lost := r.addEventOf("ci.run_requested")
	_, err = s.Purge(r.ctx, lost.ReceivedAt.Add(time.Hour))
	require.NoError(t, err)
	targets = r.targets(r.now, 10)
	require.Len(t, targets, 1)
	require.Equal(t, survivor.ID, targets[0].ScannedThrough, "an event of the second stored type was purged unread: that is a gap")
}

func claimDeliveryCarriesTheRepositoryTheSubscriptionIsGrantedNow(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	moved := r.sub
	moved.Target = faucet.RepoTarget(77)
	_, err := s.UpsertSubscription(r.ctx, moved, r.now, 10)
	require.NoError(t, err)

	claim := r.mustClaim(r.now)
	require.Equal(t, faucet.RepoTarget(77), claim.Target, "the claim carries the repository that the subscription is granted now")
	require.NotNil(t, claim.Event)
	require.EqualValues(t, 42, claim.Event.RepoID, "and the event keeps its own, so that the run can tell they differ")
}

// giveUpLosing ends the attempt as a give-up whose event the subscriber lost,
// which owes it a gap.
func (r *rig) giveUpLosing(claim faucet.DeliveryClaim) {
	r.t.Helper()
	res := r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishGiveUp, Gap: true})
	require.Equal(r.t, faucet.FinishResult{Accepted: true, Removed: 1, GapOwed: true}, res, "the give-up ends the delivery and records the gap")
}

func (r *rig) claimGap() (faucet.GapClaim, bool) {
	r.t.Helper()
	claim, ok, err := r.s.ClaimGap(r.ctx, r.now, testLease, nil)
	require.NoError(r.t, err)
	return claim, ok
}

func (r *rig) mustClaimGap() faucet.GapClaim {
	r.t.Helper()
	return r.mustClaimGapAt(r.now)
}

func (r *rig) claimGapAt(now time.Time) (faucet.GapClaim, bool) {
	r.t.Helper()
	claim, ok, err := r.s.ClaimGap(r.ctx, now, testLease, nil)
	require.NoError(r.t, err)
	return claim, ok
}

func (r *rig) mustClaimGapAt(now time.Time) faucet.GapClaim {
	r.t.Helper()
	claim, ok := r.claimGapAt(now)
	require.True(r.t, ok, "a gap is due at %s", now)
	return claim
}

func (r *rig) failGap(ref faucet.GapRef, f faucet.GapFailure) bool {
	r.t.Helper()
	recorded, err := r.s.FailGap(r.ctx, ref, f)
	require.NoError(r.t, err)
	return recorded
}

// A claim counts the send of a gap, and a send that failed waits until the
// time that FailGap recorded, past the lease of its claim. The result of a
// send that is no longer the gap's current one changes nothing, and a gap that
// grows while it is owed keeps its count.
func failGapSetsWhenTheNextSendIsDueOnlyForTheCurrentSend(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	r.recordGap(5)
	first := r.mustClaimGap()
	require.EqualValues(t, 1, first.Ref.Attempt, "the claim counts the first send")
	retryAt := r.now.Add(time.Minute)
	require.True(t, r.failGap(first.Ref, faucet.GapFailure{At: retryAt}))
	_, ok := r.claimGapAt(retryAt.Add(-time.Second))
	require.False(t, ok, "the gap waits until the time that FailGap recorded, past the lease of its claim")
	second := r.mustClaimGapAt(retryAt)
	require.EqualValues(t, 2, second.Ref.Attempt)
	require.EqualValues(t, 5, second.Ref.Through)

	require.False(t, r.failGap(first.Ref, faucet.GapFailure{At: retryAt.Add(time.Hour)}), "the first send is not the gap's current one any more")
	require.False(t, r.failGap(first.Ref, faucet.GapFailure{At: retryAt, Lapse: true}))
	older := second.Ref
	older.Incarnation = older.Incarnation.Add(-time.Second)
	require.False(t, r.failGap(older, faucet.GapFailure{At: retryAt, Lapse: true}), "nor is a send to another incarnation")
	third := r.mustClaimGapAt(retryAt.Add(testLease))
	require.EqualValues(t, 3, third.Ref.Attempt, "the stale results changed nothing, and a run that died after its claim leaves the gap to a run after the lease, with the send counted")

	r.recordGap(9)
	fourthAt := retryAt.Add(2 * testLease)
	require.True(t, r.failGap(third.Ref, faucet.GapFailure{At: fourthAt}))
	fourth := r.mustClaimGapAt(fourthAt)
	require.EqualValues(t, 9, fourth.Ref.Through)
	require.EqualValues(t, 4, fourth.Ref.Attempt, "a gap that grew while it was owed keeps its count")
}

// The failure of a gap's last send ends the subscription at the time that the
// run gave, and never later than it would have ended. A subscribe after that
// makes the subscription again, and the new one owes no gap.
func failGapLapsesTheSubscriptionAfterTheLastSend(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	r.recordGap(r.scanned)
	gap := r.mustClaimGap()
	lapseAt := r.now.Add(time.Minute)
	require.True(t, r.failGap(gap.Ref, faucet.GapFailure{At: lapseAt, Lapse: true}))
	_, ok := r.claim(lapseAt)
	require.False(t, ok, "the subscription expired at the time of the last send")
	_, ok = r.claimGapAt(lapseAt.Add(time.Hour))
	require.False(t, ok, "and its gap goes no more")
	r.mustClaim(lapseAt.Add(-time.Second))

	r.now = lapseAt
	r.sub.ExpiresAt = r.now.Add(time.Hour)
	row, err := s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	require.True(t, r.now.Equal(row.CreatedAt), "a subscribe after the lapse makes the subscription again, got %s", row.CreatedAt)
	_, ok = r.claimGap()
	require.False(t, ok, "the new subscription owes no gap")

	r.scanned = 0
	r.recordGap(r.events[0].ID)
	last := r.mustClaimGap()
	require.True(t, r.failGap(last.Ref, faucet.GapFailure{At: r.sub.ExpiresAt.Add(time.Hour), Lapse: true}))
	_, ok = r.claimGapAt(r.sub.ExpiresAt)
	require.False(t, ok, "a lapse after the subscription's own end leaves that end")
	_, ok = r.claimGapAt(r.sub.ExpiresAt.Add(-time.Second))
	require.True(t, ok, "and the subscription lives until then")
}

// The endpoint took the gap, so the count of its sends starts anew, also for
// what stays owed of a gap that grew during the send, and for the next gap.
func finishGapStartsTheCountOfSendsAnew(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 0)
	r.recordGap(5)
	first := r.mustClaimGap()
	require.True(t, r.failGap(first.Ref, faucet.GapFailure{At: r.now}))
	second := r.mustClaimGap()
	require.EqualValues(t, 2, second.Ref.Attempt)

	r.recordGap(9)
	require.NoError(t, r.s.FinishGap(r.ctx, second.Ref))
	grown := r.mustClaimGap()
	require.EqualValues(t, 9, grown.Ref.Through)
	require.EqualValues(t, 1, grown.Ref.Attempt, "the endpoint took the gap, so what stays owed of it starts its count anew")

	require.True(t, r.failGap(grown.Ref, faucet.GapFailure{At: r.now}))
	require.NoError(t, r.s.FinishGap(r.ctx, r.mustClaimGap().Ref))
	r.recordGap(12)
	require.EqualValues(t, 1, r.mustClaimGap().Ref.Attempt, "and so does the next gap")
}

// A give-up that owes a gap leaves one whose cursor lies below the lost event
// and below every event of the subscription that is still unsent, so a resume
// from it gets them all. The lowest place that a give-up named stays until the
// gap goes out, and the first give-up after it starts anew.
func finishDeliveryGiveUpOwesAGapBelowWhatTheSubscriberStillLacks(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 3)
	r.enqueue(r.events...)
	first := r.mustClaim(r.now)
	r.finish(first.Ref, r.now, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: r.now.Add(10 * time.Minute), Failure: faucet.CallbackHTTP5xx})
	_, ok := r.claimGap()
	require.False(t, ok, "a retry owes no gap")

	r.giveUpLosing(r.mustClaim(r.now))
	gap := r.mustClaimGap()
	require.Equal(t, r.sub.KeyHash, gap.Ref.Key)
	require.True(t, r.now.Equal(gap.Ref.Incarnation), "got %s", gap.Ref.Incarnation)
	require.Zero(t, gap.Ref.Through, "no purge gap is owed")
	require.Equal(t, r.events[1].ID, gap.Ref.LostThrough, "the gap is owed through the event that was given up")
	require.Equal(t, r.events[0].RepoPosition-1, gap.Cursor, "the first event is still unsent, so the cursor stays below it")
	require.Equal(t, r.sub.CallbackURL, gap.CallbackURL)
	require.Equal(t, r.sub.SecretEnc, gap.SecretEnc)

	// When the first is due again, the third was due before it. The first is
	// delivered before the third gives up.
	r.now = r.now.Add(10 * time.Minute)
	third := r.mustClaim(r.now)
	require.Equal(t, r.events[2].ID, third.Ref.EventID)
	r.finish(r.mustClaim(r.now).Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered})
	r.giveUpLosing(third)
	gap = r.mustClaimGap()
	require.Equal(t, r.events[2].ID, gap.Ref.LostThrough, "a later give-up raises the gap to its event")
	require.Equal(t, r.events[0].RepoPosition-1, gap.Cursor, "and keeps the lowest place that a give-up named")
	require.NoError(t, s.FinishGap(r.ctx, gap.Ref))
	_, ok = r.claimGap()
	require.False(t, ok, "a gap that went out is not owed any more")

	next := r.addEvent()
	r.enqueue(next)
	r.giveUpLosing(r.mustClaim(r.now))
	gap = r.mustClaimGap()
	require.Equal(t, next.ID, gap.Ref.LostThrough)
	require.Equal(t, next.RepoPosition-1, gap.Cursor, "the first give-up after a gap went out names its own place")
}

// A purge after a give-up deletes events below the gap's place. The cursor then
// rises to the purge mark of the line: nothing of the line is left below it.
func claimGapRaisesTheCursorOfALostGapToThePurgeMark(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	r.giveUpLosing(r.mustClaim(r.now))
	_, err := s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)

	gap := r.mustClaimGap()
	require.Equal(t, r.events[0].ID, gap.Ref.LostThrough)
	require.Equal(t, r.events[1].RepoPosition, gap.Cursor, "the purge deleted every event of the line")
}

// A subscription owed a purge gap and a lost gap gets one envelope for both,
// with the cursor of the purge gap: the purge mark of the line.
func claimGapMergesAPurgeGapAndALostGapAtThePurgeMark(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	_, err := s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	purged := r.events[0]
	r.recordGap(purged.ID)
	delivered, lost := r.addEvent(), r.addEvent()
	r.enqueue(delivered, lost)
	r.finish(r.mustClaim(r.now).Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered})
	r.giveUpLosing(r.mustClaim(r.now))

	gap := r.mustClaimGap()
	require.Equal(t, purged.ID, gap.Ref.Through)
	require.Equal(t, lost.ID, gap.Ref.LostThrough, "one claim carries both")
	require.Equal(t, purged.RepoPosition, gap.Cursor, "the cursor is the purge mark of the line, below the place of the lost event")
	require.Less(t, gap.Cursor, lost.RepoPosition-1)
	require.NoError(t, s.FinishGap(r.ctx, gap.Ref))
	_, ok := r.claimGap()
	require.False(t, ok, "the envelope ended both gaps")
}

// A give-up while its gap is out raises the gap again, and the end of the
// envelope that went out leaves the new raise owed, with no lease.
func finishGapKeepsALostGapThatAGiveUpRaisedWhileTheEnvelopeWasOut(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	r.giveUpLosing(r.mustClaim(r.now))
	inFlight := r.mustClaimGap()
	require.Equal(t, r.events[0].ID, inFlight.Ref.LostThrough)

	r.giveUpLosing(r.mustClaim(r.now))
	require.NoError(t, s.FinishGap(r.ctx, inFlight.Ref))
	again := r.mustClaimGap()
	require.Equal(t, r.events[1].ID, again.Ref.LostThrough, "the later give-up is still owed")
	require.Equal(t, r.events[0].RepoPosition-1, again.Cursor)
	require.NoError(t, s.FinishGap(r.ctx, again.Ref))
	_, ok := r.claimGap()
	require.False(t, ok)
}

// A give-up that the store refuses changes nothing, and owes no gap either.
func finishDeliveryRaisesNoGapForAnAttemptItRefuses(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	claim := r.mustClaim(r.now)

	stale := claim.Ref
	stale.Attempt++
	require.False(t, r.finish(stale, r.now, faucet.Finish{Kind: faucet.FinishGiveUp, Gap: true}).Accepted)
	older := claim.Ref
	older.Incarnation = older.Incarnation.Add(-time.Second)
	require.False(t, r.finish(older, r.now, faucet.Finish{Kind: faucet.FinishGiveUp, Gap: true}).Accepted)
	_, ok := r.claimGap()
	require.False(t, ok, "a refused give-up owes no gap")
	require.True(t, r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishDelivered}).Accepted)
}

// A lost gap belongs to the subscription that the give-up ended a delivery of.
// It is not handed out once that subscription expired, nor to the one that a
// subscribe makes in its place.
func claimGapPassesOverALostGapOfAnExpiredOrRecreatedSubscription(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	r.enqueue(r.events...)
	r.giveUpLosing(r.mustClaim(r.now))
	_, ok, err := s.ClaimGap(r.ctx, r.sub.ExpiresAt, testLease, nil)
	require.NoError(t, err)
	require.False(t, ok, "an expired subscription is owed no gap")

	r.now = r.sub.ExpiresAt
	r.sub.ExpiresAt = r.now.Add(time.Hour)
	_, err = s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	_, ok = r.claimGap()
	require.False(t, ok, "the subscription made in place of the expired one lost nothing")

	r.scanned = 0
	r.enqueue(r.events...)
	r.giveUpLosing(r.mustClaim(r.now))
	deleted, err := s.DeleteSubscription(r.ctx, r.sub.Principal, r.sub.KeyHash)
	require.NoError(t, err)
	require.True(t, deleted)
	r.now = r.now.Add(time.Second)
	_, err = s.UpsertSubscription(r.ctx, r.sub, r.now, 10)
	require.NoError(t, err)
	_, ok = r.claimGap()
	require.False(t, ok, "the subscription made again after a delete lost nothing")
}

// retryNow ends the attempt as a failure that is due again at once.
func (r *rig) retryNow(claim faucet.DeliveryClaim) {
	r.t.Helper()
	require.True(r.t, r.finish(claim.Ref, r.now, faucet.Finish{Kind: faucet.FinishRetry, RetryAt: r.now, Failure: faucet.CallbackHTTP5xx}).Accepted)
}

// While a lost gap is owed, every claim's watermark stays at the gap's cursor,
// also while a claim of the gap is out, so no body moves the subscriber past an
// event that it lost and was not told of. Once the gap ends, it moves on.
func claimDeliveryHoldsTheWatermarkAtAnOwedLostGap(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 2)
	r.enqueue(r.events...)
	r.giveUpLosing(r.mustClaim(r.now))

	held := r.mustClaim(r.now)
	require.Equal(t, r.events[1].ID, held.Ref.EventID)
	require.Equal(t, r.events[0].RepoPosition-1, held.Watermark, "a lost gap is owed, so the watermark stays below the lost event")
	r.retryNow(held)

	gap := r.mustClaimGap()
	require.Equal(t, r.events[0].RepoPosition-1, gap.Cursor)
	again := r.mustClaim(r.now)
	require.Equal(t, gap.Cursor, again.Watermark, "a gap that is out and not yet taken still holds the watermark at its cursor")
	r.retryNow(again)

	require.NoError(t, s.FinishGap(r.ctx, gap.Ref))
	after := r.mustClaim(r.now)
	require.Equal(t, r.events[1].RepoPosition-1, after.Watermark, "once the gap ended, the watermark moves past the lost event")
}

// While a purge gap is owed, every claim's watermark stays below the line's
// purge mark, so a resume from a body's cursor reports the purge. Once the gap
// ends, it moves on.
func claimDeliveryHoldsTheWatermarkBelowThePurgeMarkWhileAPurgeGapIsOwed(t *testing.T, s faucet.Store) {
	r := newRig(t, s, 1)
	_, err := s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	purged := r.events[0]
	r.recordGap(purged.ID)
	survivor := r.addEvent()
	r.enqueue(survivor)

	held := r.mustClaim(r.now)
	require.Equal(t, purged.RepoPosition-1, held.Watermark, "a purge gap is owed, so the watermark stays below the purge mark")
	r.retryNow(held)

	gap := r.mustClaimGap()
	require.Equal(t, purged.RepoPosition, gap.Cursor, "the gap itself carries the purge mark")
	require.NoError(t, s.FinishGap(r.ctx, gap.Ref))
	after := r.mustClaim(r.now)
	require.Equal(t, survivor.RepoPosition-1, after.Watermark, "once the gap ended, the watermark reaches the purge mark")
}
