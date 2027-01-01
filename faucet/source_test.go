package faucet_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

func TestASourceNameIsAPathSegmentThatNoOtherEndpointUses(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"a", "7", "notes", "claude-security", "github-2", strings.Repeat("a", 64)} {
		require.NoError(t, faucet.ValidateSourceName(name), name)
	}
	for _, name := range []string{"", "-a", "a-", "Notes", "a_b", "a.b", "a/b", "a#1", "a b", "é", "a\x00", strings.Repeat("a", 65)} {
		require.ErrorContains(t, faucet.ValidateSourceName(name), "a source name is", "%q", name)
	}
	for _, name := range []string{"all", "cron", "github", "mcp", "oauth", "webhook", "webhooks"} {
		require.ErrorContains(t, faucet.ValidateSourceName(name), "reserved", name)
	}
}

func TestTheMCPPathOfASourceNamesIt(t *testing.T) {
	t.Parallel()

	require.Equal(t, "claude-security", faucet.SourceOfMCPPath(faucet.SourceMCPPath("claude-security")))
	for _, path := range []string{"", "/", "/mcp", "/github/mcp", "notes/mcp", "/notes", "/notes/mcp/", "//notes/mcp", "/notes/mcp/mcp", "/notes//mcp"} {
		require.Empty(t, faucet.SourceOfMCPPath(path), "%q", path)
	}
}

func TestAnEventOfASourceNamesNothingOfGitHub(t *testing.T) {
	t.Parallel()

	valid := func() faucet.Event {
		return faucet.Event{Source: "notes", SourceID: 3, DeliveryID: "msg_1", Type: "notes", Data: json.RawMessage(`{}`)}
	}
	require.NoError(t, valid().Validate())
	for name, change := range map[string]func(*faucet.Event){
		"a repository":      func(ev *faucet.Event) { ev.RepoID = 42 },
		"an owner":          func(ev *faucet.Event) { ev.OwnerID = 7 },
		"a repository name": func(ev *faucet.Event) { ev.RepoName = "octo/repo" },
		"a pull request":    func(ev *faucet.Event) { ev.PRs = []int32{1} },
		"a commit":          func(ev *faucet.Event) { ev.HeadSHA = "0123abcd" },
		"a negative ID":     func(ev *faucet.Event) { ev.SourceID = -1 },
		"no source ID":      func(ev *faucet.Event) { ev.SourceID = 0 },
	} {
		ev := valid()
		change(&ev)
		require.Error(t, ev.Validate(), name)
	}
}

func TestASourceReaderNeedsAUserIDAndALogin(t *testing.T) {
	t.Parallel()

	now := time.Now()
	require.NoError(t, faucet.SourceReader{UserID: 5, Login: "octocat", AddedAt: now}.Validate())
	for _, r := range []faucet.SourceReader{{Login: "octocat", AddedAt: now}, {UserID: 5, AddedAt: now}, {UserID: 5, Login: "svc:ci", AddedAt: now}, {UserID: 5, Login: "octocat"}} {
		require.Error(t, r.Validate(), "%+v", r)
	}
}
