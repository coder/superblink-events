package pgstore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
	"github.com/coder/superblink-events/faucet/storetest"
	"github.com/coder/superblink-events/internal/pgtest"
)

// sourceStore writes the connection that a browser login leaves.
type sourceStore struct {
	*pgstore.Store
	db *sql.DB
}

func (s sourceStore) Login(ctx context.Context, userID int64, login string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO faucet_connections (id, provider, upstream_user_id, login, access_token_enc, refresh_token_enc, key_id, access_expires_at, refresh_expires_at, updated_at)
VALUES ('github:' || $1::bigint, 'github', $1, $2, '\x01', '\x01', 'k', now(), now(), now())
ON CONFLICT (id) DO UPDATE SET login = EXCLUDED.login`, userID, login)
	return err
}

func TestSourceStore(t *testing.T) {
	t.Parallel()
	adminURL := pgtest.URL(t)
	storetest.RunSources(t, func(t *testing.T) storetest.SourceStore {
		db := newDatabase(t, adminURL)
		return sourceStore{Store: pgstore.New(db), db: db}
	})
}

var sourceMigrations = []string{"000025_webhook_sources", "000026_source_line_marks", "000027_source_events", "000028_source_secrets"}

func sourcesUp(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, name := range sourceMigrations {
		runMigrationFile(t, db, name+".up.sql")
	}
}

func sourcesDown(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, name := range slices.Backward(sourceMigrations) {
		runMigrationFile(t, db, name+".down.sql")
	}
}

// requireWaitForSource returns once a transaction waits for the lock of a
// source.
func requireWaitForSource(t *testing.T, db *sql.DB) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		err := db.QueryRowContext(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FOR SHARE%')`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 5*time.Millisecond, "nothing waits for the lock of the source")
}

// TestAnEventThatWaitsForAChangeOfItsSourceHoldsUpNoOther: GitHub waits 10
// seconds for an answer, whatever holds up another sender's event.
func TestAnEventThatWaitsForAChangeOfItsSourceHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	src, err := store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	removal, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = removal.Rollback() }()
	_, err = removal.ExecContext(ctx, `SELECT 1 FROM faucet_sources WHERE id = $1 FOR UPDATE`, src.ID)
	require.NoError(t, err)
	late := make(chan error, 1)
	go func() {
		_, _, err := store.InsertEvent(ctx, faucet.Event{Source: src.Name, SourceID: src.ID, DeliveryID: "m1", Type: "notes", Data: json.RawMessage(`{}`)})
		late <- err
	}()
	requireWaitForSource(t, db)

	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, inserted, err := store.InsertEvent(bounded, faucet.Event{Source: "github", DeliveryID: "g1", Type: "ci.run_completed", RepoID: 42, OwnerID: 7, Data: json.RawMessage(`{}`)})
	require.NoError(t, err, "a GitHub event does not wait for the removal")
	require.True(t, inserted)

	_, err = removal.ExecContext(ctx, `DELETE FROM faucet_sources WHERE id = $1`, src.ID)
	require.NoError(t, err)
	require.NoError(t, removal.Commit())
	require.ErrorIs(t, <-late, faucet.ErrUnknownSource)
}

// TestALongRemovalOfASourceMakesNoEventWait: an event that waited would keep
// one of the few connections of the server, and a busy source would take them
// all.
func TestALongRemovalOfASourceMakesNoEventWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	src, err := store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	event := func(id string) faucet.Event {
		return faucet.Event{Source: src.Name, SourceID: src.ID, DeliveryID: id, Type: "notes", Data: json.RawMessage(`{}`)}
	}
	stored, _, err := store.InsertEvent(ctx, event("m1"))
	require.NoError(t, err)

	slow, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = slow.Rollback() }()
	_, err = slow.ExecContext(ctx, `SELECT 1 FROM faucet_events WHERE id = $1 FOR UPDATE`, stored.ID)
	require.NoError(t, err)
	type result struct {
		removed faucet.RemovedSource
		err     error
	}
	done := make(chan result, 1)
	go func() {
		removed, err := store.RemoveSource(ctx, src.ID)
		done <- result{removed, err}
	}()
	require.Eventually(t, func() bool {
		var deleting bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%DELETE FROM faucet_events%')`).Scan(&deleting)
		return err == nil && deleting
	}, 10*time.Second, 5*time.Millisecond, "the removal does not get to the events")

	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _, err = store.InsertEvent(bounded, event("m2"))
	require.ErrorIs(t, err, faucet.ErrUnknownSource, "a late event is refused at once")
	_, err = store.SourceByName(bounded, src.Name)
	require.ErrorIs(t, err, faucet.ErrUnknownSource, "nobody finds the source while its events go")

	require.NoError(t, slow.Rollback())
	got := <-done
	require.NoError(t, got.err)
	require.Equal(t, faucet.RemovedSource{Events: 1}, got.removed)
}

// TestARemovalThatFailedHalfwayCanBeFinished: a source can be removed because
// it sent what must not be kept, so what a failed removal leaves must not have
// to wait for the retention.
func TestARemovalThatFailedHalfwayCanBeFinished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	send := func(src faucet.Source) faucet.Event {
		t.Helper()
		ev, _, err := store.InsertEvent(ctx, faucet.Event{Source: src.Name, SourceID: src.ID, DeliveryID: "m1", Type: "notes", Data: json.RawMessage(`{}`)})
		require.NoError(t, err)
		return ev
	}
	old, err := store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	stored := send(old)

	slow, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = slow.Rollback() }()
	_, err = slow.ExecContext(ctx, `SELECT 1 FROM faucet_events WHERE id = $1 FOR UPDATE`, stored.ID)
	require.NoError(t, err)
	bounded, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	failed, err := store.RemoveSource(bounded, old.ID)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, failed.EventsLeft)
	require.NotErrorIs(t, err, faucet.ErrUnknownSource)
	require.ErrorContains(t, err, fmt.Sprintf("remove source %d again", old.ID), "the name no longer finds it")
	require.NoError(t, slow.Rollback())

	again, err := store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	send(again)
	removed, err := store.RemoveSource(ctx, old.ID)
	require.NoError(t, err)
	require.Equal(t, faucet.RemovedSource{Events: 1}, removed)
	_, err = store.RemoveSource(ctx, old.ID)
	require.ErrorIs(t, err, faucet.ErrUnknownSource, "nothing is left")

	page, err := store.PollEvents(ctx, faucet.PollQuery{EventFilter: faucet.EventFilter{Target: faucet.SourceTarget(again.ID)}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Events, 1, "the later source of the name keeps its events")
}

// TestASubscribeThatWaitsForADenyIsRefused: the check of the reader reads the
// readers as the deny left them, and not as they were when the subscribe
// began to wait for it.
func TestASubscribeThatWaitsForADenyIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := sourceStore{Store: pgstore.New(db), db: db}
	now := time.Now().Truncate(time.Second)
	src, err := store.AddSource(ctx, "notes", now)
	require.NoError(t, err)
	require.NoError(t, store.Login(ctx, 5, "octocat"))
	require.NoError(t, store.AllowSourceReader(ctx, src.ID, faucet.SourceReader{UserID: 5, Login: "octocat", AddedAt: now}))

	deny, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = deny.Rollback() }()
	_, err = deny.ExecContext(ctx, `SELECT 1 FROM faucet_sources WHERE id = $1 FOR UPDATE`, src.ID)
	require.NoError(t, err)

	const callbackURL = "https://hooks.example.test/race"
	arguments := json.RawMessage(`{"connection_id":"github:5"}`)
	refused := make(chan error, 1)
	go func() {
		_, err := store.UpsertSubscription(ctx, faucet.Subscription{
			KeyHash: faucet.NewSubscriptionKeyHash("octocat", callbackURL, "notes", arguments), Principal: "octocat",
			CallbackURL: callbackURL, EventType: "notes", EventTypes: []string{"notes"}, Arguments: arguments,
			Target: faucet.SourceTarget(src.ID), SecretEnc: []byte{1}, ExpiresAt: now.Add(time.Hour),
		}, now, 10)
		refused <- err
	}()
	requireWaitForSource(t, db)
	_, err = deny.ExecContext(ctx, `DELETE FROM faucet_source_readers WHERE source_id = $1`, src.ID)
	require.NoError(t, err)
	require.NoError(t, deny.Commit())
	require.ErrorIs(t, <-refused, faucet.ErrNoSourceAccess)
}

// TestTheSourcesMigrationsKeepTheCursorsOfAll: a cursor of the all target
// from before the migrations names the same place after them, also once sources
// have sent events, and the build before keeps inserting and purging during a
// rolling deploy.
func TestTheSourcesMigrationsKeepTheCursorsOfAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	sourcesDown(t, db)
	_, err := db.ExecContext(ctx, `SELECT setval('faucet_events_id_seq', 100)`)
	require.NoError(t, err)
	insertAsBefore := func(delivery string) int64 {
		t.Helper()
		_, err := db.ExecContext(ctx, insertBeforeLines, delivery, 42, 7)
		require.NoError(t, err)
		var id int64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT id FROM faucet_events WHERE delivery_id = $1`, delivery).Scan(&id))
		return id
	}
	insertAsBefore("a")
	cursor := insertAsBefore("b")
	last := insertAsBefore("c")
	_, err = db.ExecContext(ctx, `UPDATE faucet_purge_mark SET purged_through = 100`)
	require.NoError(t, err)
	sourcesUp(t, db)

	all := func(after int64) faucet.PollPage {
		t.Helper()
		page, err := store.PollEvents(ctx, faucet.PollQuery{EventFilter: faucet.EventFilter{Target: faucet.AllTarget()}, After: faucet.Position(after), Limit: 10})
		require.NoError(t, err)
		return page
	}
	ids := func(page faucet.PollPage) []string {
		got := []string{}
		for _, ev := range page.Events {
			got = append(got, ev.DeliveryID)
		}
		return got
	}
	page := all(cursor)
	require.Equal(t, []string{"c"}, ids(page))
	require.EqualValues(t, last, page.Next)
	require.EqualValues(t, 100, page.PurgedThrough, "the mark of all is the one of before")

	src, err := store.AddSource(ctx, "notes", time.Now())
	require.NoError(t, err)
	for _, id := range []string{"m1", "m2", "m2"} {
		_, _, err := store.InsertEvent(ctx, faucet.Event{Source: src.Name, SourceID: src.ID, DeliveryID: id, Type: "notes", Data: json.RawMessage(`{}`)})
		require.NoError(t, err)
	}
	require.EqualValues(t, last, all(cursor).Next, "the events of a source move no cursor of all")
	insertAsBefore("d")
	page = all(cursor)
	require.Equal(t, []string{"c", "d"}, ids(page))
	require.EqualValues(t, last+1, page.Next, "an event that the build before inserts gets the next place")

	_, err = db.ExecContext(ctx, purgeBeforeLines, time.Now().Add(time.Hour))
	require.NoError(t, err)
	page = all(cursor)
	require.EqualValues(t, last+1, page.PurgedThrough, "a purge by the build before raises the mark of all")
	require.EqualValues(t, last+1, page.Next)
}

// TestTheSourcesMigrationsGoDownWithSourcesInUse: the down migrations take
// what the build before cannot read and leave the rest.
func TestTheSourcesMigrationsGoDownWithSourcesInUse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	now := time.Now().Truncate(time.Second)
	src, err := store.AddSource(ctx, "notes", now)
	require.NoError(t, err)
	for _, ev := range []faucet.Event{
		{Source: src.Name, SourceID: src.ID, DeliveryID: "m1", Type: "notes", Data: json.RawMessage(`{}`)},
		{Source: "github", DeliveryID: "g1", Type: "ci.run_completed", RepoID: 42, OwnerID: 7, Data: json.RawMessage(`{}`)},
	} {
		_, _, err := store.InsertEvent(ctx, ev)
		require.NoError(t, err)
	}
	for name, target := range map[string]faucet.Target{"source": faucet.SourceTarget(src.ID), "all": faucet.AllTarget()} {
		callbackURL, arguments := "https://hooks.example.test/"+name, json.RawMessage(`{}`)
		_, err := store.UpsertSubscription(ctx, faucet.Subscription{
			KeyHash: faucet.NewSubscriptionKeyHash("svc:ci", callbackURL, "x", arguments), Principal: "svc:ci",
			CallbackURL: callbackURL, EventType: "x", EventTypes: []string{"x"}, Arguments: arguments,
			Target: target, SecretEnc: []byte{1}, ExpiresAt: now.Add(time.Hour),
		}, now, 10)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO faucet_service_clients (client_id, resource, grants, scopes, created_at)
VALUES ('ci', 'https://faucet.example.com/github/mcp', '{repo:coder/faucet,source:notes#1,all}', '{events:read}', now())`)
	require.NoError(t, err)

	sourcesDown(t, db)
	var events, subscriptions, grants string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT (SELECT string_agg(delivery_id, ',') FROM faucet_events),
  (SELECT string_agg(target_kind, ',') FROM faucet_subscriptions), (SELECT array_to_string(grants, ',') FROM faucet_service_clients)`).Scan(&events, &subscriptions, &grants))
	require.Equal(t, "g1", events)
	require.Equal(t, "all", subscriptions)
	require.Equal(t, "repo:coder/faucet,all", grants)
	sourcesUp(t, db)
}
