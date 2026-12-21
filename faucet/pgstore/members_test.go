package pgstore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
	"github.com/coder/superblink-events/internal/pgtest"
)

func TestSaveMembersPublishesOnlyTheNewestWholeRoster(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	checked := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

	const refreshes = 4
	done := make(chan error, refreshes)
	for i := range refreshes {
		go func() {
			id := int64(11 + i)
			done <- store.SaveMembers(ctx, 7, checked.Add(-time.Duration(i)*time.Minute), []int64{id, id, 99})
		}()
	}
	for range refreshes {
		require.NoError(t, <-done)
	}
	require.NoError(t, store.SaveMembers(ctx, 7, checked.Add(-time.Minute), []int64{22}))
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{33}))
	later := checked.Add(time.Minute)
	for _, bad := range []int64{0, -1} {
		require.Error(t, store.SaveMembers(ctx, bad, later, []int64{44}))
		require.Error(t, store.SaveMembers(ctx, 7, later, []int64{44, bad}))
	}
	roster := func(want time.Time, ids string) {
		t.Helper()
		var at time.Time
		var got string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT checked_at, ids FROM faucet_org_members WHERE org_id = 7`).Scan(&at, &got))
		require.True(t, want.Equal(at))
		require.JSONEq(t, ids, got)
	}
	roster(checked, `{"11":true,"99":true}`)
	require.NoError(t, store.SaveMembers(ctx, 7, later, nil))
	roster(later, `{}`)
}

func TestMemberFiltersReadOnlyTheDecisionAtInsert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, withBinaryParameters(t, pgtest.URL(t)))
	store := pgstore.New(db)
	insert := func(delivery, typ string, owner int64, data string) faucet.Event {
		t.Helper()
		ev, inserted, err := store.InsertEvent(ctx, faucet.Event{
			Source: "github", DeliveryID: delivery, Type: typ, RepoID: 42, OwnerID: owner, Data: json.RawMessage(data),
		})
		require.NoError(t, err)
		require.True(t, inserted)
		require.JSONEq(t, data, string(ev.Data))
		return ev
	}
	const (
		opened   = "pr.opened"
		review   = "pr.review_submitted"
		run      = "ci.run_completed"
		forged   = `{"author_id":22,"sender_id":22,"author_member_of":"7","sender_member_of":"7"}`
		activity = `{"author_id":11,"sender_id":22,"author_login":"Octocat"}`
	)
	before := insert("no-roster", opened, 7, forged)
	checked := before.ReceivedAt.Add(-time.Minute)
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{11}))
	require.NoError(t, store.SaveMembers(ctx, 8, checked, []int64{22}))
	insert("not-a-member", opened, 7, forged)
	insert("unknown", opened, 7, `{"sender_id":0,"author_member_of":"7","sender_member_of":"7"}`)
	author := insert("author", opened, 7, activity)
	other := insert("other-org", opened, 8, forged)
	ci := insert("not-a-pr", run, 7, `{"author_id":11,"sender_id":11}`)

	require.NoError(t, store.SaveMembers(ctx, 7, before.ReceivedAt, []int64{22}))
	for _, original := range []faucet.Event{before, author} {
		again, inserted, err := store.InsertEvent(ctx, original)
		require.NoError(t, err)
		require.False(t, inserted)
		require.Equal(t, original, again)
	}
	sender := insert("sender", opened, 7, activity)
	both := insert("both", review, 7, `{"author_id":22,"sender_id":22}`)

	types := []string{opened, review, run}
	byAuthor := faucet.FieldFilter{Field: "author_member_of", Types: types, Values: []string{"7"}}
	bySender := faucet.FieldFilter{Field: "sender_member_of", Types: types, Values: []string{"7"}}
	for _, tt := range []struct {
		name   string
		fields []faucet.FieldFilter
		limit  int32
		want   []faucet.Event
	}{
		{"author", []faucet.FieldFilter{byAuthor}, 10, []faucet.Event{author, both}},
		{"sender", []faucet.FieldFilter{bySender}, 10, []faucet.Event{sender, both}},
		{"both", []faucet.FieldFilter{byAuthor, bySender}, 10, []faucet.Event{both}},
		{"before the page limit", []faucet.FieldFilter{bySender}, 1, []faucet.Event{sender}},
		{"either organization", []faucet.FieldFilter{{Field: "author_member_of", Types: types, Values: []string{"7", "8"}}}, 10, []faucet.Event{author, other, both}},
		{"only the named types", []faucet.FieldFilter{{Field: "author_member_of", Types: []string{opened}, Values: []string{"7"}}}, 10, []faucet.Event{author, ci, both}},
		{"decimal ID only", []faucet.FieldFilter{{Field: "sender_member_of", Types: types, Values: []string{"07", "octocat", "true"}}}, 10, nil},
		{"with a data filter", []faucet.FieldFilter{byAuthor, {Field: "author_login", Types: types, Values: []string{"octocat"}, IgnoreCase: true}}, 10, []faucet.Event{author}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			filter := faucet.EventFilter{Target: faucet.RepoTarget(42), Fields: tt.fields}
			poll, err := store.PollEvents(ctx, faucet.PollQuery{EventFilter: filter, Limit: tt.limit})
			require.NoError(t, err)
			require.Equal(t, tt.want, poll.Events)
			scan, err := store.ScanEvents(ctx, faucet.ScanQuery{EventFilter: filter, Limit: tt.limit})
			require.NoError(t, err)
			require.Equal(t, tt.want, scan.Events)
			if len(tt.want) == int(tt.limit) {
				last := tt.want[len(tt.want)-1]
				require.Equal(t, last.RepoPosition, poll.Next)
				require.Equal(t, last.ID, scan.Next)
			}
		})
	}
}

func TestEventMembershipRequiresAFreshRosterAndGoesWithTheEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	checked := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{math.MaxInt64}))

	type decision struct{ author, sender sql.NullBool }
	yes := sql.NullBool{Bool: true, Valid: true}
	no := sql.NullBool{Valid: true}
	const activity = `{"author_id":9223372036854775807,"sender_id":1}`
	for _, tt := range []struct {
		delivery string
		owner    int64
		after    time.Duration
		data     string
		want     *decision
	}{
		{"future", 7, -time.Microsecond, activity, nil},
		{"at-check", 7, 0, activity, &decision{yes, no}},
		{"other-owner", 8, time.Minute, activity, nil},
		{"missing-and-zero", 7, time.Minute, `{"sender_id":0}`, &decision{}},
		{"not-a-number", 7, time.Minute, `{"author_id":"9223372036854775807","sender_id":null}`, &decision{}},
		{"at-limit", 7, 15 * time.Minute, activity, &decision{yes, no}},
		{"stale", 7, 15*time.Minute + time.Microsecond, activity, nil},
	} {
		// Set received_at in the insert to exercise both ends of the window exactly.
		var id int64
		require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO faucet_events (delivery_id, type, repo_id, owner_id, data, received_at)
			VALUES ($1, 'pr.comment_created', 42, $2, $3::jsonb, $4) RETURNING id`, tt.delivery, tt.owner, tt.data, checked.Add(tt.after)).Scan(&id))
		var orgID int64
		var at time.Time
		var got decision
		err := db.QueryRowContext(ctx, `SELECT org_id, checked_at, author_member, sender_member FROM faucet_event_membership WHERE event_id = $1`, id).
			Scan(&orgID, &at, &got.author, &got.sender)
		if tt.want == nil {
			require.ErrorIs(t, err, sql.ErrNoRows, tt.delivery)
			continue
		}
		require.NoError(t, err, tt.delivery)
		require.EqualValues(t, 7, orgID)
		require.True(t, at.Equal(checked))
		require.Equal(t, *tt.want, got, tt.delivery)
	}

	_, err := store.Purge(ctx, checked.Add(time.Hour))
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM faucet_event_membership`).Scan(&count))
	require.Zero(t, count)
}

func TestTheEventMembershipMigrationLeavesThePublicLogAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	var checked time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&checked))
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{11}))
	ev, _, err := store.InsertEvent(ctx, faucet.Event{
		Source: "github", DeliveryID: "before", Type: "pr.opened", RepoID: 42, OwnerID: 7, Data: json.RawMessage(`{"author_id":11}`),
	})
	require.NoError(t, err)

	poll := func() faucet.PollPage {
		t.Helper()
		page, err := store.PollEvents(ctx, faucet.PollQuery{
			EventFilter: faucet.EventFilter{
				Target: faucet.AllTarget(),
				Fields: []faucet.FieldFilter{{Field: "author_member_of", Types: []string{"pr.opened"}, Values: []string{"7"}}},
			},
			Limit: 10,
		})
		require.NoError(t, err)
		return page
	}
	require.Equal(t, []faucet.Event{ev}, poll().Events)

	runMigrationFile(t, db, "000023_event_membership.down.sql")
	got, err := store.EventsAfter(ctx, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []faucet.Event{ev}, got)

	runMigrationFile(t, db, "000023_event_membership.up.sql")
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{11}))
	page := poll()
	require.Empty(t, page.Events, "an upgrade never backfills the log")
	require.EqualValues(t, ev.ID, page.Next)
}
