package faucet_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
)

// listed returns the sources that list_sources names, and requires that
// events/list names the same.
func (h *sourceHarness) listed() []string {
	h.t.Helper()
	res, err := h.session.CallTool(h.ctx, &mcp.CallToolParams{Name: "list_sources"})
	require.NoError(h.t, err)
	require.False(h.t, res.IsError)
	var out struct {
		Sources []struct {
			Name string `json:"name"`
		} `json:"sources"`
	}
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(h.t, err)
	require.NoError(h.t, json.Unmarshal(raw, &out))
	require.NotNil(h.t, out.Sources)
	names := []string{}
	for _, src := range out.Sources {
		names = append(names, src.Name)
	}

	list, err := h.call(methodList, &rawParams{})
	require.NoError(h.t, err)
	var events []struct {
		Name string `json:"name"`
	}
	require.NoError(h.t, json.Unmarshal(list.fields["events"], &events))
	types := []string{}
	for _, ev := range events {
		types = append(types, ev.Name)
	}
	require.Equal(h.t, names, types)
	return names
}

func TestTheEndpointOfAllSourcesServesThoseThatTheCallerReads(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	scans, err := h.store.AddSource(h.ctx, "scans", h.clock.Now())
	require.NoError(t, err)
	h.send(h.notes, `{"n":1}`)
	h.send(scans, `{"finding":"secret"}`)
	own := h.wait(map[string]any{"cursor": "v2.0"}).success(t)
	h.openAll()

	tools, err := h.session.ListTools(h.ctx, nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 2)
	require.Contains(t, tools.Tools[1].Description, "One account can hold 10 waits open at once")

	require.Equal(t, []string{"notes"}, h.listed())
	got := h.wait(map[string]any{"source": "notes", "cursor": "v2.0"}).success(t)
	require.Equal(t, own, got, "the endpoint of the source gives the same events and cursor")
	refused := func(name string) []string {
		t.Helper()
		poll := h.pollError(&rawParams{Name: name, Cursor: cursorOf("v2.0")})
		require.EqualValues(t, codeForbidden, poll.Code)
		subscribe := h.subscribeError(&rawParams{Name: name, Delivery: deliveryTo(h.rcv.url("/hook"), newSecret(t, 32))})
		require.EqualValues(t, codeForbidden, subscribe.Code)
		answers := []string{h.wait(map[string]any{"source": name, "cursor": "v2.0"}).failure(t), poll.Message, subscribe.Message}
		for i := range answers {
			answers[i] = strings.ReplaceAll(answers[i], name, "<name>")
		}
		return answers
	}
	require.Equal(t, refused("nothing"), refused("scans"), "nobody can find out which other sources there are")

	require.NoError(t, h.store.AllowSourceReader(h.ctx, scans.ID, faucet.SourceReader{UserID: octocatID, Login: "octocat", AddedAt: h.clock.Now()}))
	require.Equal(t, []string{"notes", "scans"}, h.listed())
	require.Equal(t, []string{"msg_2"}, h.poll(&rawParams{Name: "scans", Cursor: cursorOf("v2.0")}).eventIDs())
	h.deny()
	require.Equal(t, []string{"scans"}, h.listed())
	h.callAs("stranger", octocatID+1)
	require.Empty(t, h.listed())
}

func TestBothEndpointsOfASourceHaveTheSameSubscriptions(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	secret := newSecret(t, 32)
	sub := h.subscribe(h.hookParams("/hook", secret))
	h.openAll()
	require.Equal(t, sub.ID, h.subscribe(h.hookParams("/hook", secret)).ID, "a renewal at the other endpoint")
	require.Len(t, h.rows(), 1)
	_, err := h.call(methodUnsubscribe, &rawParams{Name: "notes", Delivery: raw(map[string]any{"url": h.rcv.url("/hook")})})
	require.NoError(t, err)
	require.Empty(t, h.rows())
}

func TestTheEndpointOfAllSourcesRefusesWhatNamesNoSource(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t)
	h.openAll()
	for _, name := range []string{"ci.run_completed", "github", "Notes"} {
		require.EqualValues(t, codeNotFound, h.pollError(&rawParams{Name: name}).Code, name)
		params := h.hookParams("/hook", newSecret(t, 32))
		params.Name = name
		require.EqualValues(t, codeNotFound, h.subscribeError(params).Code, name)
		require.Contains(t, h.wait(map[string]any{"source": name}).failure(t), "source: ", name)
	}
	require.EqualValues(t, codeInvalidParams, h.pollError(&rawParams{}).Code)
	require.EqualValues(t, codeInvalidParams, h.subscribeError(&rawParams{Delivery: deliveryTo(h.rcv.url("/hook"), newSecret(t, 32))}).Code)
	require.EqualValues(t, codeInvalidParams, h.callError(methodList, &rawParams{Cursor: cursorOf("x")}).Code)
}

func TestTheListOfSourcesNeedsACallerAndNoScope(t *testing.T) {
	t.Parallel()
	var caller func() (faucet.Principal, error)
	h := newSourceHarness(t, func(d *faucet.Deps) {
		d.PrincipalFrom = func(context.Context) (faucet.Principal, error) { return caller() }
	})
	h.openAll()
	caller = func() (faucet.Principal, error) {
		return faucet.NewOAuthUser("octocat", faucet.OAuthSession{SessionID: "s", ConnectionID: "github:583231"}, []faucet.Scope{faucet.ScopeEventsSubscribe})
	}
	require.Equal(t, []string{"notes"}, h.listed())
	require.Contains(t, h.wait(map[string]any{"source": "notes"}).failure(t), "events:read")
	caller = func() (faucet.Principal, error) { return faucet.Principal{}, xerrors.New("no caller") }
	require.Contains(t, h.callError(methodList, &rawParams{}).Message, "authentication required")
}

func TestAServerWithoutSourceAccessListsNoSource(t *testing.T) {
	t.Parallel()
	h := newSourceHarness(t, func(d *faucet.Deps) { d.SourceAccess = nil })
	h.openAll()
	require.Empty(t, h.listed())
}
