package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/sloghuman"
	"github.com/coder/superblink-events/cmd/faucet/internal/dbconn"
	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
)

// sourcesRig runs the commands against a database whose server has started
// with key, and a GitHub with the users of users.
type sourcesRig struct {
	t      *testing.T
	getenv func(string) string
	store  *pgstore.Store
	key    faucet.WebhookKey
	// log is what the last start logged.
	log bytes.Buffer
	// users are GitHub's answers by lower-case login.
	users map[string]string
}

func newSourcesRig(t *testing.T) *sourcesRig {
	t.Helper()
	dbEnv, store := newClientsDatabase(t)
	r := &sourcesRig{t: t, store: store, users: map[string]string{
		"octocat": `{"id":583231,"login":"Octocat","type":"User"}`,
		"coder":   `{"id":95932066,"login":"coder","type":"Organization"}`,
	}}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		answer, ok := r.users[strings.ToLower(strings.TrimPrefix(req.URL.Path, "/users/"))]
		if !ok || req.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(github.Close)
	r.getenv = func(name string) string {
		switch name {
		case envPublicURL:
			return "https://faucet.example.com"
		case envAPIURL:
			return github.URL
		}
		return dbEnv(name)
	}
	return r
}

// start is the start of a server with the webhook key of 32 times b.
func (r *sourcesRig) start(b byte) {
	r.t.Helper()
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{b}, 32))
	require.NoError(r.t, err)
	r.log.Reset()
	require.NoError(r.t, publishSourceKey(context.Background(), key, r.store, time.Now(), slog.Make(sloghuman.Sink(&r.log))))
	r.key = key
}

func (r *sourcesRig) run(stdin string, args ...string) (stdout, stderr string, err error) {
	r.t.Helper()
	var out, errOut bytes.Buffer
	err = runSources(context.Background(), args, r.getenv, strings.NewReader(stdin), &out, &errOut)
	return out.String(), errOut.String(), err
}

func (r *sourcesRig) mustRun(stdin string, args ...string) string {
	r.t.Helper()
	out, errOut, err := r.run(stdin, args...)
	require.NoError(r.t, err, errOut)
	return out
}

// secrets returns what the server opens of the source's secrets now.
func (r *sourcesRig) secrets(name string) []string {
	r.t.Helper()
	ctx := context.Background()
	src, err := r.store.SourceByName(ctx, name)
	require.NoError(r.t, err)
	sealed, err := r.store.SourceSecrets(ctx, src.ID, time.Now())
	require.NoError(r.t, err)
	secrets := []string{}
	for _, s := range sealed {
		secret, err := r.key.OpenSourceSecret(src.ID, s.SealedSourceSecret)
		require.NoError(r.t, err)
		secrets = append(secrets, secret)
	}
	return secrets
}

func testSourceSecret(b byte) string {
	return "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func TestTheSourcesCommandAddsRotatesAndRemovesASource(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	first, second, third := testSourceSecret(1), testSourceSecret(2), testSourceSecret(3)

	out, notice, err := r.run(first+"\n", "add", "notes")
	require.NoError(t, err)
	require.Equal(t, "source_id: 1\nurl: https://faucet.example.com/webhook/notes\nmcp_url: https://faucet.example.com/notes/mcp\n", out)
	require.Contains(t, notice, "Nobody can read notes yet")
	require.NotContains(t, out+notice, first)
	require.Equal(t, []string{first}, r.secrets("notes"))
	require.Regexp(t, `(?m)^notes\s+1\s+https://faucet.example.com/webhook/notes\s+yes\s+-\s+\S+Z$`, r.mustRun("", "list"))
	_, _, err = r.run(second, "add", "notes")
	require.ErrorContains(t, err, "faucet sources rotate notes")

	require.Contains(t, r.mustRun(second, "rotate", "notes"), "The one before it works until ")
	require.Equal(t, []string{second, first}, r.secrets("notes"))
	require.Regexp(t, `\syes, and 1 before it\s`, r.mustRun("", "list"))
	require.Contains(t, r.mustRun(third, "rotate", "notes", "-now"), "works no longer")
	require.Equal(t, []string{third}, r.secrets("notes"))
	for name, input := range map[string]string{"no secret": "\n", "a bad secret": "whsec_short\n"} {
		_, _, err = r.run(input, "rotate", "notes")
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), "whsec_short", name)
		require.Equal(t, []string{third}, r.secrets("notes"), name)
	}

	require.Equal(t, "Source 1 is removed with 0 events and 0 subscriptions.\n", r.mustRun("", "remove", "notes"))
	_, _, err = r.run("", "remove", "notes")
	require.ErrorContains(t, err, `there is no source named "notes"`)
	_, _, err = r.run("", "remove", "-id", "1")
	require.ErrorContains(t, err, "no event of it is left")
}

func TestASourceCanGetItsSecretLater(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	_, notice, err := r.run("", "add", "notes")
	require.NoError(t, err)
	require.Contains(t, notice, "notes has no secret")
	_, _, err = r.run("not a secret\n", "add", "scans")
	require.ErrorContains(t, err, "scans is added without a secret")
	require.NotContains(t, err.Error(), "not a secret")
	require.Regexp(t, `(?m)^notes\s.*\snone\s+-\s.*\n^scans\s.*\snone\s+-\s`, r.mustRun("", "list"))
	require.Equal(t, "notes has a new secret.\n", r.mustRun(testSourceSecret(1), "rotate", "notes"))
	require.Equal(t, []string{testSourceSecret(1)}, r.secrets("notes"))
}

func TestTheSourcesCommandNeedsAServerThatCanOpenTheSecret(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	_, _, err := r.run(testSourceSecret(1), "add", "notes")
	require.ErrorContains(t, err, envWebhookKey)
	sources, err := r.store.Sources(context.Background())
	require.NoError(t, err)
	require.Empty(t, sources)

	r.start(1)
	require.Empty(t, r.log.String())
	r.mustRun(testSourceSecret(1), "add", "notes")
	r.start(2)
	require.Contains(t, r.log.String(), "FAUCET_WEBHOOK_KEY changed")
	require.Contains(t, r.mustRun("", "list"), "unreadable, rotate it")
	require.Equal(t, "notes has a new secret.\n", r.mustRun(testSourceSecret(2), "rotate", "notes"), "the one before it does not work")
	require.Regexp(t, `\syes\s+-\s`, r.mustRun("", "list"))
	r.mustRun(testSourceSecret(2), "rotate", "notes", "-now")
	require.Equal(t, []string{testSourceSecret(2)}, r.secrets("notes"))
}

// On Vercel, an old production deployment keeps the key that it was built
// with and can start at any time.
func TestAnOldDeploymentDoesNotBringItsKeyBack(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	r.start(2)
	current := r.key
	r.start(1)
	require.Contains(t, r.log.String(), "the FAUCET_WEBHOOK_KEY of another server")
	r.key = current
	r.mustRun(testSourceSecret(1), "add", "notes")
	require.Equal(t, []string{testSourceSecret(1)}, r.secrets("notes"))
	require.Regexp(t, `\syes\s+-\s`, r.mustRun("", "list"))
}

func TestAnOperatorBringsAKeyBackAfterAStartWithAWrongOne(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	r.mustRun(testSourceSecret(1), "add", "notes")
	r.start(9)
	r.start(1)
	command := regexp.MustCompile(`faucet sources (keys -use [0-9a-f]{16})`).FindStringSubmatch(r.log.String())
	require.NotNil(t, command, r.log.String())
	require.Contains(t, r.mustRun("", "list"), "unreadable, rotate it")

	r.mustRun("", strings.Fields(command[1])...)
	fingerprint := strings.Fields(command[1])[2]
	require.Regexp(t, `(?m)^`+fingerprint+`\s+yes\s+\S+Z\n[0-9a-f]{16}\s+no\s+\S+Z$`, r.mustRun("", "keys"))
	require.Regexp(t, `\syes\s+-\s`, r.mustRun("", "list"), "the secret from before the mistake works again")
	r.start(1)
	require.Empty(t, r.log.String())
	require.Equal(t, []string{testSourceSecret(1)}, r.secrets("notes"))
	_, _, err := r.run("", "keys", "-use", "0000000000000000")
	require.ErrorContains(t, err, "no server has published a key")
}

func TestRemoveByIDOnlyFinishesARemoval(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	r.mustRun(testSourceSecret(1), "add", "notes")
	_, _, err := r.run("", "remove", "-id", "1")
	require.ErrorContains(t, err, "run faucet sources remove notes")
	require.Equal(t, []string{testSourceSecret(1)}, r.secrets("notes"))

	ctx := context.Background()
	stored, _, err := r.store.InsertEvent(ctx, faucet.Event{Source: "notes", SourceID: 1, DeliveryID: "m1", Type: "notes", Data: []byte(`{}`)})
	require.NoError(t, err)
	db, err := dbconn.Open(r.getenv(envDatabaseURL))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	slow, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = slow.Rollback() }()
	_, err = slow.ExecContext(ctx, `SELECT 1 FROM faucet_events WHERE id = $1 FOR UPDATE`, stored.ID)
	require.NoError(t, err)
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err = runSources(bounded, []string{"remove", "notes"}, r.getenv, strings.NewReader(""), io.Discard, io.Discard)
	require.ErrorContains(t, err, "faucet sources remove -id 1")
	require.NoError(t, slow.Rollback())
	require.Equal(t, "Source 1 is removed with 1 events and 0 subscriptions.\n", r.mustRun("", "remove", "-id", "1"))
}

func TestTheSourcesCommandAllowsAndDeniesGitHubUsers(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	r.mustRun("", "add", "notes")
	readers := func() []int64 {
		t.Helper()
		src, err := r.store.SourceByName(context.Background(), "notes")
		require.NoError(t, err)
		list, err := r.store.SourceReaders(context.Background(), src.ID)
		require.NoError(t, err)
		ids := []int64{}
		for _, reader := range list {
			ids = append(ids, reader.UserID)
		}
		return ids
	}

	require.Equal(t, "Octocat#583231 can read notes at https://faucet.example.com/notes/mcp.\n", r.mustRun("", "allow", "notes", "-user", "octocat"))
	require.Equal(t, []int64{583231}, readers())
	require.Contains(t, r.mustRun("", "list"), "Octocat#583231")
	for name, user := range map[string]string{"an organization": "coder", "nobody": "ghost-user", "no login": "../repos", "no user": ""} {
		_, _, err := r.run("", "allow", "notes", "-user", user)
		require.Error(t, err, name)
		require.Equal(t, []int64{583231}, readers(), name)
	}

	// Another user took the login after the first one gave it up.
	r.users["octocat"] = `{"id":7,"login":"octocat","type":"User"}`
	r.mustRun("", "allow", "notes", "-user", "octocat")
	_, _, err := r.run("", "deny", "notes", "-user", "octocat")
	require.ErrorContains(t, err, "2 readers of notes were allowed as octocat")
	delete(r.users, "octocat")
	require.Contains(t, r.mustRun("", "deny", "notes", "-user", "octocat#583231"), "can no longer read notes")
	require.Equal(t, []int64{7}, readers())
	r.mustRun("", "deny", "notes", "-user", "OCTOCAT")
	require.Empty(t, readers())
	_, _, err = r.run("", "deny", "notes", "-user", "octocat")
	require.ErrorContains(t, err, "is no reader of notes")
}

func TestTheSourcesCommandRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	r.mustRun("", "add", "notes")
	for name, args := range map[string][]string{
		"no command":           {},
		"an unknown command":   {"rename", "notes"},
		"no name":              {"add"},
		"a reserved name":      {"add", "github"},
		"an upper-case name":   {"add", "Notes"},
		"an unknown source":    {"rotate", "scans"},
		"a flag before a name": {"rotate", "-now", "notes"},
		"a name and an ID":     {"remove", "notes", "-id", "1"},
		"an ID of 0":           {"remove", "-id", "0"},
		"remove of nothing":    {"remove"},
		"list with a name":     {"list", "notes"},
		"keys with a name":     {"keys", "notes"},
	} {
		out, _, err := r.run(testSourceSecret(1), args...)
		require.Error(t, err, name)
		require.Empty(t, out, name)
	}
	require.Empty(t, r.secrets("notes"))
}

func TestAnInterruptEndsTheWaitForASecret(t *testing.T) {
	t.Parallel()
	r := newSourcesRig(t)
	r.start(1)
	stdin, typing := io.Pipe()
	defer func() { _ = typing.Close() }()
	ctx, interrupt := context.WithCancel(context.Background())
	var out, errOut bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- runSources(ctx, []string{"add", "notes"}, r.getenv, stdin, &out, &errOut) }()
	// The command takes this only once it waits for the secret.
	_, err := typing.Write([]byte("whsec_"))
	require.NoError(t, err)
	interrupt()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "faucet sources rotate notes")
	case <-time.After(10 * time.Second):
		t.Fatal("the command waits on")
	}
	require.Empty(t, r.secrets("notes"))
}

func TestTheHourlyPurgeDeletesTheSecretsThatARotationEnded(t *testing.T) {
	t.Parallel()
	srv := newLoginServer(t)
	ctx := context.Background()
	src, err := srv.store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	old := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{"a", "b"} {
		require.NoError(t, srv.store.SetSourceSecret(ctx, src.ID, faucet.SealedSourceSecret{PublicKey: []byte("key"), Sealed: []byte(name)}, old, replacedSecretLife))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/cron/purge", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+loginCronSecret)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	left, err := srv.store.SourceSecrets(ctx, src.ID, old)
	require.NoError(t, err)
	require.Len(t, left, 1)
	require.Equal(t, []byte("b"), left[0].Sealed)
}
