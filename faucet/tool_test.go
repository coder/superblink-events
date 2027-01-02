package faucet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/sloghuman"
	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
)

const (
	testRepo   = "octo/repo"
	otherRepo  = "octo/other"
	deniedRepo = "octo/private"

	repoID      = 42
	otherRepoID = 43

	testShaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testShaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	testTimeout = 30 * time.Second
)

var allTypes = []string{"ci.check_completed", "ci.run_completed", "pr.closed", "pr.comment_created", "pr.review_submitted"}

type fakeAuthorizer struct {
	mu    sync.Mutex
	repos map[string]int64
	err   error
	calls []string
}

func (a *fakeAuthorizer) RepoID(_ context.Context, p faucet.Principal, repo string) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, p.Login+" "+repo)
	if a.err != nil {
		return 0, a.err
	}
	id, ok := a.repos[repo]
	if !ok {
		return 0, faucet.ErrNoAccess
	}
	return id, nil
}

// RepoIDFresh is RepoID: the fake remembers nothing.
func (a *fakeAuthorizer) RepoIDFresh(ctx context.Context, p faucet.Principal, repo string) (int64, error) {
	return a.RepoID(ctx, p, repo)
}

// RepoByIDFresh lets p read a repository that it can read under some name. A
// call is recorded with the ID that it asked for.
func (a *fakeAuthorizer) RepoByIDFresh(_ context.Context, p faucet.Principal, id int64, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, fmt.Sprintf("%s #%d", p.Login, id))
	if a.err != nil {
		return a.err
	}
	for _, readable := range a.repos {
		if readable == id {
			return nil
		}
	}
	return faucet.ErrNoAccess
}

func (a *fakeAuthorizer) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

func testDeps(store faucet.Store) faucet.Deps {
	return faucet.Deps{
		Store:      store,
		Secret:     []byte(testSecret),
		Authorizer: &fakeAuthorizer{repos: map[string]int64{testRepo: repoID}},
		PrincipalFrom: func(context.Context) (faucet.Principal, error) {
			return faucet.NewPrincipal("octocat", testToken)
		},
		Clock: quartz.NewReal(),
	}
}

type waitHarness struct {
	t       *testing.T
	ctx     context.Context
	store   *fakeStore
	clock   *quartz.Mock
	svc     *faucet.Service
	authz   *fakeAuthorizer
	logs    *bytes.Buffer
	session *mcp.ClientSession
	timers  *quartz.Trap
	deps    faucet.Deps
}

func newWaitHarness(t *testing.T, mutate ...func(*faucet.Deps)) *waitHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)

	clock := quartz.NewMock(t)
	store := &fakeStore{now: func() time.Time { return clock.Now() }}
	authz := &fakeAuthorizer{repos: map[string]int64{testRepo: repoID, otherRepo: otherRepoID}}
	logs := &bytes.Buffer{}

	deps := testDeps(store)
	deps.Authorizer = authz
	deps.Clock = clock
	deps.Logger = slog.Make(sloghuman.Sink(logs)).Leveled(slog.LevelDebug)
	for _, m := range mutate {
		m(&deps)
	}
	svc, err := faucet.New(deps)
	require.NoError(t, err)

	srv := mcp.NewServer(&mcp.Implementation{Name: "faucet-test", Version: "0"}, nil)
	svc.Register(srv)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	timers := clock.Trap().NewTimer()
	t.Cleanup(timers.Close)
	t.Cleanup(cancel)
	t.Cleanup(func() { clock.Advance(time.Hour) })
	return &waitHarness{t: t, ctx: ctx, store: store, clock: clock, svc: svc, authz: authz, logs: logs, session: session, timers: timers, deps: deps}
}

type waitResult struct {
	Events []struct {
		ID         int64           `json:"id"`
		Type       string          `json:"type"`
		RepoID     int64           `json:"repo_id"`
		PRs        []int32         `json:"prs"`
		HeadSHA    string          `json:"head_sha"`
		Data       json.RawMessage `json:"data"`
		ReceivedAt time.Time       `json:"received_at"`
	} `json:"events"`
	Cursor    string `json:"cursor"`
	Truncated bool   `json:"truncated"`
}

// positionsOf are the places of the events on the lines of their
// repositories, which a wait of a repository returns as their ids.
func positionsOf(events ...faucet.Event) []int64 {
	positions := make([]int64, len(events))
	for i, ev := range events {
		positions[i] = int64(ev.RepoPosition)
	}
	return positions
}

// cursorOn is the cursor that stands at ev on the line of its repository.
func cursorOn(ev faucet.Event) string { return fmt.Sprintf("v2.%d", ev.RepoPosition) }

func (r waitResult) ids() []int64 {
	ids := make([]int64, len(r.Events))
	for i, e := range r.Events {
		ids[i] = e.ID
	}
	return ids
}

type callOutcome struct {
	result *mcp.CallToolResult
	err    error
}

func (h *waitHarness) callAsync(ctx context.Context, args map[string]any) <-chan callOutcome {
	out := make(chan callOutcome, 1)
	go func() {
		res, err := h.session.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for_github_events", Arguments: args})
		out <- callOutcome{res, err}
	}()
	return out
}

func (h *waitHarness) await(out <-chan callOutcome) callOutcome {
	h.t.Helper()
	select {
	case o := <-out:
		return o
	case <-h.ctx.Done():
		h.t.Fatal("the tool call did not return")
		return callOutcome{}
	}
}

// failure returns the text of a tool error, or the protocol error text when
// the SDK rejected the call before the handler ran.
func (o callOutcome) failure(t *testing.T) string {
	t.Helper()
	if o.err != nil {
		return o.err.Error()
	}
	require.NotNil(t, o.result)
	require.True(t, o.result.IsError, "expected a tool error")
	require.NotEmpty(t, o.result.Content)
	text, ok := o.result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	return text.Text
}

func (o callOutcome) success(t *testing.T) waitResult {
	t.Helper()
	require.NoError(t, o.err)
	require.NotNil(t, o.result)
	require.False(t, o.result.IsError, "tool error: %v", o.result.Content)
	raw, err := json.Marshal(o.result.StructuredContent)
	require.NoError(t, err)
	var res waitResult
	require.NoError(t, json.Unmarshal(raw, &res))
	return res
}

func (h *waitHarness) call(args map[string]any) callOutcome {
	h.t.Helper()
	return h.await(h.callAsync(h.ctx, args))
}

// step lets the wait loop sleep once: it waits for the loop to arm its timer,
// checks the duration, and advances the clock past it. The loop is blocked
// while the timer call is held, so whileParked runs between two polls.
func (h *waitHarness) step(want time.Duration, whileParked ...func()) {
	h.t.Helper()
	call := h.timers.MustWait(h.ctx)
	got := call.Duration
	for _, f := range whileParked {
		f()
	}
	// Released before the assertion: a loop left parked in the trap would make
	// the session close in cleanup hang instead of failing the test.
	call.MustRelease(h.ctx)
	require.Equal(h.t, want, got)
	h.clock.Advance(want).MustWait(h.ctx)
}

func (h *waitHarness) insert(repo int64, typ, sha string, prs ...int32) faucet.Event {
	h.t.Helper()
	ev := faucet.Event{
		Source:     "github",
		DeliveryID: fmt.Sprintf("delivery-%d", len(h.store.stored())+1),
		Type:       typ,
		RepoID:     repo,
		PRs:        prs,
		HeadSHA:    sha,
		Data:       json.RawMessage(`{"conclusion":"success"}`),
	}
	stored, inserted, err := h.store.InsertEvent(h.ctx, ev)
	require.NoError(h.t, err)
	require.True(h.t, inserted)
	return stored
}

func (h *waitHarness) requireNoLeak(texts ...string) {
	h.t.Helper()
	requireNoToken(h.t, "tool output or logs", append(texts, h.logs.String())...)
}

func args(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

func TestNewRequiresCollaborators(t *testing.T) {
	t.Parallel()

	for name, mutate := range map[string]func(*faucet.Deps){
		"authorizer":     func(d *faucet.Deps) { d.Authorizer = nil },
		"principal from": func(d *faucet.Deps) { d.PrincipalFrom = nil },
		"clock":          func(d *faucet.Deps) { d.Clock = nil },
		"redelivered": func(d *faucet.Deps) {
			d.RecordRepositories, d.GitHubAPIURL = true, "https://api.github.com"
		},
		"github api url": func(d *faucet.Deps) { d.RecordRepositories, d.Redelivered = true, noRedeliveries },
	} {
		deps := testDeps(&fakeStore{})
		mutate(&deps)
		svc, err := faucet.New(deps)
		require.Error(t, err, name)
		require.Nil(t, svc, name)
	}
}

func TestWaitToolIsListed(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	tools, err := h.session.ListTools(h.ctx, nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)

	tool := tools.Tools[0]
	require.Equal(t, "wait_for_github_events", tool.Name)
	require.True(t, tool.Annotations.ReadOnlyHint)
	for _, typ := range allTypes {
		require.Contains(t, tool.Description, typ)
	}
	schema, err := json.Marshal(tool.InputSchema)
	require.NoError(t, err)
	var parsed struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(schema, &parsed))
	require.ElementsMatch(t, []string{"types"}, parsed.Required, "the call names its target with one of repo, owner and all")
	for _, target := range []string{"repo", "owner", "all", "repos"} {
		require.Contains(t, parsed.Properties, target)
	}
}

func TestWaitReturnsEventsForAnAllowedRepo(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	ev := h.insert(repoID, "ci.run_completed", testShaA, 7, 9)
	noPRs := h.insert(repoID, "pr.closed", "")

	res := h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).success(t)
	require.Equal(t, positionsOf(ev, noPRs), res.ids())
	require.Equal(t, cursorOn(noPRs), res.Cursor)

	got := res.Events[0]
	require.Equal(t, "ci.run_completed", got.Type)
	require.EqualValues(t, repoID, got.RepoID)
	require.Equal(t, []int32{7, 9}, got.PRs)
	require.Equal(t, testShaA, got.HeadSHA)
	require.JSONEq(t, `{"conclusion":"success"}`, string(got.Data))
	require.True(t, ev.ReceivedAt.Equal(got.ReceivedAt))

	require.NotNil(t, res.Events[1].PRs, "an event without pull requests carries an empty list, not null")
	require.Empty(t, res.Events[1].PRs)
	require.Equal(t, []string{"octocat " + testRepo}, h.authz.calls)
	h.requireNoLeak()
}

func TestWaitReportsEventsThatAPurgeDeleted(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	var e []faucet.Event
	for range 3 {
		h.clock.Advance(time.Minute).MustWait(h.ctx)
		e = append(e, h.insert(repoID, "ci.run_completed", testShaA, 7))
	}
	h.clock.Advance(time.Minute).MustWait(h.ctx)
	wait := func(cursor string) waitResult {
		return h.call(args("repo", testRepo, "types", allTypes, "cursor", cursor)).success(t)
	}
	require.False(t, wait("v2.0").Truncated, "nothing is purged yet")

	purged, err := h.svc.Purge(h.ctx, e[2].ReceivedAt)
	require.NoError(t, err)
	require.EqualValues(t, 2, purged.Deleted)

	for _, cursor := range []string{"v2.0", cursorOn(e[0])} {
		lost := wait(cursor)
		require.Equal(t, positionsOf(e[2]), lost.ids(), "cursor %s: the event the purge kept is still returned", cursor)
		require.True(t, lost.Truncated, "cursor %s: the purge deleted events after the cursor", cursor)
	}
	atMark := wait(cursorOn(e[1]))
	require.Equal(t, positionsOf(e[2]), atMark.ids())
	require.False(t, atMark.Truncated, "a cursor at the purge mark has missed nothing")
	h.requireNoLeak()
}

func TestWaitAfterAPurgeOfEverythingReportsTheGapOnce(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.insert(repoID, "ci.run_completed", testShaA, 7)
	last := h.insert(repoID, "ci.run_completed", testShaB, 8)
	h.clock.Advance(time.Minute).MustWait(h.ctx)
	_, err := h.svc.Purge(h.ctx, h.clock.Now())
	require.NoError(t, err)

	out := h.callAsync(h.ctx, args("repo", testRepo, "types", allTypes, "cursor", "v2.0", "timeout_s", 2))
	h.step(2 * time.Second)
	first := h.await(out).success(t)
	require.Empty(t, first.Events)
	require.True(t, first.Truncated)
	require.Equal(t, cursorOn(last), first.Cursor, "the cursor moves to the mark, so the gap is reported once")

	out = h.callAsync(h.ctx, args("repo", testRepo, "types", allTypes, "cursor", first.Cursor, "timeout_s", 2))
	h.step(2 * time.Second)
	require.False(t, h.await(out).success(t).Truncated)
}

func TestWaitFiltersEvents(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	e := []faucet.Event{
		h.insert(repoID, "ci.run_completed", testShaA, 7),
		h.insert(repoID, "pr.closed", "", 7),
		h.insert(repoID, "ci.run_completed", testShaB, 9),
		h.insert(repoID, "pr.review_submitted", testShaA, 7, 9),
		h.insert(otherRepoID, "ci.run_completed", testShaA, 7),
	}

	tests := []struct {
		name string
		args map[string]any
		want []faucet.Event
	}{
		{"repo", args("repo", testRepo, "types", allTypes), []faucet.Event{e[0], e[1], e[2], e[3]}},
		{"other repo", args("repo", otherRepo, "types", allTypes), []faucet.Event{e[4]}},
		{"one type", args("repo", testRepo, "types", []string{"pr.closed"}), []faucet.Event{e[1]}},
		{"two types", args("repo", testRepo, "types", []string{"pr.closed", "pr.review_submitted"}), []faucet.Event{e[1], e[3]}},
		{"repeated type", args("repo", testRepo, "types", []string{"pr.closed", "pr.closed"}), []faucet.Event{e[1]}},
		{"sha", args("repo", testRepo, "types", allTypes, "sha", testShaA), []faucet.Event{e[0], e[3]}},
		{"upper case sha", args("repo", testRepo, "types", allTypes, "sha", strings.ToUpper(testShaB)), []faucet.Event{e[2]}},
		{"pr", args("repo", testRepo, "types", allTypes, "pr", 9), []faucet.Event{e[2], e[3]}},
		{"cursor", args("repo", testRepo, "types", allTypes, "cursor", cursorOn(e[1])), []faucet.Event{e[2], e[3]}},
		{"everything", args("repo", testRepo, "types", []string{"ci.run_completed"}, "sha", testShaA, "pr", 7, "cursor", "v2.0"), []faucet.Event{e[0]}},
	}
	for _, tt := range tests {
		if _, ok := tt.args["cursor"]; !ok {
			tt.args["cursor"] = "v2.0"
		}
		res := h.call(tt.args).success(t)
		require.Equal(t, positionsOf(tt.want...), res.ids(), tt.name)
	}
}

func TestWaitAcceptsEveryCatalogTypeAndTheLimits(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	for _, typ := range allTypes {
		h.insert(repoID, typ, "")
	}
	for _, timeout := range []int{1, 50} {
		res := h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0", "timeout_s", timeout)).success(t)
		require.Len(t, res.Events, len(allTypes))
	}
}

func TestWaitCursorOfNothingMatchingIsTheHead(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	head := h.insert(repoID, "pr.closed", "")
	h.insert(otherRepoID, "ci.run_completed", testShaA)

	out := h.callAsync(h.ctx, args("repo", testRepo, "types", []string{"ci.run_completed"}, "cursor", "v2.0", "timeout_s", 2))
	h.step(2 * time.Second)
	res := h.await(out).success(t)
	require.Empty(t, res.Events)
	require.Equal(t, cursorOn(head), res.Cursor, "the cursor is the head of the repository's line, which other repositories' events do not move")
}

func TestWaitStartsAtTheHeadWithoutACursor(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	old := h.insert(repoID, "ci.run_completed", testShaA)
	h.clock.Advance(time.Second).MustWait(h.ctx)

	out := h.callAsync(h.ctx, args("repo", testRepo, "types", allTypes, "timeout_s", 4))
	var fresh faucet.Event
	h.step(2*time.Second, func() { fresh = h.insert(repoID, "ci.run_completed", testShaB) })

	res := h.await(out).success(t)
	require.Equal(t, positionsOf(fresh), res.ids(), "the event from before the call is not returned")
	require.Greater(t, fresh.ID, old.ID)
	require.Equal(t, cursorOn(fresh), res.Cursor)
}

func TestWaitReturnsAnEventThatArrivesWhileWaiting(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	out := h.callAsync(h.ctx, args("repo", testRepo, "types", []string{"ci.run_completed"}, "sha", testShaA, "cursor", "v2.0"))

	h.step(2*time.Second, func() {
		h.insert(repoID, "ci.run_completed", testShaB)
		h.insert(otherRepoID, "ci.run_completed", testShaA)
	})
	var want faucet.Event
	h.step(2*time.Second, func() { want = h.insert(repoID, "ci.run_completed", testShaA) })

	res := h.await(out).success(t)
	require.Equal(t, positionsOf(want), res.ids())
	require.Equal(t, cursorOn(want), res.Cursor)
	require.Len(t, h.store.pollQueries(), 3, "one poll at the start and one every 2 seconds")
}

func TestWaitGivenCursorWinsOverShaLookback(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	first := h.insert(repoID, "ci.run_completed", testShaA)
	second := h.insert(repoID, "ci.run_completed", testShaA)
	h.clock.Advance(time.Hour).MustWait(h.ctx)

	res := h.call(args("repo", testRepo, "types", allTypes, "sha", testShaA, "cursor", cursorOn(first))).success(t)
	require.Equal(t, positionsOf(second), res.ids(), "an hour-old event after the cursor is returned despite the 10 minute lookback")
	require.Empty(t, h.store.lookups(), "a given cursor needs no lookup")
}

func TestWaitShaLooksBackTenMinutes(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.insert(repoID, "ci.run_completed", testShaA)
	h.clock.Advance(6 * time.Minute).MustWait(h.ctx)
	recent := h.insert(repoID, "ci.run_completed", testShaA)
	h.clock.Advance(5 * time.Minute).MustWait(h.ctx)

	res := h.call(args("repo", testRepo, "types", allTypes, "sha", testShaA)).success(t)
	require.Equal(t, positionsOf(recent), res.ids(), "the event from 11 minutes ago is outside the lookback, the one from 5 is inside")

	out := h.callAsync(h.ctx, args("repo", testRepo, "types", allTypes, "timeout_s", 2))
	h.step(2 * time.Second)
	require.Empty(t, h.await(out).success(t).Events, "without a sha there is no lookback")
}

func TestWaitDeadline(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	head := h.insert(repoID, "pr.closed", "")
	h.clock.Advance(time.Second).MustWait(h.ctx)
	h.insert(otherRepoID, "ci.run_completed", testShaA)

	out := h.callAsync(h.ctx, args("repo", testRepo, "types", []string{"ci.run_completed"}, "timeout_s", 5))
	h.step(2 * time.Second)
	h.step(2 * time.Second)
	h.step(time.Second)

	res := h.await(out).success(t)
	require.NotNil(t, res.Events)
	require.Empty(t, res.Events)
	require.Equal(t, cursorOn(head), res.Cursor, "another repository's event does not move the repository's head")

	queries := h.store.pollQueries()
	require.Len(t, queries, 4)
	for _, q := range queries {
		require.Equal(t, head.RepoPosition, q.After, "each poll resumes from the cursor of the one before")
	}
}

func TestWaitTimeout(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		extra   map[string]any
		seconds int
	}{
		"default is 45 seconds": {nil, 45},
		"explicit 1 second":     {args("timeout_s", 1), 1},
		"explicit 50 seconds":   {args("timeout_s", 50), 50},
		"explicit 7 seconds":    {args("timeout_s", 7), 7},
	} {
		h := newWaitHarness(t)
		a := args("repo", testRepo, "types", allTypes, "cursor", "v2.0")
		for k, v := range tt.extra {
			a[k] = v
		}
		out := h.callAsync(h.ctx, a)
		for elapsed := 0; elapsed < tt.seconds; {
			d := min(2, tt.seconds-elapsed)
			h.step(time.Duration(d) * time.Second)
			elapsed += d
		}
		require.Empty(t, h.await(out).success(t).Events, name)
		require.Len(t, h.store.pollQueries(), (tt.seconds+1)/2+1, name)
	}
}

func TestWaitCursorResumesWhereTheLastWaitStopped(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.insert(repoID, "ci.run_completed", testShaA)
	h.clock.Advance(time.Second).MustWait(h.ctx)

	out := h.callAsync(h.ctx, args("repo", testRepo, "types", allTypes, "timeout_s", 1))
	h.step(time.Second)
	idle := h.await(out).success(t)
	require.Empty(t, idle.Events)

	missed := h.insert(repoID, "pr.closed", "")
	res := h.call(args("repo", testRepo, "types", allTypes, "cursor", idle.Cursor)).success(t)
	require.Equal(t, positionsOf(missed), res.ids())
}

func TestWaitStopsWhenTheCallerCancels(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	stops := h.clock.Trap().TimerStop()
	defer stops.Close()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()

	out := h.callAsync(ctx, args("repo", testRepo, "types", allTypes, "timeout_s", 50))
	armed := h.timers.MustWait(h.ctx)
	armed.MustRelease(h.ctx)
	pollsBefore := len(h.store.pollQueries())

	cancel()
	stopped := stops.MustWait(h.ctx)
	stopped.MustRelease(h.ctx)
	require.Error(t, h.await(out).err)

	h.clock.Advance(time.Minute).MustWait(h.ctx)
	require.Len(t, h.store.pollQueries(), pollsBefore, "no poll after the cancel")
	_, pending := h.clock.Peek()
	require.False(t, pending, "no timer left behind")
}

func TestWaitRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	bad := map[string]map[string]any{
		"no repo":             args("types", allTypes),
		"empty repo":          args("repo", "", "types", allTypes),
		"repo without name":   args("repo", "octo", "types", allTypes),
		"repo with extra":     args("repo", "octo/repo/x", "types", allTypes),
		"repo with query":     args("repo", "octo/repo?x=1", "types", allTypes),
		"repo with dots":      args("repo", "octo/..", "types", allTypes),
		"repo with a url":     args("repo", "https://github.com/octo/repo", "types", allTypes),
		"no types":            args("repo", testRepo),
		"empty types":         args("repo", testRepo, "types", []string{}),
		"unknown type":        args("repo", testRepo, "types", []string{"ci.run_completed", "ci.nothing"}),
		"timeout over max":    args("repo", testRepo, "types", allTypes, "timeout_s", 51),
		"timeout zero":        args("repo", testRepo, "types", allTypes, "timeout_s", 0),
		"timeout negative":    args("repo", testRepo, "types", allTypes, "timeout_s", -1),
		"timeout not integer": args("repo", testRepo, "types", allTypes, "timeout_s", "soon"),
		"short sha":           args("repo", testRepo, "types", allTypes, "sha", "abc123"),
		"sha not hex":         args("repo", testRepo, "types", allTypes, "sha", strings.Repeat("z", 40)),
		"negative pr":         args("repo", testRepo, "types", allTypes, "pr", -1),
		"negative cursor":     args("repo", testRepo, "types", allTypes, "cursor", -1),
		"unknown argument":    args("repo", testRepo, "types", allTypes, "repository_id", 42),
	}
	for name, a := range bad {
		msg := h.call(a).failure(t)
		require.NotEmpty(t, msg, name)
	}
	require.Zero(t, h.authz.callCount(), "invalid input must not reach the authorizer")
	require.Empty(t, h.store.pollQueries())
	require.Empty(t, h.store.lookups())

	require.Contains(t, h.call(args("repo", testRepo, "types", []string{"nope"})).failure(t), "ci.run_completed", "the error names the valid types")
	require.Contains(t, h.call(args("repo", testRepo, "types", allTypes, "timeout_s", 51)).failure(t), "50")
}

func TestWaitDeniesWithoutRevealingWhetherARepoExists(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.insert(otherRepoID, "ci.run_completed", testShaA)
	h.authz.repos = map[string]int64{testRepo: repoID}

	exists := h.call(args("repo", otherRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
	missing := h.call(args("repo", "octo/never-heard-of-it", "types", allTypes, "cursor", "v2.0")).failure(t)
	require.Equal(t, exists, missing, "a repo the caller cannot see and one that does not exist look the same")
	require.Contains(t, exists, "not found or not accessible")

	require.Empty(t, h.store.pollQueries(), "a denied call reads no events")
	require.Empty(t, h.store.lookups())
	h.requireNoLeak(exists, missing)
}

func TestWaitDeniedResultHasNoEvents(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.insert(otherRepoID, "ci.run_completed", testShaA)
	h.authz.repos = map[string]int64{}

	out := h.call(args("repo", otherRepo, "types", allTypes, "cursor", "v2.0"))
	require.NotEmpty(t, out.failure(t))
	require.Nil(t, out.result.StructuredContent)
}

func TestWaitDeniesWhenTheAuthorizerFails(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		err  error
		want string
	}{
		"github down":    {xerrors.New("dial tcp 10.1.2.3: connection refused"), "could not verify access"},
		"token rejected": {faucet.ErrInvalidToken, "rejected the token"},
	} {
		h := newWaitHarness(t)
		h.insert(repoID, "ci.run_completed", testShaA)
		h.authz.err = tt.err

		msg := h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
		require.Contains(t, msg, tt.want, name)
		require.NotContains(t, msg, "10.1.2.3", name)
		require.Empty(t, h.store.pollQueries(), name)
	}
}

func TestWaitDeniesAnAuthorizerThatReturnsNoRepoID(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.authz.repos = map[string]int64{testRepo: 0}
	msg := h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
	require.Contains(t, msg, "could not verify access")
	require.Empty(t, h.store.pollQueries())
}

func TestWaitDeniesWithoutAPrincipal(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t, func(d *faucet.Deps) {
		d.PrincipalFrom = func(context.Context) (faucet.Principal, error) {
			return faucet.Principal{}, xerrors.New("no session cookie for u-123")
		}
	})
	msg := h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
	require.Contains(t, msg, "authentication required")
	require.NotContains(t, msg, "u-123")
	require.Zero(t, h.authz.callCount())
	require.Empty(t, h.store.pollQueries())
}

func TestWaitHidesStoreErrors(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	h.store.err = xerrors.New("pq: password authentication failed for user faucet_admin")

	msg := h.call(args("repo", testRepo, "types", allTypes)).failure(t)
	require.Contains(t, msg, "could not read events")
	require.NotContains(t, msg, "faucet_admin")
	require.Contains(t, h.logs.String(), "faucet_admin", "the operator still sees the cause in the log")

	msg = h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
	require.Contains(t, msg, "could not read events")
}

func TestWaitWithTheRealAuthorizer(t *testing.T) {
	t.Parallel()

	stub := newGitHubStub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/repo":
			reply(http.StatusOK, `{"id": 42}`)(w, r)
		case "/repos/octo/hidden":
			reply(http.StatusNotFound, `{"message":"Not Found"}`)(w, r)
		case "/repos/octo/forbidden":
			reply(http.StatusForbidden, `{"message":"Forbidden"}`)(w, r)
		default:
			reply(http.StatusInternalServerError, `{}`)(w, r)
		}
	})
	h := newWaitHarness(t, func(d *faucet.Deps) {
		d.Authorizer = faucet.TokenAuthorizer{BaseURL: stub.URL, Client: stub.Client()}
	})
	ev := h.insert(repoID, "ci.run_completed", testShaA)
	h.insert(otherRepoID, "ci.run_completed", testShaA)

	res := h.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).success(t)
	require.Equal(t, positionsOf(ev), res.ids())
	require.Equal(t, "Bearer "+testToken, <-stub.tokens)

	var denials []string
	for _, repo := range []string{"octo/hidden", "octo/forbidden"} {
		denials = append(denials, h.call(args("repo", repo, "types", allTypes, "cursor", "v2.0")).failure(t))
	}
	require.Equal(t, denials[0], denials[1])
	require.Contains(t, denials[0], "not found or not accessible")
	h.requireNoLeak(denials...)

	msg := h.call(args("repo", "octo/broken", "types", allTypes, "cursor", "v2.0")).failure(t)
	require.Contains(t, msg, "could not verify access")
	h.requireNoLeak(msg)
	require.Len(t, h.store.pollQueries(), 1, "only the allowed call read events")
}

func TestWaitRefusesAShaWhenNoTypeCarriesAHeadCommit(t *testing.T) {
	t.Parallel()
	h := newWaitHarness(t)

	failure := h.call(args("repo", testRepo, "types", []string{"pr.comment_created"}, "sha", testShaA)).failure(t)
	require.Contains(t, failure, "carry no head commit")

	h.insert(repoID, "ci.run_completed", testShaA, 7)
	res := h.call(args("repo", testRepo, "types", []string{"pr.comment_created", "ci.run_completed"}, "sha", testShaA, "cursor", "v2.0", "timeout_s", 1)).success(t)
	require.Len(t, res.Events, 1, "a sha with a type that has a head commit is still a filter")
}

func TestWaitRefusesAPRWhenNoTypeNamesAPullRequest(t *testing.T) {
	t.Parallel()
	h := newWaitHarness(t)

	failure := h.call(args("repo", testRepo, "types", []string{"ci.jobs"}, "pr", 7)).failure(t)
	require.Contains(t, failure, "names no pull request")

	h.insert(repoID, "ci.run_completed", testShaA, 7)
	res := h.call(args("repo", testRepo, "types", []string{"ci.jobs", "ci.run_completed"}, "pr", 7, "cursor", "v2.0", "timeout_s", 1)).success(t)
	require.Len(t, res.Events, 1, "a pr with a type that names pull requests is still a filter")
}

func TestWaitRefusesAWaitBeyondTheLoginsLimitAndAdmitsOneAgainWhenOneEnds(t *testing.T) {
	t.Parallel()
	var login atomic.Value
	login.Store("octocat")
	h := newWaitHarness(t, func(d *faucet.Deps) {
		d.MaxWaitsPerLogin = 2
		d.PrincipalFrom = func(context.Context) (faucet.Principal, error) {
			return faucet.NewPrincipal(login.Load().(string), testToken)
		}
	})
	short := args("repo", testRepo, "types", []string{"ci.run_completed"}, "timeout_s", 1)
	startParked := func() <-chan callOutcome {
		out := h.callAsync(h.ctx, short)
		h.timers.MustWait(h.ctx).MustRelease(h.ctx)
		return out
	}

	open := []<-chan callOutcome{startParked(), startParked()}
	refused := h.call(short).failure(t)
	require.Contains(t, refused, "too many waits")
	h.requireNoLeak(refused)

	login.Store("hubot")
	open = append(open, startParked())

	h.clock.Advance(time.Second).MustWait(h.ctx)
	for _, out := range open {
		h.await(out).success(t)
	}

	login.Store("octocat")
	again := startParked()
	h.clock.Advance(time.Second).MustWait(h.ctx)
	h.await(again).success(t)
}

// An Authorizer that says why it denies a repository, as the one for services
// does for a repository that faucet has not seen yet, reaches the caller with
// its reason. A plain ErrNoAccess still reads as before.
func TestAnAccessDenialThatSaysWhyReachesTheCaller(t *testing.T) {
	t.Parallel()

	why := xerrors.Errorf("Superblink Events has seen no delivery from %s yet: %w", testRepo, faucet.ErrNoAccess)
	wait := newWaitHarness(t)
	wait.authz.err = why
	require.Equal(t, why.Error(), wait.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t))

	events := newEventsHarness(t)
	events.authz.err = why
	rpcErr := events.pollError(pollParams("ci.run_completed", repoArgs(), nil))
	require.EqualValues(t, codeForbidden, rpcErr.Code)
	require.Equal(t, why.Error(), rpcErr.Message)

	plain := newWaitHarness(t)
	plain.authz.err = faucet.ErrNoAccess
	require.Equal(t, faucet.ErrNoAccess.Error(), plain.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t))
}

// logLines returns the lines of logs that hold message, as the human sink
// writes them.
func logLines(logs, message string) []string {
	var lines []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "]  "+message) {
			lines = append(lines, line)
		}
	}
	return lines
}

// A denial is logged at info, as the operator's record of who was refused,
// on one line that carries its reason and no stack. A check that could not
// run is a warning.
func TestAnAccessDenialIsLoggedOnOneLine(t *testing.T) {
	t.Parallel()

	denied := newWaitHarness(t)
	denied.authz.err = xerrors.Errorf("Superblink Events has seen no delivery from %s yet: %w", testRepo, faucet.ErrNoAccess)
	denied.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
	logs := denied.logs.String()
	lines := logLines(logs, "wait denied")
	require.Len(t, lines, 1, logs)
	require.Contains(t, lines[0], "[info]")
	require.Contains(t, lines[0], "Superblink Events has seen no delivery from "+testRepo+" yet")
	require.NotContains(t, logs, ".go:", "the log holds no stack frame")
	require.Equal(t, 1, strings.Count(strings.TrimSpace(logs), "\n")+1, "the denial is the one line logged: %s", logs)

	failing := newWaitHarness(t)
	failing.authz.err = xerrors.New("GitHub took too long")
	failing.call(args("repo", testRepo, "types", allTypes, "cursor", "v2.0")).failure(t)
	lines = logLines(failing.logs.String(), "could not verify access")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "[warn]")
}
