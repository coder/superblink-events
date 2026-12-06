package faucet_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
)

func withSendOnIngest(d *faucet.Deps) { d.Webhook.SendOnIngest = true }

// newSendingHarness is a deliver harness whose webhook handler sends what an
// event queued before it answers, and whose caller may read the repository of
// octokit/webhooks' recorded payloads.
func newSendingHarness(t *testing.T, mutate ...func(*faucet.Deps)) *deliverHarness {
	t.Helper()
	d := newDeliverHarness(t, append([]func(*faucet.Deps){withSendOnIngest}, mutate...)...)
	d.allow(releaseRepo, releaseRepoID)
	return d
}

// recordedEndpoint is an endpoint for the events of the recorded repository.
func (d *deliverHarness) recordedEndpoint(path string) hookEndpoint {
	d.t.Helper()
	return hookEndpoint{path: path, secret: newSecret(d.t, 32), args: args("repo", releaseRepo)}
}

// subscribePRs subscribes ep to pr.activity, as Superblink does to learn of a
// push to the branch of a pull request that it approved.
func (d *deliverHarness) subscribePRs(ep hookEndpoint) subscribed {
	d.t.Helper()
	return d.subscribe(&rawParams{Name: "pr.activity", Arguments: raw(ep.args), Delivery: deliveryTo(d.rcv.url(ep.path), ep.secret)})
}

// pushed is the recorded synchronize of a pull request, the event that GitHub
// sends after "Update branch".
func pushed(t *testing.T) []byte {
	t.Helper()
	return fixture(t, "pull_request_synchronize")
}

// postEvent posts a signed delivery to the webhook handler and returns its
// answer once the handler has returned.
func (d *deliverHarness) postEvent(event, delivery string, body []byte) string {
	d.t.Helper()
	rec := serveWebhook(d.svc.WebhookHandler(), newRequest(http.MethodPost, body, event, delivery))
	return strings.TrimSpace(rec.Body.String())
}

// webhookID is the webhook-id of the delivery of an event to sub.
func (d *deliverHarness) webhookID(sub subscribed, eventID int64) string {
	d.t.Helper()
	for _, row := range d.rows() {
		if row.KeyHash.ID() == sub.ID {
			return messageIDOf(hmacOf(testWebhookKey, "faucet webhook-id v1"), row.KeyHash, eventID)
		}
	}
	d.t.Fatalf("no subscription %s", sub.ID)
	return ""
}

func (d *deliverHarness) newestEventID() int64 {
	d.t.Helper()
	events := d.store.stored()
	require.NotEmpty(d.t, events)
	return events[len(events)-1].ID
}

func TestAWebhookSendsTheEventItStoredBeforeItAnswers(t *testing.T) {
	t.Parallel()

	t.Run("a typed event", func(t *testing.T) {
		t.Parallel()
		d := newSendingHarness(t)
		ep := d.recordedEndpoint("/superblink")
		sub := d.subscribePRs(ep)
		d.advance(time.Second)

		require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)))

		got := d.rcv.requests("/superblink")
		require.Len(t, got, 1, "the delivery reached the endpoint before GitHub got its answer, with no scheduled run")
		require.True(t, got[0].signatureValid(ep.secret))
		require.Equal(t, d.webhookID(sub, d.newestEventID()), got[0].messageID())
		body := got[0].body(t)
		require.Equal(t, got[0].messageID(), body.EventID)
		require.Equal(t, "pr.activity", body.Name)
		require.Equal(t, "synchronize", body.Data["action"])
		require.Empty(t, d.store.deliveryRows(), "nothing stays queued")

		require.Zero(t, d.deliverDue().Claimed, "the scheduled run has nothing left to send")
		require.Equal(t, 1, d.rcv.total())
	})

	t.Run("a raw event", func(t *testing.T) {
		t.Parallel()
		d := newSendingHarness(t, withRawStore)
		ep := d.recordedEndpoint("/releases")
		sub := d.subscribeRaw("github.release", ep)
		d.advance(time.Second)

		rawID := d.deliverRaw("release", publishedRelease(t))

		got := d.rcv.requests("/releases")
		require.Len(t, got, 1, "the raw delivery reached the endpoint before GitHub got its answer")
		require.True(t, got[0].signatureValid(ep.secret))
		require.Equal(t, d.webhookID(sub, rawID), got[0].messageID())
		require.Equal(t, "github.release", got[0].body(t).Name)
		require.Zero(t, d.store.rawOutboxRows(), "nothing stays queued")

		require.Zero(t, d.deliverDue().Claimed)
		require.Equal(t, 1, d.rcv.total())
	})
}

// The lease of a claim keeps the scheduled run off a delivery that the
// webhook request is sending, however the two calls interleave.
func TestTheScheduledRunNeverSendsWhatAWebhookRequestIsSending(t *testing.T) {
	t.Parallel()

	d := newSendingHarness(t)
	ep := d.recordedEndpoint("/superblink")
	sub := d.subscribePRs(ep)
	d.advance(time.Second)
	inFlight, release := newSignal(), newSignal()
	// A failed test releases the request too, or closing the receiver would
	// wait for it.
	t.Cleanup(release.fire)
	d.rcv.answer("/superblink", func(int) int {
		inFlight.fire()
		<-release.done
		return http.StatusOK
	})

	answered := serveAsync(d.svc.WebhookHandler(), "pull_request", "update-branch", pushed(t))
	inFlight.await(t, "the request of the webhook's run")
	res := d.deliverDue()
	require.Zero(t, res.Claimed, "the delivery is leased to the webhook's run")
	require.Zero(t, res.Sent)
	require.Equal(t, 1, d.rcv.total())

	release.fire()
	require.Equal(t, "stored", strings.TrimSpace((<-answered).Body.String()))
	got := d.rcv.requests("/superblink")
	require.Len(t, got, 1)
	require.Equal(t, d.webhookID(sub, d.newestEventID()), got[0].messageID())
	require.Zero(t, d.deliverDue().Claimed)
	require.Equal(t, 1, d.rcv.total(), "one request for the delivery, from either run")
}

// GitHub can drop its request while the send runs. The attempt still ends
// and records its result, so the delivery is not sent again.
func TestASendOutlivesTheGitHubRequestThatDropped(t *testing.T) {
	t.Parallel()

	d := newSendingHarness(t)
	d.subscribePRs(d.recordedEndpoint("/superblink"))
	d.advance(time.Second)
	inFlight, release := newSignal(), newSignal()
	t.Cleanup(release.fire)
	d.rcv.answer("/superblink", func(int) int {
		inFlight.fire()
		<-release.done
		return http.StatusOK
	})

	ctx, drop := context.WithCancel(d.ctx)
	req := newRequest(http.MethodPost, pushed(t), "pull_request", "update-branch").WithContext(ctx)
	served := make(chan *httptest.ResponseRecorder, 1)
	go func() { served <- serveWebhook(d.svc.WebhookHandler(), req) }()
	inFlight.await(t, "the request of the webhook's run")
	drop()
	release.fire()
	<-served

	require.Empty(t, d.store.deliveryRows(), "the attempt recorded its delivery")
	d.advance(faucet.DeliveryLease + time.Second)
	require.Zero(t, d.deliverDue().Claimed, "no lease waits to lapse")
	require.Len(t, d.rcv.requests("/superblink"), 1)
}

// The run at ingest records each result by its deadline too, so a store that
// is slow to record one cannot hold GitHub's answer past it. The delivery whose
// result went unrecorded waits out its lease, and the scheduled run sends it
// again with the same webhook-id.
//
// In a synctest bubble the endpoint takes 4 of the 6 seconds that an attempt
// may take with no wait in real time. The transport stands in for the
// receiver, because a goroutine that waits on a socket keeps the bubble's
// clock still.
func TestAWebhookRequestAnswersByItsDeadlineWhenTheStoreIsSlowToRecord(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// The run's deadline is counted by the bubble's clock, which starts in
		// 2000, and its time left by the service's mock clock.
		time.Sleep(time.Until(quartz.NewMock(t).Now()))
		store := &slowFinishStore{}
		store.slow.Store(true)
		var (
			mu   sync.Mutex
			sent []string
		)
		d := newSendingHarness(t, func(deps *faucet.Deps) {
			store.Store = deps.Store
			deps.Store = store
			deps.Webhook.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				time.Sleep(4 * time.Second)
				mu.Lock()
				defer mu.Unlock()
				sent = append(sent, req.Header.Get("webhook-id"))
				return answersOK(req)
			})}
		})
		d.rcv.server.Close()
		sub := d.subscribePRs(d.recordedEndpoint("/superblink"))
		time.Sleep(time.Second)
		d.clock.Set(time.Now())

		arrived := time.Now()
		require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)))
		require.LessOrEqual(t, time.Since(arrived), 8*time.Second, "GitHub gets its answer by the run's deadline, although the store recorded nothing")
		require.True(t, d.logsContain("the run at ingest failed"))
		want := d.webhookID(sub, d.newestEventID())
		mu.Lock()
		require.Equal(t, []string{want}, sent)
		mu.Unlock()

		store.slow.Store(false)
		d.advance(faucet.DeliveryLease + time.Second)
		require.Equal(t, 1, d.deliverDueWith(context.WithoutCancel(d.ctx)).Delivered)
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{want, want}, sent, "the scheduled run sends it again with the same webhook-id")
	})
}

// slowFinishStore holds each record of a typed delivery's result until its
// context ends while slow is set, as a store behind a long lock queue does.
type slowFinishStore struct {
	faucet.Store
	slow atomic.Bool
}

func (s *slowFinishStore) FinishDelivery(ctx context.Context, ref faucet.DeliveryRef, now time.Time, f faucet.Finish) (faucet.FinishResult, error) {
	if s.slow.Load() {
		<-ctx.Done()
		return faucet.FinishResult{}, ctx.Err()
	}
	return s.Store.FinishDelivery(ctx, ref, now, f)
}

func TestEveryEventIsSentOnceWhileWebhooksAndScheduledRunsOverlap(t *testing.T) {
	t.Parallel()

	const events = 24
	d := newSendingHarness(t)
	d.subscribePRs(d.recordedEndpoint("/superblink"))
	d.advance(time.Second)
	body := pushed(t)

	// The scheduled runs loop in their own goroutine, which never touches
	// d.t, and the test records their results once they stopped.
	stop := make(chan struct{})
	type cronRuns struct {
		results []faucet.DeliverResult
		err     error
	}
	looped := make(chan cronRuns, 1)
	go func() {
		var runs cronRuns
		defer func() { looped <- runs }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			res, err := d.svc.DeliverDue(d.ctx)
			if err != nil {
				runs.err = err
				return
			}
			runs.results = append(runs.results, res)
		}
	}()
	var wg sync.WaitGroup
	answers := make(chan string, events)
	for i := range events {
		wg.Go(func() {
			rec := serveWebhook(d.svc.WebhookHandler(), newRequest(http.MethodPost, body, "pull_request", fmt.Sprintf("push-%d", i)))
			answers <- strings.TrimSpace(rec.Body.String())
		})
	}
	wg.Wait()
	close(stop)
	cron := <-looped
	require.NoError(t, cron.err)
	close(answers)
	for answer := range answers {
		require.Equal(t, "stored", answer)
	}
	cronDelivered := 0
	for _, res := range append(cron.results, d.deliverDue()) {
		d.record(res)
		cronDelivered += res.Delivered
	}

	perID := map[string]int{}
	for _, g := range d.rcv.requests("/superblink") {
		perID[g.messageID()]++
	}
	require.Len(t, perID, events, "every event reached the endpoint")
	for id, n := range perID {
		require.Equal(t, 1, n, "webhook-id %s was sent once", id)
	}
	ingest := d.ingestRuns()
	t.Logf("delivered at ingest %d, by the scheduled runs %d", ingest.delivered, cronDelivered)
	require.Equal(t, events, ingest.runs, "every stored event ran a send at ingest")
	require.Equal(t, events, ingest.delivered+cronDelivered, "the runs at ingest and the scheduled runs delivered each event once between them")
	require.Empty(t, d.store.deliveryRows())
}

func TestAScheduledRunSendsWhatTheWebhookRequestCouldNotDeliver(t *testing.T) {
	t.Parallel()

	t.Run("the endpoint failed", func(t *testing.T) {
		t.Parallel()
		d := newSendingHarness(t)
		sub := d.subscribePRs(d.recordedEndpoint("/superblink"))
		d.advance(time.Second)
		d.rcv.answer("/superblink", func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		})

		require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)), "a failed send does not fail GitHub's delivery: the event is stored")
		require.Len(t, d.rcv.requests("/superblink"), 1)
		d.advance(15*time.Second - time.Millisecond)
		require.Zero(t, d.deliverDue().Claimed, "the retry waits out its 15 seconds")
		d.advance(time.Millisecond)
		res := d.deliverDue()
		require.Equal(t, 1, res.Claimed)
		require.Equal(t, 1, res.Delivered)

		got := d.rcv.requests("/superblink")
		require.Len(t, got, 2)
		want := d.webhookID(sub, d.newestEventID())
		require.Equal(t, want, got[0].messageID())
		require.Equal(t, want, got[1].messageID(), "the retry has the webhook-id of the first attempt")
	})

	for _, tc := range []struct {
		name string
		raw  bool
	}{{"a typed event", false}, {"a raw event", true}} {
		t.Run("no time left, "+tc.name, func(t *testing.T) {
			t.Parallel()
			var mutate []func(*faucet.Deps)
			if tc.raw {
				mutate = append(mutate, withRawStore)
			}
			d := newSendingHarness(t, mutate...)
			// The run at ingest ends 8 seconds after the request arrived, by
			// the real clock. With the service's clock 2 seconds ahead of it,
			// fewer than the 7 seconds that a read or an attempt needs are
			// left when the request arrives.
			d.clock.Set(time.Now().Add(2 * time.Second))
			ep := d.recordedEndpoint("/hook")
			if tc.raw {
				d.subscribeRaw("github.release", ep)
				d.deliverRaw("release", publishedRelease(t))
			} else {
				d.subscribePRs(ep)
				require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)))
			}
			require.Zero(t, d.rcv.total(), "the run at ingest starts nothing it cannot finish")

			res := d.deliverDueWith(context.WithoutCancel(d.ctx))
			require.Equal(t, 1, res.Delivered)
			require.Len(t, d.rcv.requests("/hook"), 1)
		})
	}

	t.Run("the store failed to claim", func(t *testing.T) {
		t.Parallel()
		store := &claimDownStore{}
		store.down.Store(true)
		d := newSendingHarness(t, func(deps *faucet.Deps) { store.Store = deps.Store; deps.Store = store })
		sub := d.subscribePRs(d.recordedEndpoint("/superblink"))
		d.advance(time.Second)

		require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)), "the event is stored, so GitHub gets no failure")
		require.Zero(t, d.rcv.total())
		require.Regexp(t, `\[erro\]\s+the run at ingest failed`, d.logs.String(), "the store failure is logged at Error")

		store.down.Store(false)
		require.Equal(t, 1, d.deliverDue().Delivered)
		got := d.rcv.requests("/superblink")
		require.Len(t, got, 1)
		require.Equal(t, d.webhookID(sub, d.newestEventID()), got[0].messageID())
	})
}

// claimDownStore fails every claim of a delivery while down is set.
type claimDownStore struct {
	faucet.Store
	down atomic.Bool
}

func (s *claimDownStore) ClaimDelivery(ctx context.Context, now time.Time, lease time.Duration, skip []string) (faucet.DeliveryClaim, bool, error) {
	if s.down.Load() {
		return faucet.DeliveryClaim{}, false, errStoreDown
	}
	return s.Store.ClaimDelivery(ctx, now, lease, skip)
}

func TestAWebhookRequestSendsAtMostEightDeliveries(t *testing.T) {
	t.Parallel()

	const subscribers = 10
	// Every endpoint is on the receiver's origin. Under the cap of workers per
	// origin, a worker whose claim passes over the full origin still holds a
	// place among the 8 for a moment, so a busy machine could send 7.
	d := newSendingHarness(t, func(deps *faucet.Deps) { deps.Webhook.MaxWorkersPerOrigin = -1 })
	for i := range subscribers {
		// A run reads one principal's subscriptions for a second at most, so
		// on a busy machine one principal's ten could queue fewer than ten.
		d.as(fmt.Sprintf("subscriber-%d", i))
		d.subscribePRs(d.recordedEndpoint(fmt.Sprintf("/hook-%d", i)))
	}
	d.advance(time.Second)

	require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)))
	require.Equal(t, 8, d.rcv.total(), "the run at ingest sends 8 of the 10 deliveries that the event queued")
	require.Len(t, d.store.deliveryRows(), subscribers-8)

	res := d.deliverDue()
	require.Equal(t, subscribers-8, res.Claimed, "the scheduled run sends the rest")
	require.Equal(t, subscribers-8, res.Delivered)
	for i := range subscribers {
		require.Len(t, d.rcv.requests(fmt.Sprintf("/hook-%d", i)), 1)
	}
}

// Only two requests at a time go to one origin, so while two workers send to
// it the others find nothing to claim. A webhook request still sends every
// delivery that its event queued there, also when the endpoint answers before
// the store finds that nothing else is due.
func TestAWebhookRequestSendsEveryDeliveryOfItsEventToOneOrigin(t *testing.T) {
	t.Parallel()

	const events = 10
	for _, subscribers := range []int{3, 4, 8} {
		t.Run(fmt.Sprintf("%d subscribers", subscribers), func(t *testing.T) {
			t.Parallel()
			store := &slowEmptyClaimStore{}
			d := newSendingHarness(t, func(deps *faucet.Deps) { store.Store = deps.Store; deps.Store = store })
			for i := range subscribers {
				d.as(fmt.Sprintf("subscriber-%d", i))
				d.subscribePRs(d.recordedEndpoint(fmt.Sprintf("/hook-%d", i)))
			}
			d.advance(time.Second)
			body := pushed(t)

			for event := range events {
				require.Equal(t, "stored", d.postEvent("pull_request", fmt.Sprintf("push-%d", event), body))
				require.Empty(t, d.store.deliveryRows(), "event %d: the webhook request sent every delivery that it queued", event)
				require.Equal(t, (event+1)*subscribers, d.rcv.total())
			}
		})
	}
}

// slowEmptyClaimStore answers a claim that finds nothing only once it has
// recorded the result of every delivery that it handed out, as a store that
// takes longer to search than a fast endpoint takes to answer.
type slowEmptyClaimStore struct {
	faucet.Store
	mu   sync.Mutex
	open int
	// idle is closed while no claimed delivery waits for its result.
	idle chan struct{}
}

func (s *slowEmptyClaimStore) ClaimDelivery(ctx context.Context, now time.Time, lease time.Duration, skip []string) (faucet.DeliveryClaim, bool, error) {
	claim, ok, err := s.Store.ClaimDelivery(ctx, now, lease, skip)
	s.mu.Lock()
	if ok {
		if s.open == 0 {
			s.idle = make(chan struct{})
		}
		s.open++
	}
	idle := s.idle
	s.mu.Unlock()
	if err == nil && !ok && idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
		}
	}
	return claim, ok, err
}

func (s *slowEmptyClaimStore) FinishDelivery(ctx context.Context, ref faucet.DeliveryRef, now time.Time, f faucet.Finish) (faucet.FinishResult, error) {
	res, err := s.Store.FinishDelivery(ctx, ref, now, f)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open--; s.open == 0 {
		close(s.idle)
	}
	return res, err
}

func TestAWebhookRequestSendsNothingWhenSendOnIngestIsOff(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	d.allow(releaseRepo, releaseRepoID)
	d.subscribePRs(d.recordedEndpoint("/superblink"))
	d.advance(time.Second)

	require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)))
	require.Zero(t, d.rcv.total(), "without SendOnIngest the event waits for the scheduled run")
	require.Zero(t, d.ingestRuns().runs)
	require.Equal(t, 1, d.deliverDue().Delivered)
	require.Len(t, d.rcv.requests("/superblink"), 1)
}

// A send at ingest takes the oldest due deliveries, so a due retry shows
// whether a request that queued nothing sent anything.
func TestAWebhookRequestThatQueuedNothingSendsNothing(t *testing.T) {
	t.Parallel()

	d := newSendingHarness(t)
	d.subscribePRs(d.recordedEndpoint("/superblink"))
	d.advance(time.Second)
	d.rcv.answer("/superblink", func(n int) int {
		if n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	require.Equal(t, "stored", d.postEvent("pull_request", "update-branch", pushed(t)))
	d.advance(15 * time.Second)

	require.Equal(t, "duplicate", d.postEvent("pull_request", "update-branch", pushed(t)))
	require.Equal(t, "pong", d.postEvent("ping", "ping-1", []byte(`{"zen":"Keep it logically awesome."}`)))
	require.Equal(t, "ignored", d.postEvent("deployment", "ignored-1", []byte(`{}`)))
	require.Equal(t, "stored", d.postEvent("workflow_run", "run-of-another-repository", fixture(t, "workflow_run_completed")), "an event that no subscription wants")
	require.Len(t, d.rcv.requests("/superblink"), 1, "the due retry waits for the scheduled run")
	require.Equal(t, 2, d.ingestRuns().runs, "only the stored events ran a send")
	require.Equal(t, 1, d.ingestRuns().claimed, "and only the first one claimed")

	require.Equal(t, 1, d.deliverDue().Delivered)
	require.Len(t, d.rcv.requests("/superblink"), 2)
}

func TestAWebhookRequestLeavesTheGapsToTheScheduledRun(t *testing.T) {
	t.Parallel()

	d := newSendingHarness(t)
	d.subscribePRs(d.recordedEndpoint("/superblink"))
	d.advance(time.Second)
	d.rcv.answer("/superblink", func(n int) int {
		if n == 1 {
			return http.StatusRequestEntityTooLarge
		}
		return http.StatusOK
	})

	require.Equal(t, "stored", d.postEvent("pull_request", "first-push", pushed(t)))
	require.Equal(t, "stored", d.postEvent("pull_request", "second-push", pushed(t)))
	require.Len(t, d.rcv.requests("/superblink"), 2, "the 413 ended the first delivery, and the second was sent")
	require.Empty(t, d.rcv.envelopesOf("/superblink", "gap"), "the gap that the 413 owes waits for the scheduled run")

	require.Equal(t, 1, d.deliverDue().GapsSent)
	require.Len(t, d.rcv.envelopesOf("/superblink", "gap"), 1)
}
