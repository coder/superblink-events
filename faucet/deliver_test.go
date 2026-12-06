package faucet_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
)

var messageIDShape = regexp.MustCompile(`^msg_[A-Za-z0-9_-]{22}$`)

func TestDeliverDueSendsSignedMatchingEventsOnly(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	all, onlyPR7 := d.endpoint("/all"), d.endpoint("/pr7", "pr", 7)
	allSub, pr7Sub := d.subscribeEndpoint(all), d.subscribeEndpoint(onlyPR7)
	d.advance(time.Second)

	first := d.newRunEvent(7)
	second := d.newRunEvent(8)
	d.insert(repoID, "pr.closed", "", 7)
	d.insert(otherRepoID, "ci.run_completed", "", 7)

	res := d.deliverDue()
	require.Equal(t, 3, res.Enqueued, "two events for the first subscription, one for the second")
	require.Equal(t, 3, res.Delivered)
	require.Equal(t, 3, res.Sent)
	require.Zero(t, res.GaveUpTotal())

	toAll, toPR7 := d.rcv.requests("/all"), d.rcv.requests("/pr7")
	require.Len(t, toAll, 2, "the other type and the other repository are not sent")
	require.Len(t, toPR7, 1, "the pr filter holds")
	require.Equal(t, 3, d.rcv.total(), "nothing reached another path")

	ids := map[string]bool{}
	for _, tc := range []struct {
		got    []hookRequest
		secret string
		other  string
		id     string
		prs    []float64
	}{
		{toAll, all.secret, onlyPR7.secret, allSub.ID, []float64{7, 8}},
		{toPR7, onlyPR7.secret, all.secret, pr7Sub.ID, []float64{7}},
	} {
		var seen []float64
		for _, g := range tc.got {
			require.True(t, g.signatureValid(tc.secret), "the signature verifies over the bytes hookRequest, with the subscriber's secret")
			require.False(t, g.signatureValid(tc.other), "and not with another subscription's secret")
			require.Equal(t, "application/json", g.Header.Get("Content-Type"))
			require.Equal(t, tc.id, g.Header.Get("X-MCP-Subscription-Id"))
			require.Equal(t, strconv.FormatInt(d.clock.Now().Unix(), 10), g.Header.Get("webhook-timestamp"))
			require.Empty(t, g.Header.Get("Authorization"))
			require.Empty(t, g.Header.Get("Cookie"))

			id := g.messageID()
			require.Regexp(t, messageIDShape, id)
			require.False(t, ids[id], "a message ID is used once")
			ids[id] = true

			body := g.body(t)
			require.Equal(t, id, body.EventID, "eventId is the webhook-id, and not the GitHub delivery ID that events/poll shows")
			require.Equal(t, "ci.run_completed", body.Name)
			require.Regexp(t, `^v2\.\d+$`, body.Cursor)
			prs, ok := body.Data["prs"].([]any)
			require.True(t, ok, "data carries the pull requests, as events/poll shows them")
			require.Len(t, prs, 1)
			seen = append(seen, prs[0].(float64))
			require.EqualValues(t, 1, body.Data["run_id"])
			if prs[0].(float64) == 7 {
				require.True(t, first.ReceivedAt.UTC().Equal(body.Timestamp), "timestamp is when the event was hookRequest")
			} else {
				require.True(t, second.ReceivedAt.UTC().Equal(body.Timestamp))
			}
		}
		require.ElementsMatch(t, tc.prs, seen)
	}
	require.Len(t, ids, 3, "the same event on two subscriptions is two deliveries with two message IDs")

	again := d.deliverDue()
	require.Zero(t, again.Sent, "a delivery that ended is not sent again")
	require.Zero(t, again.Enqueued, "and events that were read are not queued again")
}

func TestDeliverDueMatchesTheSHAWhateverItsCase(t *testing.T) {
	t.Parallel()

	const sha = "0123456789abcdef0123456789abcdef01234567"
	d := newDeliverHarness(t)
	upper := d.endpoint("/upper", "sha", strings.ToUpper(sha))
	other := d.endpoint("/other", "sha", "ffffffffffffffffffffffffffffffffffffffff")
	d.subscribeEndpoint(upper)
	d.subscribeEndpoint(other)
	d.advance(time.Second)

	d.insert(repoID, "ci.run_completed", sha)
	res := d.deliverDue()
	require.Equal(t, 1, res.Enqueued, "a subscription written in capitals matches the head SHA that GitHub sent in lower case")
	require.Len(t, d.rcv.requests("/upper"), 1)
	require.Empty(t, d.rcv.requests("/other"), "another SHA matches nothing")
}

func TestDeliverDueGivesAReplayOfAnEventTheMessageIDItHadBefore(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	ev := d.newRunEvent(7)
	require.Equal(t, 1, d.deliverDue().Delivered)

	d.advance(time.Second)
	require.Nil(t, d.unsubscribe(ep.args, d.rcv.url(ep.path)))
	d.advance(time.Second)
	again := subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret)
	again.Cursor = cursorOf(fmt.Sprintf("v2.%d", ev.RepoPosition-1))
	d.subscribe(again)
	d.advance(time.Second)
	require.Equal(t, 1, d.deliverDue().Delivered, "a subscribe from an older cursor sends the event again")

	requests := d.rcv.requests("/hook")
	require.Len(t, requests, 2)
	require.Equal(t, requests[0].messageID(), requests[1].messageID(),
		"the same subscription and event keep one webhook-id, so a receiver that deduplicates on it drops the replay")
	require.Equal(t, requests[0].body(t).EventID, requests[1].body(t).EventID)
	require.True(t, requests[1].signatureValid(ep.secret))
}

func TestDeliverDueBodyCursorIsTheWatermark(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	failing := true
	d.rcv.answer("/hook", func(n int) int {
		if failing && n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})

	first := d.newRunEvent(1)
	d.deliverDue()
	second := d.newRunEvent(2)
	d.deliverDue()
	requests := d.rcv.requests("/hook")
	require.Len(t, requests, 2)
	require.Equal(t, fmt.Sprintf("v2.%d", first.RepoPosition-1), requests[1].body(t).Cursor,
		"the second event is sent while the first is unsent, so its watermark stays below the first")

	d.advance(15 * time.Second)
	d.deliverDue()
	requests = d.rcv.requests("/hook")
	require.Len(t, requests, 3)
	require.Equal(t, requests[0].messageID(), requests[2].messageID())
	require.Equal(t, fmt.Sprintf("v2.%d", first.RepoPosition-1), requests[2].body(t).Cursor, "the oldest unsent event carries the watermark below itself")

	third := d.newRunEvent(3)
	d.deliverDue()
	requests = d.rcv.requests("/hook")
	require.Len(t, requests, 4)
	require.Equal(t, fmt.Sprintf("v2.%d", third.RepoPosition-1), requests[3].body(t).Cursor,
		"with every earlier event delivered, the watermark reaches the event before this one")
	require.Equal(t, second.ID+1, third.ID)
}

func TestDeliverDueRetriesOnTheScheduleWithOneMessageID(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	d.newRunEvent()

	waits := []time.Duration{0, 15 * time.Second, time.Minute, 3 * time.Minute, 6 * time.Minute}
	var tally faucet.DeliverResult
	tally.GaveUp = map[faucet.GiveUpReason]int{}
	for i, wait := range waits {
		if wait > 0 {
			d.advance(wait - time.Second)
			d.subscribeEndpoint(ep)
			early := d.deliverDue()
			require.Zero(t, early.Sent, "attempt %d is not due one second before its backoff ends", i+1)
			d.advance(time.Second)
		}
		d.subscribeEndpoint(ep)
		res := d.deliverDue()
		require.Equal(t, 1, res.Sent, "attempt %d", i+1)
		tally.Retried += res.Retried
		tally.GaveUp[faucet.GiveUpAttemptsExhausted] += res.GaveUp[faucet.GiveUpAttemptsExhausted]
	}
	require.Equal(t, 4, tally.Retried, "the first four failures are retried")
	require.Equal(t, 1, tally.GaveUp[faucet.GiveUpAttemptsExhausted], "the fifth ends the delivery, counted")

	// The gap that the last attempt owes can go out in the same run.
	requests := d.rcv.eventRequests("/hook")
	require.Len(t, requests, 5, "a delivery gets five attempts")
	timestamps := map[string]bool{}
	for _, g := range requests {
		require.Equal(t, requests[0].messageID(), g.messageID(), "every attempt has the same webhook-id")
		require.Equal(t, requests[0].body(t).EventID, g.body(t).EventID)
		require.True(t, g.signatureValid(ep.secret), "every attempt is signed afresh")
		timestamps[g.Header.Get("webhook-timestamp")] = true
	}
	require.Len(t, timestamps, 5, "every attempt carries its own timestamp")

	d.advance(time.Hour)
	require.Zero(t, d.deliverDue().Sent, "nothing follows the fifth attempt")
	require.Len(t, d.rcv.eventRequests("/hook"), 5)
}

func TestDeliverDueEndsOn410And413ButKeepsTheSubscription(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status int
		reason faucet.GiveUpReason
	}{
		{http.StatusGone, faucet.GiveUpEndpointGone},
		{http.StatusRequestEntityTooLarge, faucet.GiveUpEndpointPayloadTooLarge},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			t.Parallel()
			d := newDeliverHarness(t)
			ep := d.endpoint("/hook")
			d.subscribeEndpoint(ep)
			d.advance(time.Second)
			d.rcv.answer("/hook", func(n int) int {
				if n == 1 {
					return tc.status
				}
				return http.StatusOK
			})

			d.newRunEvent()
			res := d.deliverDue()
			require.Equal(t, 1, res.Sent)
			require.Equal(t, map[faucet.GiveUpReason]int{tc.reason: 1}, res.GaveUp)
			require.Zero(t, res.Retried, "the answer ends the delivery, with no retry")

			d.advance(5 * time.Minute)
			healthy := d.refreshStatus(ep)
			require.NotNil(t, healthy)
			require.Nil(t, healthy.LastError, "the endpoint refused this delivery, which does not touch the subscription's status")
			require.Zero(t, d.deliverDue().Sent, "the delivery that ended is not retried")
			require.Len(t, d.rcv.eventRequests("/hook"), 1)

			d.newRunEvent()
			res = d.deliverDue()
			require.Equal(t, 1, res.Delivered, "the subscription lives on, and the next event reaches the hookEndpoint")
			require.Len(t, d.rcv.eventRequests("/hook"), 2)
		})
	}
}

func TestDeliverDueRetriesTheOtherAnswersAndFollowsNoRedirect(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status   int
		category string
	}{
		{http.StatusBadRequest, "http_4xx"},
		{http.StatusNotFound, "http_4xx"},
		{http.StatusTooManyRequests, "http_4xx"},
		{http.StatusInternalServerError, "http_5xx"},
		{http.StatusServiceUnavailable, "http_5xx"},
		{http.StatusMovedPermanently, "http_4xx"},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			t.Parallel()
			d := newDeliverHarness(t)
			ep := d.endpoint("/hook")
			d.subscribeEndpoint(ep)
			d.advance(time.Second)
			d.rcv.answer("/hook", always(tc.status))

			d.newRunEvent()
			res := d.deliverDue()
			require.Equal(t, 1, res.Sent)
			require.Equal(t, 1, res.Retried)
			require.Zero(t, res.GaveUpTotal())
			require.Empty(t, d.rcv.requests("/elsewhere"), "a redirect is never followed")

			d.advance(time.Second)
			refreshed := d.refreshStatus(ep)
			require.NotNil(t, refreshed)
			require.Equal(t, tc.category, *refreshed.LastError, "the category of the failure, and nothing the hookEndpoint sent")
		})
	}
}

func TestDeliverDueCountsAnAnswerWithOversizedHeadersAsAServerError(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.rcv.padHeaders(ep.path)

	d.newRunEvent()
	res := d.deliverDue()
	require.Equal(t, 1, res.Retried, "the client refuses headers past 16 KiB, so the attempt fails")
	d.advance(time.Second)
	status := d.refreshStatus(ep)
	require.NotNil(t, status)
	require.Equal(t, "http_5xx", *status.LastError, "and the category blames the endpoint, as it does for a body that is too large")
}

func TestDeliverDueGivesUpWhenTheWindowHasPassed(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	d.newRunEvent()
	require.Equal(t, 1, d.deliverDue().Retried)

	for range 3 {
		d.advance(5 * time.Minute)
		d.subscribeEndpoint(ep)
	}
	d.advance(time.Minute)
	d.subscribeEndpoint(ep)
	res := d.deliverDue()
	require.Zero(t, res.Sent, "no request goes out after the window")
	require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpWindowExpired: 1}, res.GaveUp)
	require.Len(t, d.rcv.eventRequests("/hook"), 1)
}

func TestDeliverDueExpiredSubscriptionsGetNothing(t *testing.T) {
	t.Parallel()

	t.Run("expired before the events were read", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		d.subscribeEndpoint(d.endpoint("/hook"))
		d.advance(time.Second)
		d.newRunEvent()

		d.advance(10*time.Minute + time.Second)
		res := d.deliverDue()
		require.Zero(t, res.Enqueued, "an expired subscription reads no events")
		require.Zero(t, res.Sent)
		require.Zero(t, d.rcv.total())
	})

	t.Run("expired with a delivery waiting", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		ep := d.endpoint("/hook")
		d.subscribeEndpoint(ep)
		d.advance(time.Second)
		d.rcv.answer("/hook", always(http.StatusInternalServerError))
		d.newRunEvent()
		require.Equal(t, 1, d.deliverDue().Retried)

		d.advance(10*time.Minute + time.Second)
		res := d.deliverDue()
		require.Zero(t, res.Sent, "an expired subscription gets no retry")
		require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpSubscriptionExpired: 1}, res.GaveUp, "its waiting delivery ends, counted")
		require.Equal(t, 1, d.rcv.total())

		d.subscribeEndpoint(ep)
		d.deliverDue()
		require.Empty(t, d.rcv.envelopesOf("/hook", "gap"), "no subscription was left to tell, and the new one lost nothing")
	})
}

func TestDeliverDueSendsOneRequestPerAttemptUnderConcurrentRuns(t *testing.T) {
	t.Parallel()

	const (
		events = 40
		runs   = 6
	)
	d := newDeliverHarness(t)
	d.rcv.delay = 20 * time.Millisecond
	d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	for range events {
		d.newRunEvent()
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results []faucet.DeliverResult
	)
	start := make(chan struct{})
	for range runs {
		wg.Go(func() {
			<-start
			res, err := d.svc.DeliverDue(d.ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("run: %v", err)
			}
			results = append(results, res)
		})
	}
	close(start)
	wg.Wait()

	perMessage := map[string]int{}
	for _, g := range d.rcv.requests("/hook") {
		perMessage[g.messageID()]++
	}
	require.Len(t, perMessage, events, "every event is sent")
	for id, n := range perMessage {
		require.Equal(t, 1, n, "message %s was sent %d times", id, n)
	}
	for _, res := range results {
		d.record(res)
	}
	require.Equal(t, events, d.ledger.Enqueued, "the runs queued each event once between them")
	require.Equal(t, events, d.ledger.Delivered)
}

func TestDeliverDueTakesBackADeliveryWhenALeaseRunsOut(t *testing.T) {
	t.Parallel()

	queue := func(d *deliverHarness) (faucet.DeliveryClaim, faucet.ScanTarget) {
		t.Helper()
		d.subscribeEndpoint(d.endpoint("/hook"))
		d.advance(time.Second)
		ev := d.newRunEvent()
		targets, err := d.store.ScanTargets(d.ctx, d.clock.Now(), 100, 10)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		won, err := d.store.EnqueueDeliveries(d.ctx, d.clock.Now(), faucet.Enqueue{
			Key: targets[0].KeyHash, ExpectedScannedThrough: targets[0].ScannedThrough, NewScannedThrough: ev.ID,
			Deliveries: []faucet.NewDelivery{{EventID: ev.ID, MessageID: "msg_crashed_run"}},
		})
		require.NoError(t, err)
		require.True(t, won)
		d.ledger.Enqueued++
		claim, ok, err := d.store.ClaimDelivery(d.ctx, d.clock.Now(), faucet.DeliveryLease, nil)
		require.NoError(t, err)
		require.True(t, ok, "the run that is about to crash holds the delivery")
		return claim, targets[0]
	}

	t.Run("the lease holds, then runs out", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		queue(d)

		require.Zero(t, d.deliverDue().Sent, "a live lease keeps the delivery from a second sender")
		d.advance(faucet.DeliveryLease - time.Second)
		require.Zero(t, d.deliverDue().Sent)

		d.advance(time.Second)
		res := d.deliverDue()
		require.Equal(t, 1, res.Delivered, "the lease ran out, so the next run sends it")
		requests := d.rcv.requests("/hook")
		require.Len(t, requests, 1)
		require.Equal(t, "msg_crashed_run", requests[0].messageID(), "the webhook-id survived the crash")
	})

	t.Run("a crash on the last attempt ends the delivery without a request", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		queue(d)
		for attempt := 2; attempt <= faucet.MaxDeliveryAttempts; attempt++ {
			d.advance(faucet.DeliveryLease)
			_, ok, err := d.store.ClaimDelivery(d.ctx, d.clock.Now(), faucet.DeliveryLease, nil)
			require.NoError(t, err)
			require.True(t, ok, "attempt %d is claimed once the lease runs out", attempt)
		}

		d.advance(faucet.DeliveryLease)
		res := d.deliverDue()
		require.Zero(t, res.Sent, "five attempts were used, so there is no sixth")
		require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpAttemptsExhausted: 1}, res.GaveUp)
		require.Empty(t, d.rcv.eventRequests("/hook"))
	})
}

// A run counts a gap or a delivery when its request is done, and must also
// finish it. A send that is counted but not finished keeps its lease, and the
// first run after the lease sends it again. The counts of the first run and the
// receivers after it cannot show that, so this test runs once more past the
// lease, and nothing may go out. There are more gaps than workers, so that a
// worker which finishes only its first gap leaves some unfinished. One gap
// endpoint answers slowly, so that a request that takes long is finished too.
// The origin has no limit, so that no worker passes a gap over and one call
// sends everything.
func TestDeliverDueARunPastTheLeaseSendsNothingAgain(t *testing.T) {
	t.Parallel()

	const workers = 8
	const subscriptions = 4 * workers
	d := newDeliverHarness(t, func(deps *faucet.Deps) { deps.Webhook.MaxWorkersPerOrigin = -1 })
	paths := make([]string, subscriptions)
	for i := range subscriptions {
		paths[i] = fmt.Sprintf("/sub%02d", i)
		d.subscribeEndpoint(d.endpoint(paths[i]))
	}
	d.rcv.answerEnvelope(paths[0], "gap", func() int {
		time.Sleep(200 * time.Millisecond)
		return http.StatusOK
	})
	d.advance(time.Second)
	d.newRunEvent()
	d.advance(5 * time.Minute)
	d.newRunEvent()
	purged, err := d.store.Purge(d.ctx, d.clock.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 1, purged.Deleted)

	requireGapAndEventSentOnce := func() {
		t.Helper()
		requireEachGapSentOnce(t, d.rcv, paths...)
		for _, path := range paths {
			require.Len(t, d.rcv.requests(path), 2, "the subscription at %s got its gap envelope and its event once each", path)
		}
	}

	first := d.deliverDue()
	require.False(t, first.Incomplete, "the first run did all the due work")
	require.Equal(t, subscriptions, first.GapsSent)
	require.Zero(t, first.GapsFailed)
	require.Equal(t, subscriptions, first.Delivered)
	requireGapAndEventSentOnce()
	d.requireEveryDeliveryAccountedFor()

	d.advance(faucet.DeliveryLease + time.Second)
	again := d.deliverDue()
	require.Zero(t, again.Claimed, "a run past the lease claims nothing, because the first run finished every delivery")
	require.Zero(t, again.Sent, "and sends no event again")
	require.Zero(t, again.GapsSent+again.GapsFailed, "and sends no gap again, because the first run finished every gap")
	require.Zero(t, again.Delivered+again.Retried+again.GaveUpTotal()+again.Superseded, "and ends no delivery")
	requireGapAndEventSentOnce()
}

func TestDeliverDueSendsTheRepositoriesOfAnOwnerThroughOneSubscription(t *testing.T) {
	t.Parallel()
	const owner, otherOwner = 7, 8
	insert := func(d *deliverHarness, repo, ownerID int64) faucet.Event {
		d.t.Helper()
		d.deliveries++
		ev, _, err := d.store.InsertEvent(d.ctx, faucet.Event{
			Source: "github", DeliveryID: fmt.Sprintf("delivery-%d", d.deliveries), Type: "ci.run_completed",
			RepoID: repo, OwnerID: ownerID, Data: json.RawMessage(sampleData["ci.run_completed"]),
		})
		require.NoError(d.t, err)
		return ev
	}

	t.Run("every repository of the owner, and no other owner's", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		sub := d.subscribeEndpoint(d.endpoint("/hook"))
		d.store.retarget(sub.ID, faucet.OwnerTarget(owner))
		d.advance(time.Second)
		insert(d, repoID, owner)
		insert(d, repoID+1, owner)
		insert(d, repoID+2, otherOwner)

		res := d.deliverDue()
		require.Equal(t, 2, res.Enqueued, "the events of both repositories of the owner are queued")
		require.Equal(t, 2, res.Delivered)
		require.Empty(t, res.GaveUp)
		require.Len(t, d.rcv.requests("/hook"), 2, "the event of the other owner is not sent")
	})

	t.Run("an event that the target no longer covers", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		d.rcv.answer("/hook", func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		})
		sub := d.subscribeEndpoint(d.endpoint("/hook"))
		d.store.retarget(sub.ID, faucet.OwnerTarget(owner))
		d.advance(time.Second)
		insert(d, repoID+1, owner)
		require.Equal(t, 1, d.deliverDue().Retried)

		d.store.retarget(sub.ID, faucet.OwnerTarget(otherOwner))
		d.advance(15 * time.Second)
		res := d.deliverDue()
		require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpRepoMismatch: 1}, res.GaveUp, "the event of another owner ends without a request")
		require.Len(t, d.rcv.requests("/hook"), 1)
	})
}

func TestDeliverDueEndsEveryDeliveryItCannotSendWithAReason(t *testing.T) {
	t.Parallel()

	// answerInTurn answers the requests to /hook with statuses in turn, and
	// every later one with 200.
	answerInTurn := func(d *deliverHarness, statuses ...int) {
		d.rcv.answer("/hook", func(n int) int {
			if n <= len(statuses) {
				return statuses[n-1]
			}
			return http.StatusOK
		})
	}
	failOnce := func(d *deliverHarness) { answerInTurn(d, http.StatusInternalServerError) }
	insertRaw := func(d *deliverHarness, data string) faucet.Event {
		d.t.Helper()
		d.deliveries++
		ev, _, err := d.store.InsertEvent(d.ctx, faucet.Event{
			Source: "github", DeliveryID: fmt.Sprintf("delivery-%d", d.deliveries), Type: "ci.run_completed", RepoID: repoID, Data: json.RawMessage(data),
		})
		require.NoError(d.t, err)
		return ev
	}
	// below is the cursor of the place before ev on its line: every event of
	// the repository up to it has ended, and ev lies above it.
	below := func(ev faucet.Event) string { return "v2." + strconv.FormatInt(int64(ev.RepoPosition)-1, 10) }

	// Each run returns the result of the run that ended the delivery, and the
	// cursor of the gap that the subscriber is owed for it, or "" when it is
	// owed none.
	for name, tc := range map[string]struct {
		reason faucet.GiveUpReason
		// requests is how many event requests went out, the gap aside.
		requests int
		run      func(d *deliverHarness, ep hookEndpoint) (faucet.DeliverResult, string)
	}{
		"the event was purged while the delivery waited": {faucet.GiveUpEventPurged, 1, func(d *deliverHarness, _ hookEndpoint) (faucet.DeliverResult, string) {
			failOnce(d)
			ev := d.newRunEvent()
			require.Equal(d.t, 1, d.deliverDue().Retried)
			_, err := d.store.Purge(d.ctx, d.clock.Now().Add(time.Hour))
			require.NoError(d.t, err)
			d.advance(15 * time.Second)
			// The purge deleted the event, so the gap names the line's purge
			// mark: nothing of the repository is left below it.
			return d.deliverDue(), "v2." + strconv.FormatInt(int64(ev.RepoPosition), 10)
		}},
		"the event is not a JSON object": {faucet.GiveUpEventMalformed, 0, func(d *deliverHarness, _ hookEndpoint) (faucet.DeliverResult, string) {
			ev := insertRaw(d, `[1,2]`)
			return d.deliverDue(), below(ev)
		}},
		"the body would pass 256 KiB": {faucet.GiveUpEventTooLarge, 0, func(d *deliverHarness, _ hookEndpoint) (faucet.DeliverResult, string) {
			ev := insertRaw(d, `{"blob":"`+strings.Repeat("x", 300<<10)+`"}`)
			return d.deliverDue(), below(ev)
		}},
		"the endpoint answers 413": {faucet.GiveUpEndpointPayloadTooLarge, 1, func(d *deliverHarness, _ hookEndpoint) (faucet.DeliverResult, string) {
			answerInTurn(d, http.StatusRequestEntityTooLarge)
			ev := d.newRunEvent()
			return d.deliverDue(), below(ev)
		}},
		"the endpoint answers 413 while an earlier event waits for its retry": {faucet.GiveUpEndpointPayloadTooLarge, 2, func(d *deliverHarness, _ hookEndpoint) (faucet.DeliverResult, string) {
			answerInTurn(d, http.StatusInternalServerError, http.StatusRequestEntityTooLarge)
			earlier := d.newRunEvent()
			require.Equal(d.t, 1, d.deliverDue().Retried)
			d.newRunEvent()
			// The earlier event is not delivered yet, so the gap's cursor
			// stays below it too.
			return d.deliverDue(), below(earlier)
		}},
		"the fifth attempt failed": {faucet.GiveUpAttemptsExhausted, 5, func(d *deliverHarness, ep hookEndpoint) (faucet.DeliverResult, string) {
			answerInTurn(d, slices.Repeat([]int{http.StatusInternalServerError}, faucet.MaxDeliveryAttempts)...)
			ev := d.newRunEvent()
			var res faucet.DeliverResult
			for _, wait := range []time.Duration{0, 15 * time.Second, time.Minute, 3 * time.Minute, 6 * time.Minute} {
				d.advance(wait)
				d.subscribeEndpoint(ep)
				res = d.deliverDue()
			}
			return res, below(ev)
		}},
		"the window passed while the delivery waited": {faucet.GiveUpWindowExpired, 1, func(d *deliverHarness, ep hookEndpoint) (faucet.DeliverResult, string) {
			failOnce(d)
			ev := d.newRunEvent()
			require.Equal(d.t, 1, d.deliverDue().Retried)
			for range 3 {
				d.advance(5 * time.Minute)
				d.subscribeEndpoint(ep)
			}
			d.advance(time.Minute)
			d.subscribeEndpoint(ep)
			return d.deliverDue(), below(ev)
		}},
		// SEP-3415: a receiver answers 410 when it rejects a delivery on
		// purpose, so it has not lost the event.
		"the endpoint answers 410": {faucet.GiveUpEndpointGone, 1, func(d *deliverHarness, _ hookEndpoint) (faucet.DeliverResult, string) {
			answerInTurn(d, http.StatusGone)
			d.newRunEvent()
			return d.deliverDue(), ""
		}},
		// The event is outside what the subscription is granted, so it was
		// never the subscriber's to lose.
		"the name now means another repository": {faucet.GiveUpRepoMismatch, 1, func(d *deliverHarness, ep hookEndpoint) (faucet.DeliverResult, string) {
			failOnce(d)
			d.newRunEvent()
			require.Equal(d.t, 1, d.deliverDue().Retried)
			d.authz.mu.Lock()
			d.authz.repos[testRepo] = deniedRepoID
			d.authz.mu.Unlock()
			d.advance(time.Second)
			d.subscribeEndpoint(ep)
			d.advance(15 * time.Second)
			return d.deliverDue(), ""
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDeliverHarness(t)
			ep := d.endpoint("/hook")
			sub := d.subscribeEndpoint(ep)
			d.advance(time.Second)

			res, gapCursor := tc.run(d, ep)
			require.Equal(t, map[faucet.GiveUpReason]int{tc.reason: 1}, res.GaveUp, "the delivery ends with its reason, counted")
			require.Zero(t, res.Delivered)
			require.Len(t, d.rcv.eventRequests("/hook"), tc.requests, "no request goes out for it but the ones that failed or that the endpoint refused")
			require.True(t, d.logsContain(string(tc.reason)), "one log line names the reason")
			d.requireGapOfGiveUp(ep, sub.ID, gapCursor)
		})
	}

	t.Run("a body just under the limit is sent", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		d.subscribeEndpoint(d.endpoint("/hook"))
		d.advance(time.Second)
		insertRaw(d, `{"blob":"`+strings.Repeat("x", 200<<10)+`"}`)
		require.Equal(t, 1, d.deliverDue().Delivered)
	})
}

func TestDeliverDueEndsADeliveryWhoseSecretDoesNotOpen(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	sub := d.subscribeEndpoint(ep)
	d.advance(time.Second)
	for range 3 {
		d.newRunEvent()
	}
	d.store.tamperSecret(d.rows()[0].KeyHash)

	res := d.deliverDue()
	require.Equal(t, 3, res.GaveUp[faucet.GiveUpSecretUnreadable], "the delivery that was tried and the two that waited behind it")
	require.Zero(t, d.rcv.total(), "nothing is sent without the secret")
	require.Empty(t, d.rows(), "the subscription is dead, and a refresh seals the secret again")
	require.True(t, d.logsContain(sub.ID))

	d.advance(time.Second)
	d.subscribeEndpoint(ep)
	d.newRunEvent()
	require.Equal(t, 1, d.deliverDue().Delivered, "the refresh made a working subscription")
	require.Empty(t, d.rcv.envelopesOf("/hook", "gap"), "the dead subscription was deleted with the secret that could sign a gap, and the new one lost nothing")
}

// The log line of a give-up says whether the store recorded a gap. A dead
// delivery whose subscription the store deleted owes none.
func TestDeliverDueLogsNoGapOwedForADeadDeliveryWhoseSubscriptionWasDeleted(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	d.newRunEvent()
	d.store.tamperSecret(d.rows()[0].KeyHash)

	require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpSecretUnreadable: 1}, d.deliverDue().GaveUp)
	require.Empty(t, d.rows(), "the store deleted the subscription with the delivery")
	require.Contains(t, logLine(t, d.logs.String(), "webhook given up"), "gap_owed=false", "no subscription is left to owe a gap to")
}

// renewBeforeDead renews a subscription once, between the claim of a dead
// delivery and its end. The renewal seals the secret again, so the row no
// longer holds the sealed bytes that the claim read.
type renewBeforeDead struct {
	once  sync.Once
	renew func() error
	err   error
}

func (r *renewBeforeDead) before(f faucet.Finish) {
	if f.Kind == faucet.FinishDead {
		r.once.Do(func() { r.err = r.renew() })
	}
}

// renewingStore is a Store whose FinishDelivery of a dead delivery runs a
// renewal first.
type renewingStore struct {
	faucet.Store
	renewBeforeDead
}

func (s *renewingStore) FinishDelivery(ctx context.Context, ref faucet.DeliveryRef, now time.Time, f faucet.Finish) (faucet.FinishResult, error) {
	s.before(f)
	return s.Store.FinishDelivery(ctx, ref, now, f)
}

// A renewal that seals a new secret after the claim of a delivery whose secret
// does not open keeps the subscription, and its subscriber lost the event. It
// gets one gap, signed with the secret that the renewal sealed.
func TestDeliverDueSendsAGapWhenARenewalKeepsASubscriptionWhoseSecretDidNotOpen(t *testing.T) {
	t.Parallel()

	renewing := &renewingStore{}
	d := newDeliverHarness(t, func(deps *faucet.Deps) { renewing.Store, deps.Store = deps.Store, renewing })
	ep := d.endpoint("/hook")
	sub := d.subscribeEndpoint(ep)
	renewing.renew = func() error {
		_, err := d.call(methodSubscribe, subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret))
		return err
	}
	d.advance(time.Second)
	lost := d.newRunEvent()
	d.store.tamperSecret(d.rows()[0].KeyHash)

	res := d.deliverDue()
	require.NoError(t, renewing.err)
	require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpSecretUnreadable: 1}, res.GaveUp, "the delivery that was tried ends")
	require.Empty(t, d.rcv.eventRequests("/hook"), "nothing is sent without the secret")
	require.Len(t, d.rows(), 1, "the renewal sealed a new secret, so the subscription stays")
	require.Contains(t, logLine(t, d.logs.String(), "webhook given up"), "gap_owed=true", "the subscription that stays is owed a gap")
	d.requireGapOfGiveUp(ep, sub.ID, "v2."+strconv.FormatInt(int64(lost.RepoPosition)-1, 10))
}

func TestDeliverDueQueuesNoMoreThanTheCapAndLosesNothing(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	const events = faucet.MaxPendingDeliveries + 20
	for range events {
		d.newRunEvent()
	}

	res := d.deliverDue()
	require.Equal(t, faucet.MaxPendingDeliveries, res.Enqueued, "the queue stops at the cap")
	require.Equal(t, faucet.MaxPendingDeliveries, res.Retried)
	d.advance(time.Second)
	require.Zero(t, d.deliverDue().Enqueued, "a subscription at the cap reads no more events")

	d.rcv.answer("/hook", always(http.StatusOK))
	d.advance(15 * time.Second)
	require.Equal(t, faucet.MaxPendingDeliveries, d.deliverDue().Delivered)
	res = d.deliverDue()
	require.Equal(t, 20, res.Enqueued, "the events behind the cap were waiting in the log")
	require.Equal(t, 20, res.Delivered)

	ok := map[string]bool{}
	for _, g := range d.rcv.requests("/hook") {
		ok[g.messageID()] = true
	}
	require.Len(t, ok, events, "every event reached the hookEndpoint")
}

func TestDeliverDueFillsOnlyTheSlotsThatAreLeftUnderTheCap(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	for range faucet.MaxPendingDeliveries - 1 {
		d.newRunEvent()
	}
	require.Equal(t, faucet.MaxPendingDeliveries-1, d.deliverDue().Enqueued)

	for range 3 {
		d.newRunEvent()
	}
	d.advance(time.Second)
	require.Equal(t, 1, d.deliverDue().Enqueued, "99 are waiting, so one more event fits and the other two stay in the log")
}

func TestDeliverDueStopsAtItsLimits(t *testing.T) {
	t.Parallel()

	t.Run("200 claims a run", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		for _, path := range []string{"/a", "/b", "/c"} {
			d.subscribeEndpoint(d.endpoint(path))
		}
		d.advance(time.Second)
		for range faucet.MaxPendingDeliveries {
			d.newRunEvent()
		}

		first := d.deliverDue()
		require.Equal(t, 300, first.Enqueued)
		require.Equal(t, 200, first.Claimed)
		require.True(t, first.Incomplete, "due work is left")
		second := d.deliverDue()
		require.Equal(t, 100, second.Claimed)
		require.False(t, second.Incomplete)
	})

	t.Run("a run that is out of time still sends what is queued and reports no error", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		d.clock.Set(time.Now()).MustWait(d.ctx)
		d.subscribeEndpoint(d.endpoint("/hook"))
		d.advance(time.Second)
		d.rcv.answer("/hook", func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		})
		d.newRunEvent()
		require.Equal(t, 1, d.deliverDue().Retried)
		d.newRunEvent()
		d.advance(15 * time.Second)

		short, cancel := context.WithDeadline(d.ctx, d.clock.Now().Add(15*time.Second))
		defer cancel()
		res := d.deliverDueWith(short)
		require.Zero(t, res.Enqueued, "with under 20 seconds left, no new event is read")
		require.Equal(t, 1, res.Delivered, "and the retry that is due still goes out")
		require.True(t, res.Incomplete)
		require.Equal(t, 1, d.deliverDueWith(context.Background()).Enqueued, "the next run reads the event")

		ended, endNow := context.WithCancel(d.ctx)
		endNow()
		res = d.deliverDueWith(ended)
		require.True(t, res.Incomplete, "a context that ended is no failure")
	})

	t.Run("a run reads the events of more than 200 subscriptions", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		const principals, perPrincipal = 3, 90
		for p := range principals {
			d.as(fmt.Sprintf("user-%d", p))
			for n := range perPrincipal {
				d.subscribeEndpoint(d.endpoint(fmt.Sprintf("/hook/%d/%d", p, n)))
			}
		}
		d.advance(time.Second)
		d.newRunEvent()

		res := d.deliverDue()
		require.Equal(t, principals*perPrincipal, res.Enqueued, "every subscription's event is queued in one run")
		require.Equal(t, 200, res.Claimed)
		require.True(t, res.Incomplete)
	})

	t.Run("no attempt starts with under 10 seconds left", func(t *testing.T) {
		t.Parallel()
		d := newDeliverHarness(t)
		d.clock.Set(time.Now()).MustWait(d.ctx) // The run's deadline is a real time, so the mock clock must be near it.
		d.subscribeEndpoint(d.endpoint("/hook"))
		d.advance(time.Second)
		d.newRunEvent()

		short, cancel := context.WithDeadline(d.ctx, d.clock.Now().Add(9*time.Second))
		defer cancel()
		res := d.deliverDueWith(short)
		require.Zero(t, res.Claimed)
		require.True(t, res.Incomplete)
		require.Zero(t, d.rcv.total())

		long, cancelLong := context.WithDeadline(d.ctx, d.clock.Now().Add(21*time.Second))
		defer cancelLong()
		got := d.deliverDueWith(long)
		require.Equal(t, 1, got.Delivered, "%+v", got)
	})
}

func TestDeliverDueKeepsTheSecretAndTheURLOutOfLogsRowsAndErrors(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook-token-5f3a91")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.rcv.answer(ep.path, func(n int) int {
		if n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	d.newRunEvent()
	d.deliverDue()
	d.advance(15 * time.Second)
	d.deliverDue()
	d.newRunEvent()
	d.store.err = xerrors.New("database is down")
	_, err := d.svc.DeliverDue(d.ctx)
	require.Error(t, err)
	d.store.err = nil
	d.ledgerSkip = true

	key := decodedSecret(t, ep.secret)
	needles := []string{ep.secret, strings.TrimPrefix(ep.secret, "whsec_"), "hook-token-5f3a91", d.rcv.url(ep.path)}
	for _, needle := range needles {
		require.NotContains(t, d.logs.String(), needle, "the log never holds the secret or the callback URL")
		require.NotContains(t, err.Error(), needle)
	}
	for _, row := range d.rows() {
		require.NotContains(t, string(row.SecretEnc), string(key), "the row holds the secret sealed")
	}
	require.NotEmpty(t, d.logs.String())
}

func TestDeliverDueReportsEventsThatAPurgeDeletedBeforeTheyWereRead(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	sub := d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	d.newRunEvent()
	d.newRunEvent()
	_, err := d.store.Purge(d.ctx, d.clock.Now().Add(time.Hour))
	require.NoError(t, err)

	res := d.deliverDue()
	require.Equal(t, 1, res.Gaps, "the subscription missed events")
	require.Zero(t, res.Enqueued)
	require.Equal(t, 1, d.rcv.total(), "the gap envelope is the only request")
	require.True(t, d.logsContain(sub.ID))

	d.newRunEvent()
	res = d.deliverDue()
	require.Zero(t, res.Gaps, "the next event is read from past the purge")
	require.Equal(t, 1, res.Delivered)
}

func TestDeliverDueNeedsWebhookDeliveryToBeOn(t *testing.T) {
	t.Parallel()

	svc, err := faucet.New(testDeps(&fakeStore{}))
	require.NoError(t, err)
	_, err = svc.DeliverDue(context.Background())
	require.ErrorIs(t, err, faucet.ErrNoWebhook)
}

func TestDeliverDueReturnsTheStoreError(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	d.newRunEvent()
	d.store.err = xerrors.New("database is down")
	_, err := d.svc.DeliverDue(d.ctx)
	require.ErrorContains(t, err, "database is down")
	require.Zero(t, d.rcv.total())
	d.store.err = nil
	d.ledgerSkip = true
	require.Equal(t, 1, d.deliverDue().Delivered, "the next run picks the work up")
}

func (d *deliverHarness) refreshStatus(ep hookEndpoint) *deliveredStatus {
	d.t.Helper()
	res, err := d.call(methodSubscribe, subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret))
	require.NoError(d.t, err)
	raw, ok := res.fields["deliveryStatus"]
	if !ok {
		return nil
	}
	var st deliveredStatus
	require.NoError(d.t, json.Unmarshal(raw, &st))
	return &st
}

type deliveredStatus struct {
	Active         bool    `json:"active"`
	LastDeliveryAt string  `json:"lastDeliveryAt"`
	LastError      *string `json:"lastError"`
	FailedSince    string  `json:"failedSince"`
}

func TestSubscribeReportsTheDeliveryStatusOfARefreshedSubscription(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	res, err := d.call(methodSubscribe, subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret))
	require.NoError(t, err)
	require.NotContains(t, res.fields, "deliveryStatus", "a new subscription has no delivery history")
	d.advance(time.Second)
	d.rcv.answer(ep.path, func(n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})

	healthy := d.refreshStatus(ep)
	require.NotNil(t, healthy)
	require.True(t, healthy.Active)
	require.Nil(t, healthy.LastError)
	require.Empty(t, healthy.LastDeliveryAt)
	require.Empty(t, healthy.FailedSince)

	d.newRunEvent()
	failedAt := d.clock.Now()
	d.deliverDue()
	d.advance(time.Second)
	failing := d.refreshStatus(ep)
	require.Equal(t, "http_5xx", *failing.LastError)
	require.Equal(t, failedAt.UTC().Format(time.RFC3339), failing.FailedSince)
	require.True(t, failing.Active, "Superblink Events does not suspend")

	d.advance(15 * time.Second)
	deliveredAt := d.clock.Now()
	d.deliverDue()
	d.advance(time.Second)
	recovered := d.refreshStatus(ep)
	require.Nil(t, recovered.LastError, "a 2xx clears the failure")
	require.Equal(t, deliveredAt.UTC().Format(time.RFC3339), recovered.LastDeliveryAt)
	require.Empty(t, recovered.FailedSince)
}

// finishRecordingStore reports what the store answered to each result of an
// attempt, in the order the answers came.
type finishRecordingStore struct {
	faucet.Store
	answers chan faucet.FinishResult
}

func (s *finishRecordingStore) FinishDelivery(ctx context.Context, ref faucet.DeliveryRef, now time.Time, finish faucet.Finish) (faucet.FinishResult, error) {
	res, err := s.Store.FinishDelivery(ctx, ref, now, finish)
	s.answers <- res
	return res, err
}

// Which of the two runs sends the new subscription's delivery depends on which
// of the workers claims first, because a worker of the older run that has not
// claimed yet can take it. The test therefore reads the answers of the store
// and the sums of both runs, and never the result of one run.
func TestDeliverDueAnAttemptOfAnOlderSubscriptionDoesNotEndTheNewOnesDelivery(t *testing.T) {
	t.Parallel()

	answers := make(chan faucet.FinishResult, 4)
	d := newDeliverHarness(t, func(deps *faucet.Deps) {
		deps.Store = &finishRecordingStore{Store: deps.Store, answers: answers}
	})
	d.ledgerSkip = true
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.newRunEvent()

	olderGate, newerGate := make(chan struct{}), make(chan struct{})
	releaseOlder, releaseNewer := sync.OnceFunc(func() { close(olderGate) }), sync.OnceFunc(func() { close(newerGate) })
	t.Cleanup(func() { releaseOlder(); releaseNewer() })
	arrived := make(chan struct{}, 2)
	d.rcv.answer("/hook", func(n int) int {
		switch n {
		case 1:
			arrived <- struct{}{}
			<-olderGate
			return http.StatusGone
		case 2:
			arrived <- struct{}{}
			<-newerGate
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	awaitRequest := func() {
		t.Helper()
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never arrived")
		}
	}

	awaitAnswer := func() faucet.FinishResult {
		t.Helper()
		select {
		case res := <-answers:
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("the store was never asked to record a result")
			return faucet.FinishResult{}
		}
	}

	older := d.runDeliverDue()
	awaitRequest()
	d.advance(time.Second)
	require.Nil(t, d.unsubscribe(ep.args, d.rcv.url(ep.path)))
	again := subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret)
	again.Cursor = raw("v2.0")
	d.subscribe(again)
	newer := d.runDeliverDue()
	awaitRequest()

	releaseOlder()
	require.False(t, awaitAnswer().Accepted, "the 410 belongs to a subscription that is gone, so the store drops it while the new delivery is in flight")
	releaseNewer()
	require.True(t, awaitAnswer().Accepted, "the new subscription's own attempt records its own 500")

	olderRes, newerRes := older(), newer()
	require.Equal(t, 1, olderRes.Superseded+newerRes.Superseded, "the older attempt is counted as superseded")
	require.Zero(t, olderRes.GaveUp[faucet.GiveUpEndpointGone]+newerRes.GaveUp[faucet.GiveUpEndpointGone], "its 410 ends nothing of the new subscription")
	require.Equal(t, 1, olderRes.Retried+newerRes.Retried, "the new subscription's own 500 is a retry")

	d.advance(16 * time.Second)
	require.Equal(t, 1, d.deliverDue().Delivered, "the new subscription's event is still queued and goes out on retry")
}

func TestPurgeCountsTheDeliveriesThatEndWithAnExpiredSubscription(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	d.ledgerSkip = true
	ep := d.endpoint("/hook")
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.newRunEvent()
	d.newRunEvent()
	require.Equal(t, 2, d.deliverDue().Retried)
	d.advance(11 * time.Minute)

	res, err := d.svc.Purge(d.ctx, d.clock.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 1, res.ExpiredSubscriptions)
	require.EqualValues(t, 2, res.EndedDeliveries, "the two queued deliveries ended with their subscription, and the purge says so")
	require.Empty(t, d.store.deliveryRows())
	require.Equal(t, 1, strings.Count(d.logs.String(), "events purged"), "one log line")
	require.Contains(t, d.logs.String(), "deliveries_ended=2")
}

func TestDeliverDueEndsASubscriptionWhoseArgumentsDoNotDecodeAndNeverRescansIt(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.newRunEvent()
	require.Equal(t, 1, d.deliverDue().Retried)
	d.store.corruptArguments(d.rows()[0].KeyHash)
	d.newRunEvent()

	res := d.deliverDue()
	require.Equal(t, 1, res.GaveUp[faucet.GiveUpArgumentsUndecodable], "the delivery that was queued ends with the subscription and is counted")
	require.Empty(t, d.rows(), "the subscription ended")
	require.Empty(t, d.store.deliveryRows())

	d.newRunEvent()
	d.deliverDue()
	d.deliverDue()
	require.Equal(t, 1, strings.Count(d.logs.String(), "stored arguments do not decode"), "later runs do not read it again")
	require.Empty(t, d.rcv.envelopesOf("/hook", "gap"), "the subscription is deleted, so no gap goes out for it")
}

type finishFailsStore struct {
	faucet.Store
	before func()
}

func (s *finishFailsStore) FinishDelivery(context.Context, faucet.DeliveryRef, time.Time, faucet.Finish) (faucet.FinishResult, error) {
	s.before()
	return faucet.FinishResult{}, xerrors.New("connection reset by peer")
}

func TestDeliverDueReturnsAStoreErrorThatTheEndOfTheRunDidNotCause(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := newDeliverHarness(t, func(deps *faucet.Deps) {
		deps.Store = &finishFailsStore{Store: deps.Store, before: cancel}
	})
	d.ledgerSkip = true
	d.subscribeEndpoint(d.endpoint("/hook"))
	d.advance(time.Second)
	d.newRunEvent()

	res, err := d.svc.DeliverDue(ctx)
	require.ErrorContains(t, err, "connection reset by peer", "the run ended while the store failed for its own reason, and the failure is not hidden")
	require.Equal(t, 1, res.Claimed)
}
