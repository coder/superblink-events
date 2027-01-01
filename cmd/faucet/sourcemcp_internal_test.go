package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

func waitForSource(ctx context.Context, t *testing.T, session *mcp.ClientSession) (payloads []string, refusal string) {
	t.Helper()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for_events", Arguments: map[string]any{"cursor": "v2.0", "timeout_s": 1}})
	require.NoError(t, err)
	if res.IsError {
		return nil, toolText(t, res)
	}
	var out struct {
		Events []struct {
			Data json.RawMessage `json:"data"`
		} `json:"events"`
	}
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	for _, ev := range out.Events {
		payloads = append(payloads, string(ev.Data))
	}
	return payloads, ""
}

// A service needs the URL of the source's endpoint, its ID and its secret,
// and its token opens no other endpoint.
func TestAServiceReadsTheSourceOfItsGrant(t *testing.T) {
	t.Parallel()
	s := newSourceServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	scans, err := s.store.AddSource(ctx, "scans", time.Now())
	require.NoError(t, err)
	status, _ := s.send(t, "notes", "msg_1", `{"n":1}`)
	require.Equal(t, http.StatusOK, status)

	secret := s.client(t, "digest", "/notes/mcp", bothScopes, "source:notes")
	session, err := s.connectService(ctx, t, "/notes/mcp", "digest", secret)
	require.NoError(t, err)
	require.Equal(t, "Superblink Events: notes", session.InitializeResult().ServerInfo.Title)
	payloads, _ := waitForSource(ctx, t, session)
	require.Equal(t, []string{`{"n":1}`}, payloads)
	for _, path := range []string{"/scans/mcp", "/nothing/mcp", "/github/mcp"} {
		_, err = s.connectService(ctx, t, path, "digest", secret)
		require.Error(t, err, path)
	}

	// Each of these clients gets a token for the endpoint, and no events.
	for id, grant := range map[string]string{"all-github": "all", "other": "source:scans"} {
		session, err := s.connectService(ctx, t, "/notes/mcp", id, s.client(t, id, "/notes/mcp", bothScopes, grant))
		require.NoError(t, err)
		_, refusal := waitForSource(ctx, t, session)
		require.Equal(t, "webhook source not found or not accessible", refusal, grant)
	}

	_, err = s.store.RemoveSource(ctx, s.source.ID)
	require.NoError(t, err)
	again, err := s.store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	require.NotEqual(t, scans.ID, again.ID)
	_, refusal := waitForSource(ctx, t, session)
	require.Equal(t, "webhook source not found or not accessible", refusal, "the grant was of the source that is gone")
}

func TestTheEndpointsOfSourcesDoNotTellWhichThereAre(t *testing.T) {
	t.Parallel()
	s := newSourceServer(t)
	answers := func(name string) []string {
		var got []string
		ts := &testServer{Server: s.Server, mcpPath: "/" + name + "/mcp"}
		for _, header := range []string{"", "Bearer ghp_stale0123456789abcdefghijklmnopqrstu", "Bearer " + newFaucetToken(t, "fct_")} {
			status, challenge, body := rawPost(t, ts, header)
			require.Equal(t, http.StatusUnauthorized, status)
			got = append(got, challenge, body)
		}
		status, _, body := s.get(t, "/.well-known/oauth-protected-resource/"+name+"/mcp")
		require.Equal(t, http.StatusOK, status)
		got = append(got, string(body))
		for i := range got {
			got[i] = strings.ReplaceAll(got[i], "/"+name+"/mcp", "/<name>/mcp")
		}
		return got
	}
	got := answers("notes")
	require.Equal(t, `Bearer resource_metadata="`+s.URL+`/.well-known/oauth-protected-resource/<name>/mcp", scope="events:read events:subscribe"`, got[0])
	require.Contains(t, got[len(got)-1], `"resource":"`+s.URL+`/<name>/mcp"`)
	require.Equal(t, got, answers("nothing"))

	for _, path := range []string{"/all/mcp", "/Notes/mcp", "/webhooks/mcp", "/a/b/mcp", "/notes/mcp/"} {
		for _, prefix := range []string{"", "/.well-known/oauth-protected-resource"} {
			status, _, _ := s.get(t, prefix+path)
			require.Equal(t, http.StatusNotFound, status, prefix+path)
		}
	}
}

// A person logs in for the source's endpoint as for GitHub's, and an operator
// decides whether they read it, without a new login.
func TestAPersonReadsASourceWhileAnOperatorLetsThem(t *testing.T) {
	t.Parallel()
	srv := newBrowserServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	notes, err := srv.store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	_, _, err = srv.store.InsertEvent(ctx, faucet.Event{Source: "notes", SourceID: notes.ID, DeliveryID: "msg_1", Type: "notes", Data: json.RawMessage(`{"n":1}`)})
	require.NoError(t, err)

	session, err := srv.connect(ctx, t, "/notes/mcp")
	require.NoError(t, err, srv.logs.String())
	const refused = "to read notes, ask an operator to run faucet sources allow notes -user octocat: webhook source not found or not accessible"
	_, refusal := waitForSource(ctx, t, session)
	require.Equal(t, refused, refusal)

	require.NoError(t, srv.store.AllowSourceReader(ctx, notes.ID, faucet.SourceReader{UserID: 583231, Login: "an-older-login", AddedAt: time.Now()}))
	payloads, refusal := waitForSource(ctx, t, session)
	require.Empty(t, refusal)
	require.Equal(t, []string{`{"n":1}`}, payloads)

	_, _, err = srv.store.DenySourceReader(ctx, notes.ID, 583231)
	require.NoError(t, err)
	_, refusal = waitForSource(ctx, t, session)
	require.Equal(t, refused, refusal)
	require.Empty(t, srv.github.calls("/repos/"+browserFixtureRepo), "GitHub has no say in who reads a source")

	token := srv.accessToken(ctx, t, "/notes/mcp")
	for path, want := range map[string]int{"/notes/mcp": http.StatusOK, "/scans/mcp": http.StatusUnauthorized, "/github/mcp": http.StatusUnauthorized} {
		status, _, body := rawPost(t, &testServer{Server: srv.Server, mcpPath: path}, "Bearer "+token)
		if want == http.StatusOK {
			require.NotEqual(t, http.StatusUnauthorized, status, path+": "+body)
			continue
		}
		require.Equal(t, want, status, path)
	}
}

func TestTheClientsCommandMakesAClientForTheEndpointOfItsSource(t *testing.T) {
	t.Parallel()
	inDatabase, store := newClientsDatabase(t)
	getenv := func(name string) string {
		if name == envPublicURL {
			return "https://faucet.example.com"
		}
		return inDatabase(name)
	}
	ctx := context.Background()
	for _, name := range []string{"notes", "scans"} {
		_, err := store.AddSource(ctx, name, time.Now())
		require.NoError(t, err)
	}

	_, notice, err := clients(t, getenv, "create", "-grant", "source:notes", "digest")
	require.NoError(t, err)
	require.Contains(t, notice, "The client holds source:notes#1.")
	require.Contains(t, notice, "It is for https://faucet.example.com/notes/mcp.\n")
	c, err := store.Client(ctx, "digest")
	require.NoError(t, err)
	require.Equal(t, "https://faucet.example.com/notes/mcp", c.Resource)
	_, _, err = clients(t, inDatabase, "create", "-resource", "https://faucet.example.com/notes/mcp", "-grant", "source:notes", "elsewhere")
	require.NoError(t, err)
	_, _, err = clients(t, getenv, "create", "-grant", "repo:coder/faucet", "ci")
	require.NoError(t, err)

	for want, args := range map[string][]string{
		"needs a client of its own":                                                               {"create", "-grant", "source:notes", "-grant", "source:scans", "both"},
		"source:scans#2 needs a client of its own":                                                {"create", "-grant", "source:scans", "-grant", "all", "both"},
		"no webhook source holds the name":                                                        {"create", "-grant", "source:gone", "both"},
		"must be https://faucet.example.com/notes/mcp":                                            {"create", "-resource", "https://faucet.example.com/github/mcp", "-grant", "source:notes", "both"},
		"must be https://faucet.example.com/github/mcp":                                           {"create", "-resource", "https://faucet.example.com/notes/mcp", "-grant", "all", "both"},
		"digest is for https://faucet.example.com/notes/mcp, which does not serve source:scans#2": {"update", "digest", "-grant", "source:scans"},
		"which does not serve all: make another client":                                           {"update", "digest", "-grant", "all"},
		"ci is for https://faucet.example.com/github/mcp, which does not serve source:notes#1":    {"update", "ci", "-grant", "source:notes"},
	} {
		_, _, err := clients(t, getenv, args...)
		require.ErrorContains(t, err, want)
	}
	_, _, err = clients(t, inDatabase, "create", "-resource", "https://faucet.example.com/github/mcp", "-grant", "source:notes", "both")
	require.ErrorContains(t, err, "-resource must be Superblink Events' public URL and /notes/mcp")
	_, err = store.RemoveSource(ctx, 1)
	require.NoError(t, err)
	_, err = store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	out, _, err := clients(t, getenv, "update", "digest", "-grant", "source:notes")
	require.NoError(t, err, "a later source of the name has the same endpoint")
	require.Contains(t, out, "digest holds source:notes#3")
}
