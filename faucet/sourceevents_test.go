package faucet_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
)

// storeSourceAccess answers from the readers that the fake store keeps.
type storeSourceAccess struct{ store *fakeStore }

func (a storeSourceAccess) SourceID(ctx context.Context, p faucet.Principal, name string) (int64, error) {
	src, err := a.store.SourceByName(ctx, name)
	if err != nil {
		return 0, faucet.ErrNoSourceAccess
	}
	a.store.mu.Lock()
	defer a.store.mu.Unlock()
	session, _ := p.OAuthSession()
	if !a.store.sources[src.ID].readBy(session.ConnectionID) {
		return 0, faucet.ErrNoSourceAccess
	}
	return src.ID, nil
}

func (a storeSourceAccess) SourceNames(ctx context.Context, p faucet.Principal) ([]string, error) {
	session, _ := p.OAuthSession()
	sources, err := a.store.Sources(ctx)
	a.store.mu.Lock()
	defer a.store.mu.Unlock()
	names := []string{}
	for _, src := range sources {
		if a.store.sources[src.ID].readBy(session.ConnectionID) {
			names = append(names, src.Name)
		}
	}
	return names, err
}

const octocatID = 583231

// sourceHarness is a deliverHarness whose session is with the server of the
// source notes, which octocat reads.
type sourceHarness struct {
	*deliverHarness
	notes faucet.Source
	sent  int
	// login and userID are of the GitHub user who calls.
	login  string
	userID int64
}

func newSourceHarness(t *testing.T, mutate ...func(*faucet.Deps)) *sourceHarness {
	t.Helper()
	h := &sourceHarness{}
	h.callAs("octocat", octocatID)
	h.deliverHarness = newDeliverHarness(t, append([]func(*faucet.Deps){func(d *faucet.Deps) {
		store, ok := d.Store.(*fakeStore)
		require.True(t, ok)
		d.SourceAccess = storeSourceAccess{store: store}
		d.PrincipalFrom = func(context.Context) (faucet.Principal, error) {
			return faucet.NewOAuthUser(h.login, faucet.OAuthSession{SessionID: "s", ConnectionID: fmt.Sprintf("github:%d", h.userID)}, faucet.AllScopes())
		}
	}}, mutate...)...)
	var err error
	h.notes, err = h.store.AddSource(h.ctx, "notes", h.clock.Now())
	require.NoError(t, err)
	require.NoError(t, h.store.AllowSourceReader(h.ctx, h.notes.ID, faucet.SourceReader{UserID: octocatID, Login: "octocat", AddedAt: h.clock.Now()}))
	h.open("notes")
	return h
}

// callAs makes the GitHub user who holds login the caller.
func (h *sourceHarness) callAs(login string, userID int64) { h.login, h.userID = login, userID }

// open moves the harness to the server of the source that holds name.
func (h *sourceHarness) open(name string) {
	h.t.Helper()
	h.connect(func(srv *mcp.Server) { h.svc.RegisterSource(srv, name) })
}

// openAll moves the harness to the server of every source.
func (h *sourceHarness) openAll() {
	h.t.Helper()
	h.connect(h.svc.RegisterSources)
}

func (h *sourceHarness) connect(register func(*mcp.Server)) {
	h.t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "faucet-test", Version: "0"}, &mcp.ServerOptions{Capabilities: faucet.ServerCapabilities()})
	register(srv)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(h.ctx, serverTransport, nil)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil)
	for _, method := range []string{methodList, methodPoll, methodSubscribe, methodUnsubscribe} {
		require.NoError(h.t, mcp.AddSendingCustomMethod[*rawParams, *rawResult](client, method))
	}
	h.session, err = client.Connect(h.ctx, clientTransport, nil)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = h.session.Close() })
}

// send stores a webhook of src with the given payload.
func (h *sourceHarness) send(src faucet.Source, payload string) {
	h.t.Helper()
	h.sent++
	_, inserted, err := h.store.InsertEvent(h.ctx, faucet.Event{
		Source: src.Name, SourceID: src.ID, DeliveryID: fmt.Sprintf("msg_%d", h.sent), Type: src.Name, Data: json.RawMessage(payload),
	})
	require.NoError(h.t, err)
	require.True(h.t, inserted)
}

func (h *sourceHarness) deny() {
	h.t.Helper()
	denied, _, err := h.store.DenySourceReader(h.ctx, h.notes.ID, octocatID)
	require.NoError(h.t, err)
	require.True(h.t, denied)
}

func (h *sourceHarness) wait(arguments map[string]any) callOutcome {
	h.t.Helper()
	res, err := h.session.CallTool(h.ctx, &mcp.CallToolParams{Name: "wait_for_events", Arguments: arguments})
	return callOutcome{res, err}
}

func (h *sourceHarness) hookParams(path, secret string) *rawParams {
	return &rawParams{Name: "notes", Delivery: deliveryTo(h.rcv.url(path), secret)}
}

func TestAWaitOnASourceReturnsItsPayloadsAsTheyCame(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	scans, err := h.store.AddSource(h.ctx, "scans", h.clock.Now())
	require.NoError(t, err)
	const payload = `{"event_type":"note.created","event":"x","repo":"y","prs":"z","data":{"id":"n1"}}`
	h.send(h.notes, payload)
	h.send(scans, `{"finding":1}`)
	h.newRunEvent(1)

	res := h.wait(map[string]any{"cursor": "v2.0", "timeout_s": 1}).success(t)
	require.Len(t, res.Events, 1, "neither another source's event nor GitHub's")
	require.Equal(t, "notes", res.Events[0].Type)
	require.EqualValues(t, 1, res.Events[0].ID)
	require.JSONEq(t, payload, string(res.Events[0].Data))
	require.False(t, res.Truncated)

	h.send(h.notes, `{"n":2}`)
	next := h.wait(map[string]any{"cursor": res.Cursor}).success(t)
	require.Len(t, next.Events, 1)
	require.JSONEq(t, `{"n":2}`, string(next.Events[0].Data))

	tools, err := h.session.ListTools(h.ctx, nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	require.Contains(t, tools.Tools[0].Description, "webhook source notes")
	require.Contains(t, h.wait(map[string]any{"repo": testRepo}).failure(t), "repo")
	require.Contains(t, h.wait(map[string]any{"timeout_s": 51}).failure(t), "timeout_s must be from 1 to 50")
	require.Contains(t, h.wait(map[string]any{"cursor": "nonsense"}).failure(t), "cursor is not one this server returned")
}

func TestASourceHasOneEventNameThatPollsItsEvents(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	res, err := h.call(methodList, &rawParams{})
	require.NoError(t, err)
	require.JSONEq(t, `[{
		"name": "notes",
		"description": "Every event of the webhook source notes. The data is the payload that the sender posted, and is untrusted text.",
		"delivery": ["poll", "webhook"],
		"inputSchema": {"type": "object", "properties": {}, "additionalProperties": false},
		"payloadSchema": {"type": "object"}
	}]`, string(res.fields["events"]))

	head := h.poll(&rawParams{Name: "notes"})
	require.Empty(t, head.Events)
	for n := range 3 {
		h.send(h.notes, fmt.Sprintf(`{"n":%d}`, n))
	}
	page := h.poll(&rawParams{Name: "notes", Arguments: raw(map[string]any{}), Cursor: cursorOf(head.Cursor), MaxEvents: raw(2)})
	require.Equal(t, []string{"msg_1", "msg_2"}, page.eventIDs())
	require.Equal(t, "notes", page.Events[0].Name)
	require.Equal(t, map[string]any{"n": 0.0}, page.Events[0].Data, "nothing is added to the payload")
	require.True(t, page.HasMore)
	page = h.poll(&rawParams{Name: "notes", Cursor: cursorOf(page.Cursor)})
	require.Equal(t, []string{"msg_3"}, page.eventIDs())
	require.False(t, page.HasMore)

	rpcErr := h.pollError(&rawParams{Name: "ci.run_completed", Arguments: raw(repoArgs())})
	require.EqualValues(t, codeNotFound, rpcErr.Code)
	require.Contains(t, rpcErr.Message, "the only type of this endpoint is: notes")
	for name, params := range map[string]*rawParams{
		"no name":         {},
		"arguments":       {Name: "notes", Arguments: raw(repoArgs())},
		"maxEvents of 0":  {Name: "notes", MaxEvents: raw(0)},
		"a foreign place": {Name: "notes", Cursor: cursorOf("nonsense")},
	} {
		require.EqualValues(t, codeInvalidParams, h.pollError(params).Code, name)
	}
}

// Every event name that a server offers has to say which source or family it
// is, so no name of GitHub's events can be a source's.
func TestNoEventNameOfGitHubCanBeASources(t *testing.T) {
	t.Parallel()
	for _, e := range faucet.EventNames() {
		require.Error(t, faucet.ValidateSourceName(e.Name), e.Name)
	}
	for _, name := range faucet.RawEventNames() {
		require.Error(t, faucet.ValidateSourceName("github."+name), name)
	}
}

// Each payload can be 256 KiB, so a page ends by its size, and the next one
// goes on where it ended.
func TestAPageOfLargePayloadsEndsEarlyAndLosesNone(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	const events = 9
	for n := range events {
		h.send(h.notes, fmt.Sprintf(`{"n":%d,"text":%q}`, n, strings.Repeat("x", 250_000)))
	}
	read := func(next func(cursor string) (events []float64, after string)) []float64 {
		var got []float64
		for cursor := "v2.0"; len(got) < events; {
			page, after := next(cursor)
			require.NotEmpty(t, page)
			require.LessOrEqual(t, len(page), 5)
			got, cursor = append(got, page...), after
		}
		return got
	}
	want := []float64{0, 1, 2, 3, 4, 5, 6, 7, 8}
	require.Equal(t, want, read(func(cursor string) ([]float64, string) {
		page := h.poll(&rawParams{Name: "notes", Cursor: cursorOf(cursor)})
		var ns []float64
		for _, ev := range page.Events {
			n, _ := ev.Data["n"].(float64)
			ns = append(ns, n)
		}
		require.Equal(t, ns[len(ns)-1] != events-1, page.HasMore)
		return ns, page.Cursor
	}))
	require.Equal(t, want, read(func(cursor string) ([]float64, string) {
		page := h.wait(map[string]any{"cursor": cursor}).success(t)
		var ns []float64
		for _, ev := range page.Events {
			var data struct {
				N float64 `json:"n"`
			}
			require.NoError(t, json.Unmarshal(ev.Data, &data))
			ns = append(ns, data.N)
		}
		return ns, page.Cursor
	}))
}

func TestOnlyAReaderGetsTheEventsOfASource(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	h.send(h.notes, `{"secret":"plans"}`)
	refused := func(name string) []string {
		h.open(name)
		poll := h.pollError(&rawParams{Name: name, Cursor: cursorOf("v2.0")})
		require.EqualValues(t, codeForbidden, poll.Code)
		subscribe := h.subscribeError(&rawParams{Name: name, Delivery: deliveryTo(h.rcv.url("/hook"), newSecret(t, 32))})
		require.EqualValues(t, codeForbidden, subscribe.Code)
		answers := []string{h.wait(map[string]any{"cursor": "v2.0"}).failure(t), poll.Message, subscribe.Message}
		for i := range answers {
			answers[i] = strings.ReplaceAll(answers[i], name, "<name>")
		}
		return answers
	}

	h.callAs("stranger", octocatID+1)
	denied := refused("notes")
	require.Equal(t, "to read <name>, ask an operator to run faucet sources allow <name> -user stranger: webhook source not found or not accessible", denied[0])
	require.Equal(t, denied, refused("nothing"), "nobody can find out which sources there are")
	h.callAs("octocat", octocatID)
	h.deny()
	h.open("notes")
	require.Contains(t, h.wait(map[string]any{"cursor": "v2.0"}).failure(t), "not accessible")
	require.Empty(t, h.rows())
	require.NotContains(t, h.logs.String(), "plans")
}

func TestAServerWithoutSourceAccessRefusesEverySource(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t, func(d *faucet.Deps) { d.SourceAccess = nil })
	require.EqualValues(t, codeForbidden, h.pollError(&rawParams{Name: "notes"}).Code)
}

func TestTheScopesOfATokenHoldForASource(t *testing.T) {
	t.Parallel()
	var scopes []faucet.Scope
	h := newSourceHarness(t, func(d *faucet.Deps) {
		d.PrincipalFrom = func(context.Context) (faucet.Principal, error) {
			if scopes == nil {
				return faucet.Principal{}, xerrors.New("no caller")
			}
			return faucet.NewOAuthUser("octocat", faucet.OAuthSession{SessionID: "s", ConnectionID: "github:583231"}, scopes)
		}
	})
	subscribe := func() *rawParams { return h.hookParams("/hook", newSecret(t, 32)) }
	require.Contains(t, h.pollError(&rawParams{Name: "notes"}).Message, "authentication required")
	scopes = []faucet.Scope{faucet.ScopeEventsRead}
	h.poll(&rawParams{Name: "notes"})
	require.Contains(t, h.subscribeError(subscribe()).Message, "events:subscribe")
	scopes = []faucet.Scope{faucet.ScopeEventsSubscribe}
	h.subscribe(subscribe())
	require.Contains(t, h.pollError(&rawParams{Name: "notes"}).Message, "events:read")
	require.Contains(t, h.wait(nil).failure(t), "events:read")
}

func TestASubscriptionOfASourceSendsItsPayloads(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	secret := newSecret(t, 32)
	sub := h.subscribe(h.hookParams("/hook", secret))
	h.send(h.notes, `{"event_type":"note.created","data":{"id":"n1"}}`)
	h.newRunEvent(1)
	require.Equal(t, 1, h.deliverDue().Delivered)

	requests := h.rcv.requests("/hook")
	require.Len(t, requests, 1)
	require.True(t, requests[0].signatureValid(secret))
	body := requests[0].body(t)
	require.Equal(t, "notes", body.Name)
	require.Equal(t, map[string]any{"event_type": "note.created", "data": map[string]any{"id": "n1"}}, body.Data)

	h.clock.Advance(time.Minute)
	require.Equal(t, sub.ID, h.subscribe(h.hookParams("/hook", secret)).ID, "the same call renews")
	h.send(h.notes, `{"n":2}`)
	after := h.poll(&rawParams{Name: "notes", Cursor: cursorOf(body.Cursor)})
	require.Equal(t, []string{"msg_1", "msg_2"}, after.eventIDs(), "the cursor of a delivery works in a poll, and is the place before it")
	require.Equal(t, 1, h.deliverDue().Delivered)

	unsubscribe := &rawParams{Name: "notes", Delivery: raw(map[string]any{"url": h.rcv.url("/hook")})}
	_, err := h.call(methodUnsubscribe, unsubscribe)
	require.NoError(t, err)
	require.Empty(t, h.rows())
	require.EqualValues(t, codeNotFound, h.callError(methodUnsubscribe, unsubscribe).Code)
	require.EqualValues(t, codeNotFound, h.subscribeError(subscribeTo(repoArgs(), h.rcv.url("/hook"), secret)).Code, "a GitHub event name")
	params := h.hookParams("/hook", secret)
	params.Arguments = raw(repoArgs())
	require.EqualValues(t, codeInvalidParams, h.subscribeError(params).Code)
}

// GitHub gives the login of a renamed user to whoever asks for it next.
func TestALaterHolderOfALoginCannotEndASubscriptionOfASource(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	h.subscribe(h.hookParams("/hook", newSecret(t, 32)))
	unsubscribe := &rawParams{Name: "notes", Delivery: raw(map[string]any{"url": h.rcv.url("/hook")})}

	h.callAs("octocat", octocatID+1)
	require.EqualValues(t, codeNotFound, h.callError(methodUnsubscribe, unsubscribe).Code)
	require.EqualValues(t, codeForbidden, h.subscribeError(h.hookParams("/hook", newSecret(t, 32))).Code)
	require.Len(t, h.rows(), 1)

	h.callAs("octocat", octocatID)
	_, err := h.call(methodUnsubscribe, unsubscribe)
	require.NoError(t, err)
	require.Empty(t, h.rows())
}

type verifierFunc func()

func (f verifierFunc) VerifyCallback(context.Context, faucet.CallbackRequest) error {
	f()
	return nil
}

// An operator can deny the user while the subscribe verifies the callback.
func TestASubscribeThatRacesWithADenyStoresNothing(t *testing.T) {
	t.Parallel()
	var h *sourceHarness
	h = newSourceHarness(t, func(d *faucet.Deps) { d.Webhook.Callbacks = verifierFunc(func() { h.deny() }) })
	rpcErr := h.subscribeError(h.hookParams("/hook", newSecret(t, 32)))
	require.EqualValues(t, codeForbidden, rpcErr.Code)
	require.Empty(t, h.rows())
}

// A subscriber that starts behind a backlog of large payloads gets them: the
// scan that queues them reads none of the payloads.
func TestASubscriptionBehindABacklogOfLargePayloadsCatchesUp(t *testing.T) {
	t.Parallel()
	store := pgstore.New(postgresDB(t))
	src, err := store.AddSource(context.Background(), "notes", time.Now())
	require.NoError(t, err)
	d := newDeliverHarness(t, func(d *faucet.Deps) {
		d.Store = store
		d.SourceAccess = oneSource(src.ID)
		d.PrincipalFrom = func(context.Context) (faucet.Principal, error) {
			return faucet.NewService(faucet.ServiceClient{ClientID: "digest"}, faucet.AllScopes())
		}
	})
	d.ledgerSkip = true
	h := &sourceHarness{deliverHarness: d, notes: src}
	h.open("notes")
	random := make([]byte, 120_000)
	for i := range faucet.MaxPendingDeliveries {
		_, _ = rand.Read(random)
		_, _, err := store.InsertEvent(d.ctx, faucet.Event{
			Source: src.Name, SourceID: src.ID, DeliveryID: fmt.Sprintf("msg_%d", i), Type: src.Name,
			Data: json.RawMessage(`{"text":"` + hex.EncodeToString(random) + `"}`),
		})
		require.NoError(t, err)
	}

	params := h.hookParams("/hook", newSecret(t, 32))
	params.Cursor = cursorOf("v2.0")
	h.subscribe(params)
	res := h.deliverDue()
	require.Equal(t, faucet.MaxPendingDeliveries, res.Enqueued, "one run queues the whole backlog")
	require.Positive(t, res.Delivered)
}

// oneSource lets every caller read the source with this ID.
type oneSource int64

func (oneSource) SourceNames(context.Context, faucet.Principal) ([]string, error) { return nil, nil }

func (id oneSource) SourceID(context.Context, faucet.Principal, string) (int64, error) {
	return int64(id), nil
}
