package faucet_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet"
)

func newRepositoryHarness(t *testing.T, mutate ...func(*faucet.Deps)) (*fakeStore, *quartz.Mock, http.Handler) {
	t.Helper()
	store := &fakeStore{}
	clock := quartz.NewMock(t)
	clock.Set(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	deps := testDeps(store)
	deps.Clock = clock
	deps.RecordRepositories = true
	deps.Redelivered = noRedeliveries
	askingGitHub(newNamesStub(t))(&deps)
	for _, m := range mutate {
		m(&deps)
	}
	svc, err := faucet.New(deps)
	require.NoError(t, err)
	return store, clock, svc.WebhookHandler()
}

// noRedeliveries is the Redelivered of a host that runs no redelivery.
func noRedeliveries(context.Context, string) (bool, error) { return false, nil }

func serveWebhook(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// A service is granted a repository by name, and faucet learns the name's ID
// from deliveries. Every signed delivery that names a repository records it,
// whether faucet stores the event or not, so a grant works before the first
// stored event.
func TestWebhookRecordsTheRepositoryOfEverySignedDelivery(t *testing.T) {
	t.Parallel()

	octo := faucet.Repository{ID: 300029405, OwnerID: 41548062, OwnerLogin: "octo-org", FullName: "octo-org/octo-repo"}
	hello := faucet.Repository{ID: 186853002, OwnerID: 21031067, OwnerLogin: "Codertocat", FullName: "Codertocat/Hello-World"}
	for _, c := range []struct {
		name, event string
		body        func(t *testing.T) []byte
		status      int
		want        faucet.Repository
	}{
		{"Stored", "workflow_run", func(t *testing.T) []byte { return fixture(t, "workflow_run_completed") }, http.StatusOK, octo},
		{"IgnoredEvent", "push", func(*testing.T) []byte {
			return []byte(`{"ref":"refs/heads/main","repository":{"id":5,"full_name":"coder/faucet","owner":{"id":9,"login":"coder"}}}`)
		}, http.StatusAccepted, faucet.Repository{ID: 5, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/faucet"}},
		{"IgnoredAction", "check_run", func(t *testing.T) []byte {
			return mutate(t, "check_run_completed", func(doc map[string]any) { doc["action"] = "rerequested" })
		}, http.StatusAccepted, hello},
		{"Ping", "ping", func(*testing.T) []byte {
			return []byte(`{"zen":"Keep it logically awesome.","hook_id":1,"repository":{"id":5,"full_name":"coder/faucet","owner":{"id":9,"login":"coder"}}}`)
		}, http.StatusOK, faucet.Repository{ID: 5, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/faucet"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store, clock, handler := newRepositoryHarness(t)

			rec := serveWebhook(handler, newRequest(http.MethodPost, c.body(t), c.event, "d-1"))
			require.Equal(t, c.status, rec.Code, rec.Body.String())
			require.Equal(t, []fakeRepo{{repo: c.want, seenAt: clock.Now()}}, store.repos)
		})
	}
}

func TestWebhookRecordsNoRepositoryThatADeliveryDoesNotName(t *testing.T) {
	t.Parallel()

	body := fixture(t, "workflow_run_completed")
	unsigned := newRequest(http.MethodPost, body, "workflow_run", "d-1")
	unsigned.Header.Set("X-Hub-Signature-256", sign("another-secret-0123456789", body))
	for name, req := range map[string]*http.Request{
		"Unsigned":        unsigned,
		"NoRepository":    newRequest(http.MethodPost, []byte(`{"action":"member_added","organization":{"id":1}}`), "organization", "d-1"),
		"PingOfAnOrgHook": newRequest(http.MethodPost, []byte(`{"zen":"Speak like a human.","hook_id":1}`), "ping", "d-1"),
		"RepositoryWithoutAnID": newRequest(http.MethodPost,
			[]byte(`{"ref":"refs/heads/main","repository":{"full_name":"coder/faucet","owner":{"id":9,"login":"coder"}}}`), "push", "d-1"),
		"RepositoryOfAnotherShape": newRequest(http.MethodPost, []byte(`{"ref":"refs/heads/main","repository":"coder/faucet"}`), "push", "d-1"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, _, handler := newRepositoryHarness(t)
			serveWebhook(handler, req)
			require.Empty(t, store.repos)
		})
	}
}

// A failed write of the repository fails no delivery: the event is stored or
// ignored as before, and the next delivery tries again.
func TestWebhookGoesOnWhenTheRepositoryWriteFails(t *testing.T) {
	t.Parallel()

	repoOf := `"repository":{"id":5,"full_name":"coder/faucet","owner":{"id":9,"login":"coder"}}`
	for _, c := range []struct {
		name, event string
		body        func(t *testing.T) []byte
		status      int
		reply       string
		stored      int
	}{
		{"Stored", "workflow_run", func(t *testing.T) []byte { return fixture(t, "workflow_run_completed") }, http.StatusOK, "stored\n", 1},
		{"Ping", "ping", func(*testing.T) []byte { return []byte(`{"zen":"z","hook_id":1,` + repoOf + `}`) }, http.StatusOK, "pong\n", 0},
		{"Ignored", "push", func(*testing.T) []byte { return []byte(`{"ref":"refs/heads/main",` + repoOf + `}`) }, http.StatusAccepted, "ignored\n", 0},
		{"Renamed", "repository", func(t *testing.T) []byte { return fixture(t, "repository_renamed") }, http.StatusAccepted, "ignored\n", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store, _, handler := newRepositoryHarness(t)
			store.repoErr = xerrors.New("connection to db-host-canary refused")

			rec := serveWebhook(handler, newRequest(http.MethodPost, c.body(t), c.event, "d-1"))
			require.Equal(t, c.status, rec.Code)
			require.Equal(t, c.reply, rec.Body.String())
			require.Len(t, store.stored(), c.stored)
		})
	}
}

// Only a host that checks services by their grants needs the repositories, so
// a host that does not record them writes nothing.
func TestWebhookRecordsNoRepositoryUnlessTheHostAsks(t *testing.T) {
	t.Parallel()
	store, _, handler := newRepositoryHarness(t, func(d *faucet.Deps) { d.RecordRepositories = false })
	rec := serveWebhook(handler, newRequest(http.MethodPost, fixture(t, "workflow_run_completed"), "workflow_run", "d-1"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, store.repos)
	require.Zero(t, store.repoWrites)
}

// GitHub signs the body of a delivery and not the name of its event, and many
// events have an action deleted, so a deletion is one only when the signed body
// is that of a repository event.
func TestWebhookRecordsADeletionOnlyFromARepositoryEvent(t *testing.T) {
	t.Parallel()
	const repo = `"repository":{"id":5,"full_name":"coder/faucet","owner":{"id":9,"login":"coder"}}`
	for name, c := range map[string]struct {
		event, body string
		want        []int64
	}{
		"deleted":                          {"repository", `{"action":"deleted",` + repo + `,"organization":{"id":9,"login":"coder"},"sender":{"id":1},"installation":{"id":2},"enterprise":{"id":3}}`, []int64{5}},
		"another action":                   {"repository", `{"action":"archived",` + repo + `}`, nil},
		"another event":                    {"label", `{"action":"deleted",` + repo + `}`, nil},
		"another event's body":             {"repository", `{"action":"deleted","label":{"id":1},` + repo + `}`, nil},
		"a repository that Validate fails": {"repository", `{"action":"deleted","repository":{"id":5}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, _, handler := newRepositoryHarness(t)
			rec := serveWebhook(handler, newRequest(http.MethodPost, []byte(c.body), c.event, "d-1"))
			require.Equal(t, http.StatusAccepted, rec.Code)
			got, err := store.DeletedRepositories(context.Background(), []int64{5})
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

// No later delivery of a deleted repository repairs a write that failed, so
// GitHub must show the delivery as failed, for someone to send it again.
func TestWebhookFailsADeletionThatItCannotRecord(t *testing.T) {
	t.Parallel()
	store, _, handler := newRepositoryHarness(t)
	store.repoErr = xerrors.New("connection to db-host-canary refused")
	body := []byte(`{"action":"deleted","repository":{"id":5,"full_name":"coder/faucet","owner":{"id":9,"login":"coder"}}}`)
	rec := serveWebhook(handler, newRequest(http.MethodPost, body, "repository", "d-1"))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.NotContains(t, rec.Body.String(), "db-host-canary")
}

// A repository takes the names that its latest delivery gives it, whatever the
// event, so a hook that sends no Repositories events learns a rename too.
func TestWebhookTakesTheNamesOfTheLatestDelivery(t *testing.T) {
	t.Parallel()
	store, clock, handler := newRepositoryHarness(t)
	requireAcknowledged(t, handler, "push", "d-1", pushNaming(5, 9, "coder/coord"))
	clock.Advance(time.Second)
	requireAcknowledged(t, handler, "push", "d-2", pushNaming(5, 9, "coder/superblink-board"))
	board := faucet.Repository{ID: 5, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/superblink-board"}
	requireBoundTo(t, store, "coder/superblink-board", board)
	requireBoundTo(t, store, "coder/coord", board)

	// Another repository takes the old name.
	clock.Advance(time.Second)
	requireAcknowledged(t, handler, "push", "d-3", pushNaming(6, 9, "coder/coord"))
	requireBoundTo(t, store, "coder/coord", faucet.Repository{ID: 6, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/coord"})
	requireBoundTo(t, store, "coder/superblink-board", board)
}

// A delivery that GitHub sends again names an account as it was when the
// delivery first came. Like any delivery, it moves a login only to the one
// that GitHub gives the account now, so a replay from before a rename never
// gives the old login back. It adds an account that faucet has not seen.
func TestARedeliveredDeliveryMovesNoLogin(t *testing.T) {
	t.Parallel()
	github := newNamesStub(t)
	github.answer(userPath(7), githubUser(t, 7, "acme-legacy"))
	store, clock, handler := newRepositoryHarness(t, askingGitHub(github))
	deliver := func(event, delivery, body string) {
		t.Helper()
		rec := serveWebhook(handler, newRequest(http.MethodPost, []byte(body), event, delivery))
		require.Less(t, rec.Code, 300, delivery)
	}
	push := func(delivery string, ownerID int64, login string) {
		t.Helper()
		deliver("push", delivery, fmt.Sprintf(`{"ref":"refs/heads/main","repository":{"id":%d,"full_name":%q,"owner":{"id":%d,"login":%q}}}`, ownerID*10, login+"/private", ownerID, login))
	}

	push("first", 7, "acme")
	deliver("organization", "renamed", `{"action":"renamed","organization":{"id":7,"login":"acme-legacy"},"changes":{"login":{"from":"acme"}}}`)
	clock.Advance(time.Minute)
	push("before-rename", 7, "acme")
	requireNoOwner(t, store, "acme")
	requireOwner(t, store, "acme-legacy", 7)

	push("first-of-octo", 9, "octo")
	requireOwner(t, store, "octo", 9)
}

// Nearly every delivery names an account under the login that faucet holds
// for it, so faucet writes an account's login only when it is new or changed,
// and once for a delivery whose organization owns its repository.
func TestADeliveryWritesTheLoginOfAnAccountOnlyWhenItChanged(t *testing.T) {
	t.Parallel()
	github := newNamesStub(t)
	github.answer(userPath(7), githubUser(t, 7, "Acme"))
	store, _, handler := newRepositoryHarness(t, askingGitHub(github))
	n := 0
	push := func(login string) {
		t.Helper()
		n++
		body := fmt.Sprintf(`{"ref":"refs/heads/main","organization":{"id":7,"login":%q},"repository":{"id":70,"full_name":%q,"owner":{"id":7,"login":%q}}}`,
			login, login+"/tap", login)
		rec := serveWebhook(handler, newRequest(http.MethodPost, []byte(body), "push", fmt.Sprintf("d-%d", n)))
		require.Less(t, rec.Code, 300)
	}

	push("acme")
	require.Equal(t, 1, store.ownerWriteCount(), "the organization owns the repository, so one write records both")
	push("acme")
	push("acme")
	require.Equal(t, 1, store.ownerWriteCount(), "a login that Superblink Events holds writes nothing")
	push("Acme")
	require.Equal(t, 2, store.ownerWriteCount(), "a login whose case changed is written as GitHub writes it")
	got, err := store.OwnerByLogin(context.Background(), "acme")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "Acme"}, got)
}

// pushNaming is the body of a push to the repository id, as a delivery that
// faucet ignores names it.
func pushNaming(id, ownerID int64, fullName string) []byte {
	owner, name, _ := strings.Cut(fullName, "/")
	return fmt.Appendf(nil, `{"ref":"refs/heads/main","repository":{"id":%d,"name":%q,"full_name":%q,"owner":{"id":%d,"login":%q}}}`,
		id, name, fullName, ownerID, owner)
}

func requireAcknowledged(t *testing.T, handler http.Handler, event, delivery string, body []byte) {
	t.Helper()
	rec := serveWebhook(handler, newRequest(http.MethodPost, body, event, delivery))
	require.Less(t, rec.Code, 300, "%s: %s", delivery, rec.Body.String())
}

func requireBoundTo(t *testing.T, store *fakeStore, fullName string, want faucet.Repository) {
	t.Helper()
	got, err := store.RepositoryByName(context.Background(), fullName)
	require.NoError(t, err, fullName)
	require.Equal(t, want, got, fullName)
}

func requireUnbound(t *testing.T, store *fakeStore, fullName string) {
	t.Helper()
	_, err := store.RepositoryByName(context.Background(), fullName)
	require.ErrorIs(t, err, faucet.ErrUnknownRepository, fullName)
}

// Superblink Events' own redelivery can bring a delivery from before a rename or
// a transfer hours later. It is known to be late, so it adds a repository that
// is missing and changes none. So does one that the host cannot tell.
func TestARedeliveredDeliveryOnlyAddsARepository(t *testing.T) {
	t.Parallel()
	store, clock, handler := newRepositoryHarness(t, func(d *faucet.Deps) {
		d.Redelivered = func(_ context.Context, id string) (bool, error) {
			if id == "unknown" {
				return false, xerrors.New("the store is down")
			}
			return strings.HasPrefix(id, "late-"), nil
		}
	})
	requireAcknowledged(t, handler, "push", "d-1", pushNaming(5, 9, "coder/new"))
	clock.Advance(time.Hour)
	requireAcknowledged(t, handler, "push", "late-1", pushNaming(5, 9, "coder/old"))
	requireAcknowledged(t, handler, "push", "late-2", pushNaming(5, 10, "acme/old"))
	requireAcknowledged(t, handler, "push", "unknown", pushNaming(5, 9, "coder/old"))
	requireBoundTo(t, store, "coder/new", faucet.Repository{ID: 5, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/new"})
	requireUnbound(t, store, "coder/old")

	requireAcknowledged(t, handler, "push", "late-3", pushNaming(6, 9, "coder/before"))
	requireBoundTo(t, store, "coder/before", faucet.Repository{ID: 6, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/before"})
	requireAcknowledged(t, handler, "push", "d-2", pushNaming(6, 9, "coder/after"))
	requireBoundTo(t, store, "coder/before", faucet.Repository{ID: 6, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/after"})
}

// GitHub's published samples of a transfer and a rename, from
// github.com/octokit/webhooks payload-examples at commit bc5f6fd, name the
// repository as it is after the event. The sample rename renames Hello-World
// to Hello-World, so the test gives it another new name.
func TestWebhookFollowsGitHubsSampleTransferAndRename(t *testing.T) {
	t.Parallel()
	store, clock, handler := newRepositoryHarness(t)
	requireAcknowledged(t, handler, "push", "d-1", pushNaming(186853261, 1, "octocat/Hello-World"))

	clock.Advance(time.Second)
	requireAcknowledged(t, handler, "repository", "d-2", fixture(t, "repository_transferred"))
	moved := faucet.Repository{ID: 186853261, OwnerID: 38302899, OwnerLogin: "Octocoders", FullName: "Octocoders/Hello-World"}
	requireBoundTo(t, store, "Octocoders/Hello-World", moved)
	requireBoundTo(t, store, "octocat/Hello-World", moved)

	renamed := mutate(t, "repository_renamed", func(doc map[string]any) {
		repo := doc["repository"].(map[string]any)
		repo["name"], repo["full_name"] = "Hello-Faucet", "Octocoders/Hello-Faucet"
	})
	clock.Advance(time.Second)
	requireAcknowledged(t, handler, "repository", "d-3", renamed)
	moved.FullName = "Octocoders/Hello-Faucet"
	for _, name := range []string{"octocoders/hello-faucet", "Octocoders/Hello-World", "octocat/Hello-World"} {
		requireBoundTo(t, store, name, moved)
	}
}
