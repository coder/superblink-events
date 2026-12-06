package faucet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
)

// requireEnvelope checks what every control envelope owes the receiver: a
// signature that the subscriber's secret verifies, a per-message webhook-id of
// the form msg_<kind>_<random>, the subscription's ID and the time. It returns
// the members of the body.
func (d *deliverHarness) requireEnvelope(g hookRequest, kind, secret, subscriptionID string) map[string]json.RawMessage {
	d.t.Helper()
	require.True(d.t, g.signatureValid(secret), "the envelope is signed with the subscriber's secret")
	require.Regexp(d.t, regexp.MustCompile(`^msg_`+kind+`_[A-Za-z0-9_-]{22}$`), g.messageID())
	require.Equal(d.t, subscriptionID, g.Header.Get("X-MCP-Subscription-Id"))
	require.Equal(d.t, "application/json", g.Header.Get("Content-Type"))
	require.Equal(d.t, strconv.FormatInt(d.clock.Now().Unix(), 10), g.Header.Get("webhook-timestamp"))
	var members map[string]json.RawMessage
	require.NoError(d.t, json.Unmarshal(g.Body, &members))
	require.JSONEq(d.t, strconv.Quote(kind), string(members["type"]))
	return members
}

func (d *deliverHarness) requireNoCredentialInLogs(ep hookEndpoint) {
	d.t.Helper()
	for _, needle := range []string{ep.secret, ep.secret[len("whsec_"):], d.rcv.url(ep.path)} {
		require.NotContains(d.t, d.logs.String(), needle, "the log holds neither the secret nor the callback URL")
	}
}

// envelopes are the control envelopes of one type that the endpoint at path got.
func (r *hookReceiver) envelopesOf(path, kind string) []hookRequest {
	var out []hookRequest
	for _, g := range r.requests(path) {
		var typed struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(g.Body, &typed) == nil && typed.Type == kind {
			out = append(out, g)
		}
	}
	return out
}

// eventRequests are the requests to path that carry an event, the control
// envelopes left out.
func (r *hookReceiver) eventRequests(path string) []hookRequest {
	var out []hookRequest
	for _, g := range r.requests(path) {
		var typed struct {
			Type *string `json:"type"`
		}
		if json.Unmarshal(g.Body, &typed) != nil || typed.Type == nil {
			out = append(out, g)
		}
	}
	return out
}

// gapCursor is the cursor of a gap envelope, which has a type and a cursor and
// nothing else.
func (d *deliverHarness) gapCursor(g hookRequest, ep hookEndpoint, subscriptionID string) string {
	d.t.Helper()
	members := d.requireEnvelope(g, "gap", ep.secret, subscriptionID)
	require.Len(d.t, members, 2, "a gap body has a type and a cursor and nothing else")
	var cursor string
	require.NoError(d.t, json.Unmarshal(members["cursor"], &cursor))
	return cursor
}

// requireGapOfGiveUp runs once more after a delivery to ep gave up, and checks
// what the subscriber was told: one signed gap envelope with the cursor want by
// the end of that run, or none when want is empty. A further run sends no
// second one.
func (d *deliverHarness) requireGapOfGiveUp(ep hookEndpoint, subscriptionID, want string) {
	d.t.Helper()
	d.deliverDue()
	gaps := d.rcv.envelopesOf(ep.path, "gap")
	if want == "" {
		require.Empty(d.t, gaps, "the subscriber lost no event, so it is owed no gap")
	} else {
		require.Len(d.t, gaps, 1, "the subscriber lost the event, so the run after the give-up has sent it one gap")
		require.Equal(d.t, want, d.gapCursor(gaps[0], ep, subscriptionID))
	}
	d.deliverDue()
	require.Len(d.t, d.rcv.envelopesOf(ep.path, "gap"), len(gaps), "a further run sends no second gap")
}

// purgedBeforeRead subscribes at path, stores two events that a purge deletes
// before any run reads them, and one that survives it. It returns the highest
// purged event and the survivor.
func (d *deliverHarness) purgedBeforeRead(ep hookEndpoint) (sub subscribed, purged, survivor faucet.Event) {
	d.t.Helper()
	sub = d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.newRunEvent()
	purged = d.newRunEvent()
	d.advance(5 * time.Minute)
	survivor = d.newRunEvent()
	res, err := d.store.Purge(d.ctx, d.clock.Now().Add(-time.Minute))
	require.NoError(d.t, err)
	require.EqualValues(d.t, 2, res.Deleted)
	return sub, purged, survivor
}

func TestDeliverDueSendsOneSignedGapEnvelopeThatResumesWithoutLosingEvents(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	sub, purged, survivor := d.purgedBeforeRead(ep)

	res := d.deliverDue()
	require.Equal(t, 1, res.Gaps)
	require.Equal(t, 1, res.GapsSent)
	require.Zero(t, res.GapsFailed)
	require.Equal(t, 1, res.Delivered, "the event that survived the purge is still delivered")

	require.Len(t, d.rcv.requests("/hook"), 2, "one gap envelope and one event")
	gaps := d.rcv.envelopesOf("/hook", "gap")
	require.Len(t, gaps, 1)
	members := d.requireEnvelope(gaps[0], "gap", ep.secret, sub.ID)
	require.Len(t, members, 2, "a gap body has a type and a cursor and nothing else")
	var cursor string
	require.NoError(t, json.Unmarshal(members["cursor"], &cursor))
	require.Equal(t, "v2."+strconv.FormatInt(int64(purged.RepoPosition), 10), cursor, "the cursor is the purge mark of the line, the oldest position that still has events above it")

	resumed := d.poll(pollParams("ci.run_completed", repoArgs(), cursorOf(cursor)))
	require.False(t, resumed.Truncated, "the gap cursor is a position the server can serve from")
	require.Equal(t, []string{survivor.DeliveryID}, resumed.eventIDs(), "resuming from the gap cursor replays every event that survived")

	d.newRunEvent()
	again := d.deliverDue()
	require.Zero(t, again.Gaps)
	require.Equal(t, 1, again.Delivered)
	require.Len(t, d.rcv.requests("/hook"), 3, "a gap is sent once")
	d.requireNoCredentialInLogs(ep)
}

// A subscriber that misses a refresh after a give-up resubscribes from the
// cursor that it persisted last, which is the gap's. The gap names the place
// below the lost event, so the event comes again, under the webhook-id that it
// had, and a poll from the same cursor returns it too.
func TestASubscriberThatResumesFromTheGapOfAGiveUpGetsTheLostEventAgain(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	sub := d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.rcv.answer("/hook", func(n int) int {
		if n == 1 {
			return http.StatusRequestEntityTooLarge
		}
		return http.StatusOK
	})
	lost := d.newRunEvent()
	require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpEndpointPayloadTooLarge: 1}, d.deliverDue().GaveUp)
	refused := d.rcv.requests("/hook")[0]

	d.deliverDue()
	gaps := d.rcv.envelopesOf("/hook", "gap")
	require.Len(t, gaps, 1, "the endpoint refused the event, so the subscriber is owed a gap")
	cursor := d.gapCursor(gaps[0], ep, sub.ID)
	require.Contains(t, logLine(t, d.logs.String(), "the gap envelope was sent"), "lost_through="+strconv.FormatInt(lost.ID, 10), "the log names the newest event that the gap covers")

	polled := d.poll(pollParams("ci.run_completed", repoArgs(), cursorOf(cursor)))
	require.Equal(t, []string{lost.DeliveryID}, polled.eventIDs(), "a poll from the gap's cursor returns the lost event")

	d.advance(11 * time.Minute)
	require.Zero(t, d.deliverDue().Sent, "the subscription lapsed")
	resubscribe := subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret)
	resubscribe.Cursor = cursorOf(cursor)
	d.subscribe(resubscribe)
	res := d.deliverDue()
	require.Equal(t, 1, res.Delivered, "the subscription made again from the gap's cursor gets the lost event")
	again := d.rcv.eventRequests("/hook")
	require.Len(t, again, 2)
	require.Equal(t, refused.messageID(), again[1].messageID(), "the lost event comes under the webhook-id of the attempt that the endpoint refused")
	require.Equal(t, refused.body(t).EventID, again[1].body(t).EventID)
}

func TestDeliverDueCountsAGapEnvelopeThatDidNotArrive(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.rcv.answerEnvelope("/hook", "gap", func() int { return http.StatusInternalServerError })
	d.purgedBeforeRead(ep)

	res := d.deliverDue()
	require.Equal(t, 1, res.Gaps)
	require.Zero(t, res.GapsSent)
	require.Equal(t, 1, res.GapsFailed, "a failed gap envelope is counted")
	require.Equal(t, 1, res.Delivered, "later events keep flowing")
	require.True(t, d.logsContain("http_5xx"), "the log names the category of the failed send")

	d.newRunEvent()
	d.deliverDue()
	require.Len(t, d.rcv.requests("/hook"), 3, "the failed gap envelope waits for the backoff of its first send, and the next event goes out")

	d.advance(gapBackoff[0])
	again := d.deliverDue()
	require.Equal(t, 1, again.GapsFailed, "after the backoff the gap goes again, and its failure is counted again")
	require.Len(t, d.rcv.envelopesOf("/hook", "gap"), 2)
	d.requireNoCredentialInLogs(ep)
}

// cursorBelow is the cursor of the place below ev on the line of its repository.
func cursorBelow(ev faucet.Event) string { return fmt.Sprintf("v2.%d", ev.RepoPosition-1) }

// The endpoint is down when a delivery gives up, and answers the first send of
// the gap with 500 too. The gap stays owed and goes again after its backoff,
// under the webhook-id of its first send, until the endpoint takes it. Until
// then, the cursor of every body stays at the gap's, so no body moves the
// subscriber past the event that it lost.
func TestDeliverDueSendsAGapAgainUntilAnEndpointThatWasDownTakesIt(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	sub := d.subscribeEndpoint(ep)
	d.advance(time.Second)
	var gapTried atomic.Bool
	d.rcv.answer("/hook", func(int) int {
		if gapTried.Load() {
			return http.StatusOK
		}
		return http.StatusInternalServerError
	})
	d.rcv.answerEnvelope("/hook", "gap", func() int {
		if gapTried.Swap(true) {
			return http.StatusOK
		}
		return http.StatusInternalServerError
	})

	lost := d.newRunEvent()
	tally := faucet.DeliverResult{GaveUp: map[faucet.GiveUpReason]int{}}
	for _, wait := range []time.Duration{0, 15 * time.Second, time.Minute, 3 * time.Minute, 6 * time.Minute, 0} {
		d.advance(wait)
		d.subscribeEndpoint(ep)
		res := d.deliverDue()
		tally.GapsFailed += res.GapsFailed
		tally.GapsSent += res.GapsSent
		tally.GaveUp[faucet.GiveUpAttemptsExhausted] += res.GaveUp[faucet.GiveUpAttemptsExhausted]
	}
	require.Equal(t, 1, tally.GaveUp[faucet.GiveUpAttemptsExhausted], "the delivery used all its attempts while the endpoint was down")
	require.Equal(t, 1, tally.GapsFailed, "and the endpoint answered the gap that it owes with 500 too")
	require.Zero(t, tally.GapsSent)
	gaps := d.rcv.envelopesOf("/hook", "gap")
	require.Len(t, gaps, 1)
	require.Equal(t, cursorBelow(lost), d.gapCursor(gaps[0], ep, sub.ID))

	next := d.newRunEvent()
	res := d.deliverDue()
	require.Equal(t, 1, res.Delivered, "the endpoint is back, and the next event reaches it")
	require.Zero(t, res.GapsSent+res.GapsFailed, "the gap waits for the backoff of its first send")
	events := d.rcv.eventRequests("/hook")
	require.Equal(t, cursorBelow(lost), events[len(events)-1].body(t).Cursor, "while the gap is owed, the next event's cursor stays below the lost event")

	d.advance(gapBackoff[0])
	d.subscribeEndpoint(ep)
	res = d.deliverDue()
	require.Equal(t, 1, res.GapsSent, "after the backoff the gap goes again, and the endpoint takes it")
	gaps = d.rcv.envelopesOf("/hook", "gap")
	require.Len(t, gaps, 2)
	require.Equal(t, gaps[0].messageID(), gaps[1].messageID(), "a retry of a gap carries the webhook-id of its first send")
	require.Equal(t, cursorBelow(lost), d.gapCursor(gaps[1], ep, sub.ID))
	require.Contains(t, logLine(t, d.logs.String(), "the gap envelope was not delivered"), "reason=http_5xx")

	d.advance(faucet.DeliveryLease)
	d.subscribeEndpoint(ep)
	require.Zero(t, d.deliverDue().GapsSent, "a gap that the endpoint took is not sent again")
	after := d.newRunEvent()
	d.deliverDue()
	events = d.rcv.eventRequests("/hook")
	require.Equal(t, cursorBelow(after), events[len(events)-1].body(t).Cursor, "once the gap went out, the cursor moves past the lost event")
	require.Equal(t, next.RepoPosition+1, after.RepoPosition)

	d.rcv.answer("/hook", always(http.StatusRequestEntityTooLarge))
	refused := d.newRunEvent()
	d.deliverDue()
	d.deliverDue()
	gaps = d.rcv.envelopesOf("/hook", "gap")
	require.Len(t, gaps, 3, "a later give-up owes a gap of its own")
	require.Equal(t, cursorBelow(refused), d.gapCursor(gaps[2], ep, sub.ID))
	require.NotEqual(t, gaps[0].messageID(), gaps[2].messageID(), "a gap for another loss carries another webhook-id")
	d.requireNoCredentialInLogs(ep)
}

// A gap that the endpoint answers with 2xx, 410 or 413 ends: 2xx took it, a 410
// turns it down on purpose, and a 413 to a body this small never succeeds. It
// is not sent again, and the cursor of the next event moves on.
func TestDeliverDueSendsAGapNoMoreOnceTheEndpointTookOrRefusedIt(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusOK, http.StatusNoContent, http.StatusGone, http.StatusRequestEntityTooLarge} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			d := newDeliverHarness(t)
			ep := d.endpoint("/hook")
			d.rcv.answerEnvelope("/hook", "gap", func() int { return status })
			d.purgedBeforeRead(ep)

			res := d.deliverDue()
			require.Equal(t, 1, res.GapsSent+res.GapsFailed)
			for range 3 {
				d.advance(faucet.DeliveryLease)
				d.subscribeEndpoint(ep)
				again := d.deliverDue()
				require.Zero(t, again.GapsSent+again.GapsFailed, "the gap ended at its first answer")
			}
			require.Len(t, d.rcv.envelopesOf("/hook", "gap"), 1)

			next := d.newRunEvent()
			d.deliverDue()
			events := d.rcv.eventRequests("/hook")
			require.Equal(t, cursorBelow(next), events[len(events)-1].body(t).Cursor, "no gap is owed, so the cursor of the next event passes the purge")
		})
	}
}

// A subscriber whose endpoint never took the gap of a give-up, and whose
// subscription lapses, subscribes again from the cursor of the last body that
// it got. While the gap was owed that cursor stayed below the lost event, so
// the lost event comes again, under the webhook-id that it had.
func TestASubscriberThatLapsesWhileAGapIsOwedGetsTheLostEventAgainFromTheCursorItKept(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.advance(time.Second)
	d.rcv.answer("/hook", func(n int) int {
		if n == 1 {
			return http.StatusRequestEntityTooLarge
		}
		return http.StatusOK
	})
	d.rcv.answerEnvelope("/hook", "gap", func() int { return http.StatusInternalServerError })

	d.newRunEvent()
	require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpEndpointPayloadTooLarge: 1}, d.deliverDue().GaveUp)
	refused := d.rcv.eventRequests("/hook")[0]
	d.newRunEvent()
	require.Equal(t, 1, d.deliverDue().Delivered)
	events := d.rcv.eventRequests("/hook")
	require.Len(t, events, 2)
	kept := events[1].body(t).Cursor
	require.NotEmpty(t, d.rcv.envelopesOf("/hook", "gap"), "the endpoint got the gap and failed it")

	d.advance(11 * time.Minute)
	require.Zero(t, d.deliverDue().Sent, "the subscription lapsed")
	resubscribe := subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret)
	resubscribe.Cursor = cursorOf(kept)
	require.False(t, d.subscribe(resubscribe).Truncated)
	d.deliverDue()
	var again []string
	for _, g := range d.rcv.eventRequests("/hook")[2:] {
		again = append(again, g.messageID())
	}
	require.Contains(t, again, refused.messageID(), "the subscription made again from the kept cursor gets the lost event, under its webhook-id")
}

// A purge gap that the endpoint did not take holds the cursor of every body
// below the purge mark, so a subscriber that lapses and resumes from a body's
// cursor hears of the purge.
func TestAResumeFromABodyCursorReportsAPurgeWhoseGapIsStillOwed(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.rcv.answerEnvelope("/hook", "gap", func() int { return http.StatusInternalServerError })
	d.purgedBeforeRead(ep)

	res := d.deliverDue()
	require.Equal(t, 1, res.GapsFailed)
	require.Equal(t, 1, res.Delivered, "the event that survived the purge is delivered")
	kept := d.rcv.eventRequests("/hook")[0].body(t).Cursor
	require.True(t, d.poll(pollParams("ci.run_completed", repoArgs(), cursorOf(kept))).Truncated, "a poll from the body's cursor reports the purge")

	d.advance(11 * time.Minute)
	resubscribe := subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret)
	resubscribe.Cursor = cursorOf(kept)
	require.True(t, d.subscribe(resubscribe).Truncated, "a subscribe after the lapse from the body's cursor reports the purge")
}

// gapsDown plays an endpoint that never takes a gap: it answers each gap
// envelope with status, or, with a zero status, fails it with err before any
// answer, as a request that times out or a connection that is refused does.
// Every other request goes to the endpoint. It keeps the gaps that it got.
type gapsDown struct {
	status atomic.Int32
	err    error

	mu   sync.Mutex
	gaps []hookRequest
	// end, when set, ends the run during the request of the next gap, which
	// then gets no answer.
	end func()
}

func (g *gapsDown) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	var typed struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &typed) != nil || typed.Type != "gap" {
		out := req.Clone(req.Context())
		out.Body = io.NopCloser(bytes.NewReader(body))
		return http.DefaultTransport.RoundTrip(out)
	}
	g.mu.Lock()
	g.gaps = append(g.gaps, hookRequest{Path: req.URL.Path, Header: req.Header.Clone(), Body: body})
	end := g.end
	g.end = nil
	g.mu.Unlock()
	if end != nil {
		end()
		return nil, req.Context().Err()
	}
	if status := int(g.status.Load()); status != 0 {
		return &http.Response{StatusCode: status, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
	}
	return nil, g.err
}

func (g *gapsDown) sent() []hookRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.gaps)
}

// gapOutages are the ways an endpoint can fail every send of a gap, by the
// reason that the log names.
func gapOutages() map[string]func() *gapsDown {
	return map[string]func() *gapsDown{
		"http_5xx": func() *gapsDown {
			g := &gapsDown{}
			g.status.Store(http.StatusInternalServerError)
			return g
		},
		"timeout": func() *gapsDown { return &gapsDown{err: context.DeadlineExceeded} },
		"connection_refused": func() *gapsDown {
			return &gapsDown{err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
		},
	}
}

// withGapsTo sends the run's requests through down.
func withGapsTo(down *gapsDown) func(*faucet.Deps) {
	return func(deps *faucet.Deps) { deps.Webhook.Client = &http.Client{Transport: down} }
}

// gapBackoff is the wait after each failed send of a gap but the last: the
// backoff of a delivery's attempts.
var gapBackoff = []time.Duration{15 * time.Second, time.Minute, 3 * time.Minute, 6 * time.Minute}

// sepSubscriber renews a subscription as SEP-3415 has a client do it: it keeps
// the cursor that it received last, from a body that its endpoint took or from
// a renewal, and supplies it on every renewal.
type sepSubscriber struct {
	d      *deliverHarness
	params func() *rawParams
	kept   string
}

func (s *sepSubscriber) renew() subscribed {
	s.d.t.Helper()
	params := s.params()
	if s.kept != "" {
		params.Cursor = cursorOf(s.kept)
	}
	res := s.d.subscribe(params)
	s.kept = res.Cursor
	return res
}

// keep takes the cursor of the last body that the endpoint at path got.
func (s *sepSubscriber) keep(path string) {
	s.d.t.Helper()
	events := s.d.rcv.eventRequests(path)
	require.NotEmpty(s.d.t, events)
	s.kept = events[len(events)-1].body(s.d.t).Cursor
}

// gapOwed is a subscription, typed or raw, whose endpoint refused an event
// with 413 and took the next one, so that it is owed a gap, which went out
// once through down by the end of the run after the give-up.
type gapOwed struct {
	d    *deliverHarness
	down *gapsDown
	ep   hookEndpoint
	sub  *sepSubscriber
	id   string
	// refused is the request of the event that the endpoint refused.
	refused hookRequest
	// store stores one more event for the subscription.
	store func()
}

// newTypedGapOwed is a gapOwed of a typed subscription to workflow runs.
func newTypedGapOwed(t *testing.T, down *gapsDown) *gapOwed {
	t.Helper()
	d := newDeliverHarness(t, withGapsTo(down))
	ep := d.endpoint("/hook")
	return oweGap(t, d, ep, down, func() *rawParams { return subscribeTo(ep.args, d.rcv.url(ep.path), ep.secret) }, func() { d.newRunEvent() })
}

// newRawGapOwed is a gapOwed of a raw subscription to pushes.
func newRawGapOwed(t *testing.T, down *gapsDown) *gapOwed {
	t.Helper()
	d := newRawDeliverHarness(t, withGapsTo(down))
	ep := d.endpoint("/hook")
	return oweGap(t, d, ep, down, func() *rawParams { return rawSubscribeTo("github.push", ep.args, d.rcv.url(ep.path), ep.secret) }, func() { d.pushRaw(nil) })
}

// oweGap subscribes at ep with params, and has the endpoint refuse the first
// event that store stores and take the second.
func oweGap(t *testing.T, d *deliverHarness, ep hookEndpoint, down *gapsDown, params func() *rawParams, store func()) *gapOwed {
	t.Helper()
	g := &gapOwed{d: d, down: down, ep: ep, sub: &sepSubscriber{d: d, params: params}, store: store}
	g.id = g.sub.renew().ID
	d.advance(time.Second)
	d.rcv.answer("/hook", func(n int) int {
		if n == 1 {
			return http.StatusRequestEntityTooLarge
		}
		return http.StatusOK
	})
	g.store()
	require.Equal(t, map[faucet.GiveUpReason]int{faucet.GiveUpEndpointPayloadTooLarge: 1}, d.deliverDue().GaveUp)
	g.refused = d.rcv.eventRequests("/hook")[0]
	g.store()
	require.Equal(t, 1, d.deliverDue().Delivered)
	g.sub.keep("/hook")
	require.Len(t, down.sent(), 1, "the run after the give-up sent the gap")
	return g
}

// failSends runs until the gap has gone out n times in all, which down fails:
// each run comes after the longest backoff, and the subscriber renews before
// it, so that each run sends the gap again.
func (g *gapOwed) failSends(n int) {
	g.d.t.Helper()
	for range n {
		if len(g.down.sent()) >= n {
			break
		}
		g.step()
	}
	require.Len(g.d.t, g.down.sent(), n, "the gap went out %d times", n)
}

// step is the next run after the longest backoff, before which the subscriber
// renews. It returns the answer of the renewal.
func (g *gapOwed) step() subscribed {
	g.d.t.Helper()
	g.d.advance(gapBackoff[len(gapBackoff)-1])
	renewed := g.sub.renew()
	g.d.deliverDue()
	return renewed
}

// requireGapSchedule runs the sends of a gap after its first, which down got:
// each one waits the backoff after the send before it, and the subscriber
// renews before every run. It checks that no send comes a second early, and
// that each comes at its time with the webhook-id of the first.
func (g *gapOwed) requireGapSchedule() {
	d, down := g.d, g.down
	d.t.Helper()
	first := len(down.sent()) - 1
	require.GreaterOrEqual(d.t, first, 0, "the gap went out once")
	for i, wait := range gapBackoff {
		d.advance(wait - time.Second)
		g.sub.renew()
		d.deliverDue()
		require.Len(d.t, down.sent(), first+i+1, "send %d of the gap waits %s after send %d", i+2, wait, i+1)
		d.advance(time.Second)
		g.sub.renew()
		d.deliverDue()
		sends := down.sent()
		require.Len(d.t, sends, first+i+2, "send %d of the gap comes %s after send %d", i+2, wait, i+1)
		require.Equal(d.t, wait, sendTime(d.t, sends[first+i+1])-sendTime(d.t, sends[first+i]), "from the webhook-timestamp of the sends")
		require.Equal(d.t, sends[first].messageID(), sends[first+i+1].messageID(), "every send of one gap carries the webhook-id of its first")
	}
}

// sendTime is the webhook-timestamp of a request.
func sendTime(t *testing.T, g hookRequest) time.Duration {
	t.Helper()
	seconds, err := strconv.ParseInt(g.Header.Get("webhook-timestamp"), 10, 64)
	require.NoError(t, err)
	return time.Duration(seconds) * time.Second
}

// requireLapse checks that one subscription lapsed because its endpoint took
// none of the sends of a gap: the runs counted it, and logged a warning.
func (d *deliverHarness) requireLapse(subscriptionID string) {
	d.t.Helper()
	require.Equal(d.t, 1, d.ledger.GapsLapsed, "the runs counted one lapse")
	line := logLine(d.t, d.logs.String(), "took none of the 5 sends of a gap")
	require.Contains(d.t, line, "[warn]")
	require.Contains(d.t, line, "subscription="+subscriptionID)
}

// A gap that its endpoint fails goes again on the backoff of a delivery's
// attempts: 15 seconds, 1, 3 and 6 minutes after the send before it, with one
// webhook-id, however the endpoint fails it.
func TestAGapThatItsEndpointFailsGoesAgainOnTheBackoffOfADeliverysAttempts(t *testing.T) {
	t.Parallel()

	for kind, newGap := range map[string]func(*testing.T, *gapsDown) *gapOwed{"typed": newTypedGapOwed, "raw": newRawGapOwed} {
		for reason, outage := range gapOutages() {
			t.Run(kind+"/"+reason, func(t *testing.T) {
				t.Parallel()
				g := newGap(t, outage())
				require.Contains(t, logLine(t, g.d.logs.String(), "the gap envelope was not delivered"), "reason="+reason)
				g.requireGapSchedule()
				g.d.requireLapse(g.id)
			})
		}
	}
}

// An endpoint that is down when a delivery gives up, and stays down, gets the
// gap that it is owed 5 times. Then the subscription lapses, also though the
// subscriber renews before each run, and the gap goes no more: renewals alone
// keep no gap going. The cursor that the subscriber kept never passed the lost
// event, so its next renewal makes the subscription again from it and gets
// the lost event back, under its webhook-id.
func TestAGapThatItsEndpointNeverTakesGoesFiveTimesAndThenTheSubscriptionLapses(t *testing.T) {
	t.Parallel()

	for reason, outage := range gapOutages() {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			g := newTypedGapOwed(t, outage())
			d := g.d
			g.failSends(faucet.MaxDeliveryAttempts)
			for range 3 {
				require.False(t, g.step().Truncated, "the lost event is still stored")
			}
			require.Len(t, g.down.sent(), faucet.MaxDeliveryAttempts, "renewals keep no gap going after its fifth send")
			d.requireLapse(g.id)
			var again []string
			for _, r := range d.rcv.eventRequests("/hook")[2:] {
				again = append(again, r.messageID())
			}
			require.Contains(t, again, g.refused.messageID(), "the renewal made the subscription again from the cursor that the subscriber kept, so the lost event came again under its webhook-id")
			d.requireNoCredentialInLogs(g.ep)
		})
	}
}

// A send that the end of its run cut short has no result: the gap keeps the
// lease of its claim, and the send counts. When it was the fifth, the first
// claim after the lease lapses the subscription, with no request.
func TestAGapWhoseFifthSendItsRunCutShortLapsesTheSubscriptionWithNoRequest(t *testing.T) {
	t.Parallel()

	g := newTypedGapOwed(t, gapOutages()["http_5xx"]())
	d := g.d
	g.failSends(faucet.MaxDeliveryAttempts - 1)
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	g.down.mu.Lock()
	g.down.end = cancel
	g.down.mu.Unlock()
	d.advance(gapBackoff[len(gapBackoff)-1])
	g.sub.renew()
	res := d.deliverDueWith(ctx)
	require.Len(t, g.down.sent(), faucet.MaxDeliveryAttempts, "the fifth send went out")
	require.Zero(t, res.GapsSent+res.GapsFailed+res.GapsLapsed, "the run does not know whether the endpoint got it")

	d.advance(faucet.DeliveryLease - time.Second)
	g.sub.renew()
	require.Zero(t, d.deliverDue().GapsLapsed, "the claim holds the gap for its lease")
	d.advance(time.Second)
	g.sub.renew()
	d.deliverDue()
	require.Len(t, g.down.sent(), faucet.MaxDeliveryAttempts, "the fifth send counted, so no sixth one goes out")
	d.requireLapse(g.id)
}

// A gap that the endpoint takes, also at its fifth send, ends without a lapse,
// and the next gap that the subscription is owed gets its own 5 sends.
func TestAGapThatTheEndpointTookLeavesTheNextGapItsFiveSends(t *testing.T) {
	t.Parallel()

	down := gapOutages()["http_5xx"]()
	g := newTypedGapOwed(t, down)
	d := g.d
	g.failSends(faucet.MaxDeliveryAttempts - 1)
	down.status.Store(http.StatusOK)
	d.advance(gapBackoff[len(gapBackoff)-1])
	g.sub.renew()
	require.Equal(t, 1, d.deliverDue().GapsSent, "the endpoint took the gap at its fifth send")
	require.False(t, d.logsContain("took none of the 5 sends of a gap"), "a gap that the endpoint took lapses nothing")
	require.Zero(t, d.ledger.GapsLapsed)
	d.newRunEvent()
	require.Equal(t, 1, d.deliverDue().Delivered, "the subscription lives on")
	first := down.sent()[0].messageID()

	down.status.Store(http.StatusInternalServerError)
	var refuseNext atomic.Bool
	refuseNext.Store(true)
	d.rcv.answer("/hook", func(int) int {
		if refuseNext.Swap(false) {
			return http.StatusRequestEntityTooLarge
		}
		return http.StatusOK
	})
	d.newRunEvent()
	require.Equal(t, 1, d.deliverDue().GaveUp[faucet.GiveUpEndpointPayloadTooLarge], "the endpoint refused another event")
	d.deliverDue()
	require.Len(t, down.sent(), faucet.MaxDeliveryAttempts+1, "the next loss owes a gap, which goes out")
	g.failSends(2 * faucet.MaxDeliveryAttempts)
	for range 3 {
		g.step()
	}
	require.Len(t, down.sent(), 2*faucet.MaxDeliveryAttempts, "the next gap got its own 5 sends, and no more")
	require.NotEqual(t, first, down.sent()[faucet.MaxDeliveryAttempts].messageID(), "the next gap carries a webhook-id of its own")
	d.requireLapse(g.id)
}

type rivalStore struct {
	faucet.Store
	t *testing.T
}

func (s rivalStore) EnqueueDeliveries(ctx context.Context, now time.Time, e faucet.Enqueue) (bool, error) {
	s.t.Helper()
	won, err := s.Store.EnqueueDeliveries(ctx, now, faucet.Enqueue{Key: e.Key, ExpectedScannedThrough: e.ExpectedScannedThrough, NewScannedThrough: e.NewScannedThrough, GapThrough: e.GapThrough})
	require.NoError(s.t, err)
	require.True(s.t, won, "the rival run takes the subscription first")
	return s.Store.EnqueueDeliveries(ctx, now, e)
}

func TestDeliverDueSendsNoGapEnvelopeWhenAnotherRunTookTheSubscription(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t, func(deps *faucet.Deps) {
		deps.Store = rivalStore{Store: deps.Store, t: t}
	})
	d.ledgerSkip = true
	d.purgedBeforeRead(d.endpoint("/hook"))

	res := d.deliverDue()
	require.Zero(t, res.Gaps, "the run that lost the enqueue queues no gap: the winner did")
	require.Equal(t, 1, res.GapsSent, "the gap that the winner recorded goes out")
	d.deliverDue()
	require.Len(t, d.rcv.envelopesOf("/hook", "gap"), 1, "one gap sends one envelope, whichever run takes it")
}

const revokedEnvelope = `{"type":"terminated","error":{"code":-32024,"message":"Forbidden","data":{"reason":"Access revoked"}}}`

func (d *deliverHarness) revoke() {
	d.t.Helper()
	d.authz.mu.Lock()
	delete(d.authz.repos, testRepo)
	d.authz.mu.Unlock()
}

func (d *deliverHarness) renewalParams(ep hookEndpoint, secret string) *rawParams {
	return subscribeTo(ep.args, d.rcv.url(ep.path), secret)
}

func TestRenewalAfterRevokedAccessSendsOneSignedTerminatedEnvelopeAndEndsTheSubscription(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	sub := d.subscribeEndpoint(ep)
	other := d.subscribeEndpoint(d.endpoint("/other"))
	require.Len(t, d.rows(), 2)
	d.revoke()
	renewalSecret := newSecret(t, 32)

	rpcErr := d.subscribeError(d.renewalParams(ep, renewalSecret))
	require.EqualValues(t, -32024, rpcErr.Code, "the caller still gets the Forbidden of a denied subscribe")

	requests := d.rcv.requests("/hook")
	require.Len(t, requests, 1)
	d.requireEnvelope(requests[0], "terminated", ep.secret, sub.ID)
	require.JSONEq(t, revokedEnvelope, string(requests[0].Body))
	require.False(t, requests[0].signatureValid(renewalSecret), "the stored secret signs, not the one that the renewal brought")
	require.Equal(t, 1, d.rcv.total(), "the other subscription hears nothing")
	require.Len(t, d.rows(), 1, "the subscription is gone")
	require.Equal(t, other.ID, d.rows()[0].KeyHash.ID())
	require.Equal(t, faucet.Terminations{Sent: 1}, d.svc.Terminations())

	again := d.subscribeError(d.renewalParams(ep, renewalSecret))
	require.EqualValues(t, -32024, again.Code)
	require.Equal(t, 1, d.rcv.total(), "the subscription no longer exists, so a second renewal sends nothing")
	require.Equal(t, faucet.Terminations{Sent: 1}, d.svc.Terminations())
	d.requireNoCredentialInLogs(ep)
}

func TestRenewalThatStillHasAccessSendsNothing(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.subscribeEndpoint(ep)

	require.Zero(t, d.rcv.total())
	require.Len(t, d.rows(), 1)
	require.Zero(t, d.svc.Terminations())
}

func TestDeniedFirstSubscribeSendsNothing(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.revoke()

	require.EqualValues(t, -32024, d.subscribeError(d.renewalParams(ep, ep.secret)).Code)
	require.Zero(t, d.rcv.total(), "there was no subscription to end")
	require.Zero(t, d.svc.Terminations())
}

func TestRenewalThatCouldNotCheckAccessKeepsTheSubscription(t *testing.T) {
	t.Parallel()

	for name, err := range map[string]error{
		"GitHub rejected the token": faucet.ErrInvalidToken,
		"GitHub could not answer":   xerrors.New("GitHub is down"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDeliverHarness(t)
			ep := d.endpoint("/hook")
			d.subscribeEndpoint(ep)
			d.authz.err = err

			d.subscribeError(d.renewalParams(ep, ep.secret))
			require.Zero(t, d.rcv.total(), "only a denial ends a subscription")
			require.Len(t, d.rows(), 1)
		})
	}
}

func TestTerminatedEnvelopeThatDidNotArriveIsCountedAndTheSubscriptionIsStillEnded(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.rcv.answer("/hook", always(http.StatusInternalServerError))
	d.revoke()

	require.EqualValues(t, -32024, d.subscribeError(d.renewalParams(ep, ep.secret)).Code)
	require.Len(t, d.rcv.requests("/hook"), 1, "one attempt")
	require.Equal(t, faucet.Terminations{Failed: 1}, d.svc.Terminations())
	require.Empty(t, d.rows())
	require.True(t, d.logsContain("http_5xx"))

	d.subscribeError(d.renewalParams(ep, ep.secret))
	require.Len(t, d.rcv.requests("/hook"), 1, "a failed envelope is not retried")
	d.requireNoCredentialInLogs(ep)
}

func TestConcurrentRenewalsAfterRevokedAccessSendOneTerminatedEnvelope(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.subscribeEndpoint(ep)
	d.revoke()

	const renewals = 8
	var wg sync.WaitGroup
	errs := make([]error, renewals)
	for i := range renewals {
		wg.Go(func() { _, errs[i] = d.call(methodSubscribe, d.renewalParams(ep, ep.secret)) })
	}
	wg.Wait()

	for _, err := range errs {
		require.Error(t, err)
	}
	require.Len(t, d.rcv.requests("/hook"), 1, "the one renewal whose delete removed the row sent it")
	require.Equal(t, faucet.Terminations{Sent: 1}, d.svc.Terminations())
}

func TestRenewalDuringAGitHubRateLimitKeepsTheSubscriptionAndARealDenialStillEndsIt(t *testing.T) {
	t.Parallel()

	var answer atomic.Pointer[http.HandlerFunc]
	serve := func(status int, body string, headers map[string]string) {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for name, value := range headers {
				w.Header().Set(name, value)
			}
			reply(status, body)(w, r)
		})
		answer.Store(&h)
	}
	stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) { (*answer.Load())(w, r) })
	d := newDeliverHarness(t, func(deps *faucet.Deps) {
		deps.Authorizer = faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}
	})
	ep := d.endpoint("/hook")
	serve(http.StatusOK, `{"id": 42}`, nil)
	d.subscribeEndpoint(ep)

	for name, limited := range map[string]struct {
		status  int
		headers map[string]string
		body    string
	}{
		"primary":                {http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"}, `{"message":"Forbidden"}`},
		"primary, 429":           {http.StatusTooManyRequests, map[string]string{"X-RateLimit-Remaining": "0"}, `{"message":"API rate limit exceeded"}`},
		"secondary, Retry-After": {http.StatusForbidden, map[string]string{"Retry-After": "60"}, `{"message":"Forbidden"}`},
		"secondary, message":     {http.StatusForbidden, nil, `{"message":"You have exceeded a secondary rate limit."}`},
	} {
		serve(limited.status, limited.body, limited.headers)
		rpcErr := d.subscribeError(d.renewalParams(ep, ep.secret))
		require.EqualValues(t, jsonrpc.CodeInternalError, rpcErr.Code, "%s rate limit: a failed check is retryable, not Forbidden", name)
		require.Len(t, d.rows(), 1, "%s rate limit: the subscription stays", name)
		require.Zero(t, d.rcv.total(), "%s rate limit: nothing is sent", name)
	}
	require.Zero(t, d.svc.Terminations())

	serve(http.StatusForbidden, `{"message":"Resource not accessible by integration"}`, map[string]string{"X-RateLimit-Remaining": "4999"})
	require.EqualValues(t, -32024, d.subscribeError(d.renewalParams(ep, ep.secret)).Code)
	require.Len(t, d.rcv.requests("/hook"), 1, "a real denial still ends the subscription, once")
	require.Empty(t, d.rows())
	require.Equal(t, faucet.Terminations{Sent: 1}, d.svc.Terminations())
}

// scriptedStore lets a test act at two points of a DeliverDue run.
type scriptedStore struct {
	faucet.Store
	onExpire  func()
	expireErr error
	clearErr  error
}

func (s *scriptedStore) ExpireDeliveries(ctx context.Context, now time.Time) (int64, error) {
	if s.onExpire != nil {
		s.onExpire()
	}
	if s.expireErr != nil {
		return 0, s.expireErr
	}
	return s.Store.ExpireDeliveries(ctx, now)
}

func (s *scriptedStore) ClearExpiredPreviousSecrets(ctx context.Context, now time.Time) (int64, error) {
	if s.clearErr != nil {
		return 0, s.clearErr
	}
	return s.Store.ClearExpiredPreviousSecrets(ctx, now)
}

// gappedThenBusy is a subscription that a purge overtook, at slow, and after it
// a subscription of the other repository at fast, which has a new event. The
// run reads the one furthest behind first.
func (d *deliverHarness) gappedThenBusy(slow hookEndpoint) hookEndpoint {
	d.t.Helper()
	d.purgedBeforeRead(slow)
	fast := hookEndpoint{path: "/fast", secret: newSecret(d.t, 32), args: args("repo", otherRepo)}
	d.subscribeEndpoint(fast)
	d.insert(otherRepoID, "ci.run_completed", "")
	return fast
}

func TestDeliverDueGapEndpointThatStallsDoesNotDelayQueueingOrSendingOtherSubscriptions(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	slow := d.endpoint("/slow")
	started, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	d.rcv.answerEnvelope("/slow", "gap", func() int {
		started <- struct{}{}
		<-release
		return http.StatusOK
	})
	fast := d.gappedThenBusy(slow)

	type outcome struct {
		res faucet.DeliverResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := d.svc.DeliverDue(d.ctx)
		done <- outcome{res, err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the gap envelope was never sent")
	}
	require.Eventually(t, func() bool { return len(d.rcv.requests(fast.path)) == 1 }, 5*time.Second, 10*time.Millisecond,
		"while the gap endpoint stalls, another subscription's new event is queued and sent")

	once.Do(func() { close(release) })
	got := <-done
	require.NoError(t, got.err)
	d.record(got.res)
	require.Equal(t, 1, got.res.Gaps)
	require.Equal(t, 1, got.res.GapsSent)
	require.Equal(t, 2, got.res.Delivered, "the survivor of the gapped subscription and the new event of the other")
}

func TestDeliverDueKeepsAGapThatItDidNotSendForTheNextRun(t *testing.T) {
	t.Parallel()

	requireSentOnce := func(t *testing.T, d *deliverHarness) {
		t.Helper()
		next := d.deliverDueWith(context.Background())
		require.Equal(t, 1, next.GapsSent, "the next run sends the gap that the first one queued")
		require.Zero(t, d.deliverDueWith(context.Background()).GapsSent)
		require.Len(t, d.rcv.envelopesOf("/hook", "gap"), 1, "and it sends it once")
	}

	t.Run("the run ended before the send phase", func(t *testing.T) {
		t.Parallel()
		var d *deliverHarness
		d = newDeliverHarness(t, func(deps *faucet.Deps) {
			deps.Store = &scriptedStore{Store: deps.Store, onExpire: func() { d.advance(16 * time.Second) }}
		})
		d.clock.Set(time.Now()).MustWait(d.ctx)
		d.purgedBeforeRead(d.endpoint("/hook"))

		short, cancel := context.WithDeadline(context.Background(), d.clock.Now().Add(25*time.Second))
		defer cancel()
		res := d.deliverDueWith(short)
		require.Equal(t, 1, res.Gaps)
		require.Zero(t, res.GapsSent+res.GapsFailed, "the run had no time to send it")
		require.True(t, res.Incomplete)
		require.Zero(t, d.rcv.total())
		requireSentOnce(t, d)
	})

	t.Run("the run failed after queueing it", func(t *testing.T) {
		t.Parallel()
		store := &scriptedStore{}
		d := newDeliverHarness(t, func(deps *faucet.Deps) {
			store.Store = deps.Store
			deps.Store = store
		})
		d.ledgerSkip = true
		d.gappedThenBusy(d.endpoint("/hook"))

		store.expireErr = xerrors.New("database is down")
		res, err := d.svc.DeliverDue(d.ctx)
		store.expireErr = nil
		require.Error(t, err)
		require.Equal(t, 1, res.Gaps)
		require.Zero(t, d.rcv.total())
		requireSentOnce(t, d)
	})
}

func TestDeliverDueLeavesAGapOwedWhenTheRunEndsDuringItsRequest(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook")
	d.purgedBeforeRead(ep)
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	d.rcv.answerEnvelope("/hook", "gap", func() int {
		cancel()
		time.Sleep(50 * time.Millisecond)
		return http.StatusOK
	})

	res := d.deliverDueWith(ctx)
	require.Equal(t, 1, res.Gaps)
	require.Zero(t, res.GapsSent+res.GapsFailed, "the run does not know whether the endpoint got the envelope, so it counts neither")
	require.True(t, res.Incomplete)

	d.advance(faucet.DeliveryLease)
	next := d.deliverDueWith(context.Background())
	require.Equal(t, 1, next.GapsSent, "the next run sends the gap again after the lease")
	require.Len(t, d.rcv.envelopesOf("/hook", "gap"), 2)
}

func TestDeliverDueSendsAGapToTheSubscriptionAsItIsWhenTheEnvelopeGoesOut(t *testing.T) {
	t.Parallel()

	t.Run("a subscription that ended after the gap was queued gets nothing", func(t *testing.T) {
		t.Parallel()
		var (
			d    *deliverHarness
			ep   hookEndpoint
			once sync.Once
		)
		d = newDeliverHarness(t, func(deps *faucet.Deps) {
			deps.Store = &scriptedStore{Store: deps.Store, onExpire: func() {
				once.Do(func() { require.Nil(t, d.unsubscribe(ep.args, d.rcv.url(ep.path))) })
			}}
		})
		d.ledgerSkip = true
		ep = d.endpoint("/hook")
		d.purgedBeforeRead(ep)

		res := d.deliverDue()
		require.Equal(t, 1, res.Gaps, "the run queued the gap")
		require.Zero(t, res.GapsSent+res.GapsFailed)
		require.Zero(t, d.rcv.total(), "the subscription is gone, so nothing goes to its endpoint")
	})

	t.Run("a secret that rotated after the gap was queued signs it", func(t *testing.T) {
		t.Parallel()
		var (
			d       *deliverHarness
			ep      hookEndpoint
			rotated string
			once    sync.Once
		)
		d = newDeliverHarness(t, func(deps *faucet.Deps) {
			deps.Store = &scriptedStore{Store: deps.Store, onExpire: func() {
				once.Do(func() { rotated = d.rotate(ep, newSecret(t, 32)).secret })
			}}
		})
		ep = d.endpoint("/hook")
		sub, _, _ := d.purgedBeforeRead(ep)

		require.Equal(t, 1, d.deliverDue().GapsSent)
		gaps := d.rcv.envelopesOf("/hook", "gap")
		require.Len(t, gaps, 1)
		d.requireEnvelope(gaps[0], "gap", rotated, sub.ID)
	})
}

func TestDeliverDueSendsGapsAndDeliveriesWhenTheSweepOfPreviousSecretsFails(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t, func(deps *faucet.Deps) {
		deps.Store = &scriptedStore{Store: deps.Store, clearErr: xerrors.New("database is busy")}
	})
	d.purgedBeforeRead(d.endpoint("/hook"))

	res := d.deliverDue()
	require.Equal(t, 1, res.GapsSent, "a failed sweep does not keep the gap envelope from going out")
	require.Equal(t, 1, res.Delivered, "or the delivery")
	require.True(t, d.logsContain("clear expired previous secrets"))
}

func TestDeliverDueSendsNoGapToASubscriptionWhoseRepositoryLostNoEvents(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	quiet := d.endpoint("/quiet")
	d.subscribeEndpoint(quiet)
	d.advance(time.Second)
	d.insert(otherRepoID, "ci.run_completed", "")
	d.insert(otherRepoID, "ci.run_completed", "")
	d.advance(5 * time.Minute)
	d.insert(otherRepoID, "ci.run_completed", "")
	res, err := d.store.Purge(d.ctx, d.clock.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 2, res.Deleted, "the purge deleted events of another repository only")

	got := d.deliverDue()
	require.Zero(t, got.Gaps, "no event of the subscription's repository was lost")
	require.Zero(t, d.rcv.total())

	lossy := d.endpoint("/lossy")
	d.subscribeEndpoint(lossy)
	d.advance(time.Second)
	d.newRunEvent()
	d.advance(5 * time.Minute)
	d.insert(otherRepoID, "ci.run_completed", "")
	_, err = d.store.Purge(d.ctx, d.clock.Now().Add(-time.Minute))
	require.NoError(t, err)
	d.advance(time.Second)
	d.insert(otherRepoID, "ci.run_completed", "")
	_, err = d.store.Purge(d.ctx, d.clock.Now().Add(-time.Second))
	require.NoError(t, err)

	got = d.deliverDue()
	require.Equal(t, 1, got.Gaps, "the subscription that lost an event gets its gap, also after a second purge")
	require.Len(t, d.rcv.requests("/lossy"), 1)
	require.Empty(t, d.rcv.requests("/quiet"), "the quiet subscription still hears nothing")
}
