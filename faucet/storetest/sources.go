package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

// SourceStore is a store that keeps events and webhook sources.
type SourceStore interface {
	faucet.Store
	faucet.SourceStore
	// Login gives the GitHub user a browser login under this login, in place
	// of an earlier one.
	Login(ctx context.Context, userID int64, login string) error
}

// RunSources runs the contract of the webhook sources against stores returned
// by newStore, as Run does.
func RunSources(t *testing.T, newStore func(t *testing.T) SourceStore) {
	for _, st := range []struct {
		name string
		run  func(t *testing.T, s SourceStore)
	}{
		{"AddSourceGivesEachNameOneSource", addSourceGivesEachNameOneSource},
		{"ARemovedSourcesNameGetsANewID", aRemovedSourcesNameGetsANewID},
		{"ReadersAreKeptByUserID", readersAreKeptByUserID},
		{"InsertEventTakesADeliveryIDOncePerSource", insertEventTakesADeliveryIDOncePerSource},
		{"InsertEventRefusesAnEventOfNoSource", insertEventRefusesAnEventOfNoSource},
		{"ConcurrentInsertsOfSourcesAndGitHubKeepEveryLineWhole", concurrentInsertsOfSourcesAndGitHubKeepEveryLineWhole},
		{"EventsOfASourceChangeNoAnswerOfAnotherLine", eventsOfASourceChangeNoAnswerOfAnotherLine},
		{"ASourceTargetReadsItsEventsOnly", aSourceTargetReadsItsEventsOnly},
		{"PurgeRaisesTheMarksOfTheSourceAndAllLinesApart", purgeRaisesTheMarksOfTheSourceAndAllLinesApart},
		{"StartSubscriptionOfAllPassesOverTheEventsOfSources", startSubscriptionOfAllPassesOverTheEventsOfSources},
		{"ScanTargetsAndPurgeCountOnlyTheEventsThatTheTargetCovers", scanTargetsAndPurgeCountOnlyTheEventsThatTheTargetCovers},
		{"ClaimDeliveryCarriesTheEventAndWatermarkOfTheSource", claimDeliveryCarriesTheEventAndWatermarkOfTheSource},
		{"RemoveSourceEndsItsEventsAndSubscriptionsAndNoOthers", removeSourceEndsItsEventsAndSubscriptionsAndNoOthers},
		{"ASubscriptionOfASourceNeedsAReaderOrAService", aSubscriptionOfASourceNeedsAReaderOrAService},
		{"DenySourceReaderEndsTheUsersSubscriptionsUnderAnyLogin", denySourceReaderEndsTheUsersSubscriptionsUnderAnyLogin},
		{"AReplacedKeyComesBackOnlyByUse", aReplacedKeyComesBackOnlyByUse},
		{"ARotatedSecretCountsUntilItsEnd", aRotatedSecretCountsUntilItsEnd},
		{"PurgeSourceSecretsDeletesTheEndedOnesOfEverySource", purgeSourceSecretsDeletesTheEndedOnesOfEverySource},
		{"SecretsBelongToOneSourceAndGoWithIt", secretsBelongToOneSourceAndGoWithIt},
	} {
		t.Run(st.name, func(t *testing.T) {
			t.Parallel()
			st.run(t, newStore(t))
		})
	}
}

// sourceRig stores events of sources, and of repository 42 of owner 7.
type sourceRig struct {
	*lineRig
	store SourceStore
	sent  int
	// users are the GitHub users who hold each login now.
	users map[string]int64
}

func newSourceRig(t *testing.T, s SourceStore) *sourceRig {
	return &sourceRig{lineRig: newLineRig(t, s), store: s, users: map[string]int64{}}
}

func (r *sourceRig) add(name string) faucet.Source {
	r.t.Helper()
	src, err := r.store.AddSource(r.ctx, name, subscriptionBase)
	require.NoError(r.t, err)
	return src
}

func sourceEvent(src faucet.Source, deliveryID string) faucet.Event {
	return faucet.Event{
		Source: src.Name, SourceID: src.ID, DeliveryID: deliveryID, Type: "ci.run_completed",
		Data: json.RawMessage(`{"event_type":"note.created","nested":{"n":1}}`),
	}
}

func (r *sourceRig) send(src faucet.Source) faucet.Event {
	r.t.Helper()
	r.sent++
	stored, inserted, err := r.s.InsertEvent(r.ctx, sourceEvent(src, fmt.Sprintf("msg_%d", r.sent)))
	require.NoError(r.t, err)
	require.True(r.t, inserted)
	time.Sleep(2 * time.Millisecond)
	return stored
}

func (r *sourceRig) allow(src faucet.Source, userID int64, login string) {
	r.t.Helper()
	require.NoError(r.t, r.store.AllowSourceReader(r.ctx, src.ID, faucet.SourceReader{UserID: userID, Login: login, AddedAt: subscriptionBase}))
}

// login gives the GitHub user a browser login under login, which they then
// hold in place of any other user.
func (r *sourceRig) login(userID int64, login string) {
	r.t.Helper()
	require.NoError(r.t, r.store.Login(r.ctx, userID, login))
	r.users[login] = userID
}

// subscribe stores a subscription of principal to target, at cursor 0.
func (r *sourceRig) subscribe(principal, name string, target faucet.Target) (faucet.Subscription, error) {
	r.t.Helper()
	sub := newSubscription(principal, "https://hooks.example.test/"+name, subscriptionBase.Add(time.Hour))
	sub.Target, sub.Cursor = target, 0
	if userID, ok := r.users[principal]; ok {
		sub.Arguments = json.RawMessage(fmt.Sprintf(`{"connection_id":"github:%d"}`, userID))
		sub.KeyHash = faucet.NewSubscriptionKeyHash(principal, sub.CallbackURL, sub.EventType, sub.Arguments)
	}
	return r.s.UpsertSubscription(r.ctx, sub, subscriptionBase, 10)
}

func (r *sourceRig) mustSubscribe(principal, name string, target faucet.Target) faucet.Subscription {
	r.t.Helper()
	sub, err := r.subscribe(principal, name, target)
	require.NoError(r.t, err)
	return sub
}

// live returns the principals of the subscriptions that have something to
// read.
func (r *sourceRig) live() []string {
	r.t.Helper()
	targets, err := r.s.ScanTargets(r.ctx, subscriptionBase, 10, 100)
	require.NoError(r.t, err)
	principals := []string{}
	for _, target := range targets {
		principals = append(principals, target.Principal)
	}
	return principals
}

func addSourceGivesEachNameOneSource(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	none, err := s.Sources(r.ctx)
	require.NoError(t, err)
	require.Empty(t, none)

	second, first := r.add("security"), r.add("notes")
	require.Positive(t, first.ID)
	require.NotEqual(t, first.ID, second.ID)
	require.True(t, subscriptionBase.Equal(first.CreatedAt))
	_, err = s.AddSource(r.ctx, "notes", subscriptionBase)
	require.ErrorIs(t, err, faucet.ErrSourceExists)
	for _, name := range []string{"", "Notes", "github", "webhooks", "a/b", "a\x00"} {
		_, err = s.AddSource(r.ctx, name, subscriptionBase)
		require.Error(t, err, "%q", name)
		_, err = s.SourceByName(r.ctx, name)
		require.ErrorIs(t, err, faucet.ErrUnknownSource, "%q", name)
	}

	got, err := s.SourceByName(r.ctx, "notes")
	require.NoError(t, err)
	require.Equal(t, first.ID, got.ID)
	all, err := s.Sources(r.ctx)
	require.NoError(t, err)
	require.Len(t, all, 2)
	require.Equal(t, []string{"notes", "security"}, []string{all[0].Name, all[1].Name})
}

func aRemovedSourcesNameGetsANewID(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	old := r.add("notes")
	r.allow(old, 5, "octocat")
	r.send(old)
	_, err := s.RemoveSource(r.ctx, old.ID)
	require.NoError(t, err)
	_, err = s.SourceByName(r.ctx, "notes")
	require.ErrorIs(t, err, faucet.ErrUnknownSource)
	_, err = s.RemoveSource(r.ctx, old.ID)
	require.ErrorIs(t, err, faucet.ErrUnknownSource)

	again := r.add("notes")
	require.Greater(t, again.ID, old.ID)
	reads, err := s.ReadsSource(r.ctx, again.ID, 5)
	require.NoError(t, err)
	require.False(t, reads, "a reader of the source that is gone does not read the new one")
	require.EqualValues(t, 1, r.send(again).SourcePosition)
	require.Len(t, r.poll(faucet.SourceTarget(again.ID), 0).Events, 1)
}

func readersAreKeptByUserID(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src, other := r.add("notes"), r.add("security")
	reads := func(src faucet.Source, userID int64) bool {
		t.Helper()
		ok, err := s.ReadsSource(r.ctx, src.ID, userID)
		require.NoError(t, err)
		return ok
	}
	require.False(t, reads(src, 5), "nobody reads a new source")
	r.allow(src, 9, "hubot")
	r.allow(src, 5, "octocat")
	require.NoError(t, s.AllowSourceReader(r.ctx, src.ID, faucet.SourceReader{UserID: 5, Login: "octocat-2", AddedAt: subscriptionBase.Add(time.Hour)}))
	require.True(t, reads(src, 5))
	require.False(t, reads(other, 5), "a reader reads the one source")
	readsNow := func(userID int64) []string {
		t.Helper()
		sources, err := s.SourcesOfReader(r.ctx, userID)
		require.NoError(t, err)
		names := []string{}
		for _, got := range sources {
			require.NotZero(t, got.ID)
			names = append(names, got.Name)
		}
		return names
	}
	require.Equal(t, []string{src.Name}, readsNow(5))
	first := r.add("a-first")
	r.allow(first, 5, "octocat")
	require.Equal(t, []string{first.Name, src.Name}, readsNow(5), "in the order of their names")
	require.Empty(t, readsNow(6))

	readers, err := s.SourceReaders(r.ctx, src.ID)
	require.NoError(t, err)
	require.Len(t, readers, 2)
	require.EqualValues(t, 5, readers[0].UserID)
	require.Equal(t, "octocat-2", readers[0].Login, "a second allow takes the new login")
	require.True(t, subscriptionBase.Equal(readers[0].AddedAt), "and keeps the time")
	require.EqualValues(t, 9, readers[1].UserID)

	denied, _, err := s.DenySourceReader(r.ctx, src.ID, 5)
	require.NoError(t, err)
	require.True(t, denied)
	require.False(t, reads(src, 5))
	require.Equal(t, []string{first.Name}, readsNow(5))
	require.True(t, reads(src, 9))
	denied, _, err = s.DenySourceReader(r.ctx, src.ID, 5)
	require.NoError(t, err)
	require.False(t, denied, "the user was no reader")

	require.Error(t, s.AllowSourceReader(r.ctx, src.ID, faucet.SourceReader{Login: "octocat", AddedAt: subscriptionBase}))
	gone := faucet.SourceReader{UserID: 5, Login: "octocat", AddedAt: subscriptionBase}
	require.ErrorIs(t, s.AllowSourceReader(r.ctx, 1<<40, gone), faucet.ErrUnknownSource)
	_, _, err = s.DenySourceReader(r.ctx, 1<<40, 5)
	require.ErrorIs(t, err, faucet.ErrUnknownSource)
}

func insertEventTakesADeliveryIDOncePerSource(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	a, b := r.add("notes"), r.add("security")
	const id = "msg_same"
	github := newEvent(id)
	for _, ev := range []faucet.Event{github, sourceEvent(a, id), sourceEvent(b, id)} {
		stored, inserted, err := s.InsertEvent(r.ctx, ev)
		require.NoError(t, err)
		require.True(t, inserted, "%s: an ID of another sender is no duplicate", ev.Source)
		require.Equal(t, id, stored.DeliveryID, "the ID is the sender's")
		require.Equal(t, ev.SourceID, stored.SourceID)
		require.Equal(t, ev.Source, stored.Source)
		require.JSONEq(t, string(ev.Data), string(stored.Data))

		again, inserted, err := s.InsertEvent(r.ctx, ev)
		require.NoError(t, err)
		require.False(t, inserted, "%s", ev.Source)
		requireSameEvent(t, stored, again)
	}

	forged := newEvent(sourceEvent(a, "msg_next").DeliveryKey())
	_, _, err := s.InsertEvent(r.ctx, forged)
	require.Error(t, err, "a GitHub delivery cannot take the key of a source's event")
	_, inserted, err := s.InsertEvent(r.ctx, sourceEvent(a, "msg_next"))
	require.NoError(t, err)
	require.True(t, inserted)
}

func insertEventRefusesAnEventOfNoSource(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	_, _, err := s.InsertEvent(r.ctx, sourceEvent(faucet.Source{ID: src.ID + 1, Name: "gone"}, "msg_1"))
	require.ErrorIs(t, err, faucet.ErrUnknownSource)
	mixed := sourceEvent(src, "msg_1")
	mixed.RepoID, mixed.OwnerID = 42, 7
	_, _, err = s.InsertEvent(r.ctx, mixed)
	require.Error(t, err, "an event of a source is on no repository's line")
}

// concurrentInsertsOfSourcesAndGitHubKeepEveryLineWhole: the line of the all
// target stays in ID order with no two events at one place, whatever source
// events and duplicates commit between its own.
func concurrentInsertsOfSourcesAndGitHubKeepEveryLineWhole(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	const each = 20
	var wg sync.WaitGroup
	errs := make(chan error, 3*each)
	for i := range each {
		for _, ev := range []faucet.Event{newEvent(fmt.Sprintf("d-%d", i)), sourceEvent(src, fmt.Sprintf("m-%d", i)), sourceEvent(src, fmt.Sprintf("m-%d", i))} {
			wg.Go(func() {
				_, _, err := s.InsertEvent(r.ctx, ev)
				errs <- err
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for _, target := range []faucet.Target{faucet.AllTarget(), faucet.RepoTarget(42), faucet.SourceTarget(src.ID)} {
		events := r.poll(target, 0).Events
		require.Len(t, events, each, "%s", target.Kind())
		for i, ev := range events {
			require.EqualValues(t, i+1, target.PositionOf(ev), "%s: no other event and no duplicate leaves a hole", target.Kind())
		}
	}
}

func eventsOfASourceChangeNoAnswerOfAnotherLine(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	quiet, busy := r.add("notes"), r.add("security")
	first := r.own()
	r.send(quiet)
	r.own()
	r.send(quiet)
	later := time.Now().Add(time.Hour)
	targets := []faucet.Target{faucet.AllTarget(), faucet.RepoTarget(42), faucet.OwnerTarget(7), faucet.SourceTarget(quiet.ID)}
	answers := func() [][]any {
		var got [][]any
		for _, target := range targets {
			got = append(got, r.answers(target, later))
		}
		return got
	}
	want := answers()
	for range 4 {
		r.send(busy)
	}
	require.Equal(t, want, answers(), "another source's events")
	_, err := s.RemoveSource(r.ctx, busy.ID)
	require.NoError(t, err)
	require.Equal(t, want, answers(), "the removal of another source")

	next := r.own()
	require.Equal(t, first.AllPosition+2, next.AllPosition, "the line of all counts GitHub's events alone")
	require.Equal(t, next.AllPosition, r.poll(faucet.AllTarget(), 0).Next)
}

func aSourceTargetReadsItsEventsOnly(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	a, b := r.add("notes"), r.add("security")
	github := r.own()
	a1, b1, a2 := r.send(a), r.send(b), r.send(a)
	of := func(target faucet.Target) faucet.PollQuery {
		return faucet.PollQuery{EventFilter: faucet.EventFilter{Target: target}, Limit: 10}
	}
	requirePollIDs(t, s, of(faucet.SourceTarget(a.ID)), a1, a2)
	requirePollIDs(t, s, of(faucet.SourceTarget(b.ID)), b1)
	requirePollIDs(t, s, of(faucet.SourceTarget(b.ID+1)))
	requirePollIDs(t, s, of(faucet.AllTarget()), github)
	require.Equal(t, []faucet.Position{1, 2}, []faucet.Position{a1.SourcePosition, a2.SourcePosition})
	require.Zero(t, a1.RepoPosition+a1.OwnerPosition+a1.AllPosition)

	page := of(faucet.SourceTarget(a.ID))
	page.Limit = 1
	require.Equal(t, a1.SourcePosition, requirePollIDs(t, s, page, a1).Next, "a full page ends at its last event")
	page.After = a1.SourcePosition
	requirePollIDs(t, s, page, a2)
	at, err := s.PositionAt(r.ctx, faucet.SourceTarget(a.ID), a2.ReceivedAt)
	require.NoError(t, err)
	require.Equal(t, a1.SourcePosition, at)
}

func purgeRaisesTheMarksOfTheSourceAndAllLinesApart(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	lost := r.own()
	r.send(src)
	r.send(src)
	kept := r.send(src)
	quiet := r.own()
	res, err := s.Purge(r.ctx, kept.ReceivedAt)
	require.NoError(t, err)
	require.EqualValues(t, 3, res.Deleted)

	line := r.poll(faucet.SourceTarget(src.ID), 0)
	require.EqualValues(t, 2, line.PurgedThrough)
	require.Equal(t, kept.SourcePosition, line.Next)
	all := r.poll(faucet.AllTarget(), 0)
	require.Equal(t, lost.AllPosition, all.PurgedThrough, "the mark of all is the last GitHub event that went")
	require.Equal(t, quiet.AllPosition, all.Next)

	_, err = s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, kept.SourcePosition+1, r.send(src).SourcePosition, "a line whose events were all purged goes on from its head")
	require.Equal(t, quiet.AllPosition+1, r.own().AllPosition)
}

func startSubscriptionOfAllPassesOverTheEventsOfSources(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	r.send(src)
	first := r.own()
	r.send(src)
	r.send(src)
	second := r.own()
	for _, tt := range []struct {
		target faucet.Target
		cursor faucet.Position
		want   []int64
	}{
		{faucet.AllTarget(), 0, []int64{first.ID, second.ID}},
		{faucet.AllTarget(), first.AllPosition, []int64{second.ID}},
		{faucet.AllTarget(), second.AllPosition, nil},
		{faucet.SourceTarget(src.ID), 3, nil},
	} {
		start := r.start(faucet.StartQuery{Target: tt.target, Cursor: &tt.cursor})
		require.Equal(t, tt.cursor, start.Position)
		require.False(t, start.Truncated)
		require.Equal(t, tt.want, r.scan(tt.target, start.After).EventIDs, "%s from %d", tt.target.Kind(), tt.cursor)
	}
	one := faucet.Position(1)
	start := r.start(faucet.StartQuery{Target: faucet.SourceTarget(src.ID), Cursor: &one})
	require.Len(t, r.scan(faucet.SourceTarget(src.ID), start.After).EventIDs, 2)
}

func scanTargetsAndPurgeCountOnlyTheEventsThatTheTargetCovers(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src, other := r.add("notes"), r.add("security")
	r.mustSubscribe("svc:all", "all", faucet.AllTarget())
	r.mustSubscribe("svc:source", "source", faucet.SourceTarget(src.ID))
	require.Empty(t, r.live())
	r.send(other)
	require.Empty(t, r.live(), "an event of another source is nobody's here")
	r.send(src)
	require.Equal(t, []string{"svc:source"}, r.live())

	_, err := s.Purge(r.ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, []string{"svc:source"}, r.live(), "the purge took an event from the source's subscription alone, which is owed a gap")
	r.own()
	require.ElementsMatch(t, []string{"svc:source", "svc:all"}, r.live())
}

func claimDeliveryCarriesTheEventAndWatermarkOfTheSource(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	r.own()
	r.send(src)
	ev := r.send(src)
	target := faucet.SourceTarget(src.ID)
	sub := r.mustSubscribe("svc:ci", "ci", target)
	ok, err := s.EnqueueDeliveries(r.ctx, subscriptionBase, faucet.Enqueue{
		Key: sub.KeyHash, NewScannedThrough: ev.ID, Deliveries: []faucet.NewDelivery{{EventID: ev.ID, MessageID: messageIDOf(ev)}},
	})
	require.NoError(t, err)
	require.True(t, ok)
	claim, ok, err := s.ClaimDelivery(r.ctx, subscriptionBase, testLease, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, target, claim.Target)
	require.NotNil(t, claim.Event)
	requireSameEvent(t, ev, *claim.Event)
	require.True(t, claim.Target.CoversEvent(*claim.Event))
	require.Equal(t, ev.SourcePosition-1, claim.Watermark, "below the one unsent event of the source")
}

func removeSourceEndsItsEventsAndSubscriptionsAndNoOthers(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src, other := r.add("notes"), r.add("security")
	r.mustSubscribe("svc:gone", "gone", faucet.SourceTarget(src.ID))
	r.mustSubscribe("svc:kept", "kept", faucet.SourceTarget(other.ID))
	r.mustSubscribe("svc:all", "all", faucet.AllTarget())
	r.own()
	r.send(other)
	r.send(src)
	r.send(src)
	removed, err := s.RemoveSource(r.ctx, src.ID)
	require.NoError(t, err)
	require.Equal(t, faucet.RemovedSource{Events: 2, Subscriptions: 1}, removed)
	require.ElementsMatch(t, []string{"svc:kept", "svc:all"}, r.live())
	page := r.poll(faucet.SourceTarget(src.ID), 0)
	require.Empty(t, page.Events)

	_, _, err = s.InsertEvent(r.ctx, sourceEvent(src, "late"))
	require.ErrorIs(t, err, faucet.ErrUnknownSource)
	_, err = r.subscribe("svc:late", "late", faucet.SourceTarget(src.ID))
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess)
	require.ErrorIs(t, err, faucet.ErrNoAccess)
}

func aSubscriptionOfASourceNeedsAReaderOrAService(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	target := faucet.SourceTarget(src.ID)
	r.login(5, "octocat")
	r.login(9, "hubot")
	_, err := r.subscribe("octocat", "o", target)
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess, "nobody reads a new source")
	r.allow(src, 5, "octocat")
	r.mustSubscribe("octocat", "o", target)
	_, err = r.subscribe("hubot", "h", target)
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess)
	r.mustSubscribe("svc:ci", "s", target)

	r.login(6, "octocat")
	_, err = r.subscribe("octocat", "later", target)
	require.ErrorIs(t, err, faucet.ErrNoSourceAccess, "a later holder of a reader's login is no reader")
}

func denySourceReaderEndsTheUsersSubscriptionsUnderAnyLogin(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src, other := r.add("notes"), r.add("security")
	for id, login := range map[int64]string{5: "octocat", 9: "hubot"} {
		r.login(id, login)
		r.allow(src, id, login)
		r.allow(other, id, login)
	}
	r.mustSubscribe("octocat", "before", faucet.SourceTarget(src.ID))
	r.login(5, "octocat-2")
	r.login(6, "octocat")
	r.allow(src, 6, "octocat")
	r.mustSubscribe("octocat", "later", faucet.SourceTarget(src.ID))
	r.mustSubscribe("octocat-2", "after", faucet.SourceTarget(src.ID))
	r.mustSubscribe("octocat-2", "other", faucet.SourceTarget(other.ID))
	r.mustSubscribe("hubot", "h", faucet.SourceTarget(src.ID))
	r.mustSubscribe("svc:ci", "s", faucet.SourceTarget(src.ID))

	denied, ended, err := s.DenySourceReader(r.ctx, src.ID, 5)
	require.NoError(t, err)
	require.True(t, denied)
	require.EqualValues(t, 2, ended)
	r.send(src)
	require.ElementsMatch(t, []string{"hubot", "svc:ci", "octocat"}, r.live(), "the later holder of the login is another reader")
	r.send(other)
	require.ElementsMatch(t, []string{"hubot", "svc:ci", "octocat", "octocat-2"}, r.live(), "the other source keeps its reader")
}

func aReplacedKeyComesBackOnlyByUse(t *testing.T, s SourceStore) {
	ctx := context.Background()
	requireKeys := func(want ...string) {
		t.Helper()
		keys, err := s.SourceKeys(ctx)
		require.NoError(t, err)
		names := []string{}
		for _, key := range keys {
			require.WithinDuration(t, subscriptionBase, key.PublishedAt, 0)
			names = append(names, string(key.PublicKey))
		}
		require.Equal(t, append([]string{}, want...), names)
	}
	publish := func(key string) {
		t.Helper()
		require.NoError(t, s.PublishSourceKey(ctx, []byte(key), subscriptionBase))
	}
	requireKeys()
	require.Error(t, s.PublishSourceKey(ctx, nil, subscriptionBase))
	publish("first")
	publish("first")
	requireKeys("first")
	publish("second")
	publish("first")
	requireKeys("second", "first")
	require.NoError(t, s.UseSourceKey(ctx, []byte("first")))
	requireKeys("first", "second")
	publish("second")
	requireKeys("first", "second")
	publish("third")
	requireKeys("third", "first", "second")
	require.ErrorIs(t, s.UseSourceKey(ctx, []byte("fourth")), faucet.ErrUnknownSourceKey)
	requireKeys("third", "first", "second")
}

func sealedSecret(name string) faucet.SealedSourceSecret {
	return faucet.SealedSourceSecret{PublicKey: []byte("key"), Sealed: []byte(name)}
}

// secretsAt returns the sealed bytes of the secrets that count at now.
func (r *sourceRig) secretsAt(src faucet.Source, now time.Time) []string {
	r.t.Helper()
	secrets, err := r.store.SourceSecrets(r.ctx, src.ID, now)
	require.NoError(r.t, err)
	names := []string{}
	for i, secret := range secrets {
		require.Equal(r.t, i == 0, secret.ExpiresAt.IsZero(), "only the newest secret has no end")
		require.Equal(r.t, []byte("key"), secret.PublicKey)
		names = append(names, string(secret.Sealed))
	}
	return names
}

func aRotatedSecretCountsUntilItsEnd(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src := r.add("notes")
	require.Empty(t, r.secretsAt(src, subscriptionBase))
	set := func(name string, after, keep time.Duration) {
		t.Helper()
		require.NoError(t, s.SetSourceSecret(r.ctx, src.ID, sealedSecret(name), subscriptionBase.Add(after), keep))
	}
	set("a", 0, 24*time.Hour)
	require.Equal(t, []string{"a"}, r.secretsAt(src, subscriptionBase))
	set("b", time.Hour, 24*time.Hour)
	set("c", 2*time.Hour, 24*time.Hour)
	require.Equal(t, []string{"c", "b", "a"}, r.secretsAt(src, subscriptionBase.Add(2*time.Hour)), "a second rotation ends no secret early")
	require.Equal(t, []string{"c", "b"}, r.secretsAt(src, subscriptionBase.Add(25*time.Hour)))
	require.Equal(t, []string{"c"}, r.secretsAt(src, subscriptionBase.Add(26*time.Hour)))
	set("d", 3*time.Hour, 0)
	require.Equal(t, []string{"d"}, r.secretsAt(src, subscriptionBase.Add(3*time.Hour)), "no other secret counts")
	secrets, err := s.SourceSecrets(r.ctx, src.ID, subscriptionBase.Add(3*time.Hour))
	require.NoError(t, err)
	require.WithinDuration(t, subscriptionBase.Add(3*time.Hour), secrets[0].AddedAt, 0)
}

func secretsBelongToOneSourceAndGoWithIt(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src, other := r.add("notes"), r.add("scans")
	require.NoError(t, s.SetSourceSecret(r.ctx, src.ID, sealedSecret("a"), subscriptionBase, 0))
	require.NoError(t, s.SetSourceSecret(r.ctx, other.ID, sealedSecret("b"), subscriptionBase, 0))
	require.Error(t, s.SetSourceSecret(r.ctx, src.ID, faucet.SealedSourceSecret{}, subscriptionBase, 0))
	require.Equal(t, []string{"a"}, r.secretsAt(src, subscriptionBase))
	require.Equal(t, []string{"b"}, r.secretsAt(other, subscriptionBase))

	_, err := s.RemoveSource(r.ctx, src.ID)
	require.NoError(t, err)
	require.Empty(t, r.secretsAt(src, subscriptionBase))
	require.ErrorIs(t, s.SetSourceSecret(r.ctx, src.ID, sealedSecret("c"), subscriptionBase, 0), faucet.ErrUnknownSource)
	require.Empty(t, r.secretsAt(r.add("notes"), subscriptionBase), "a later source of the name starts with none")
}

func purgeSourceSecretsDeletesTheEndedOnesOfEverySource(t *testing.T, s SourceStore) {
	r := newSourceRig(t, s)
	src, other := r.add("notes"), r.add("scans")
	for _, to := range []faucet.Source{src, other} {
		require.NoError(t, s.SetSourceSecret(r.ctx, to.ID, sealedSecret("a"), subscriptionBase, time.Hour))
		require.NoError(t, s.SetSourceSecret(r.ctx, to.ID, sealedSecret("b"), subscriptionBase, time.Hour))
	}
	purge := func(after time.Duration) int64 {
		t.Helper()
		deleted, err := s.PurgeSourceSecrets(r.ctx, subscriptionBase.Add(after))
		require.NoError(t, err)
		return deleted
	}
	require.Zero(t, purge(time.Hour-time.Second))
	require.Equal(t, []string{"b", "a"}, r.secretsAt(src, subscriptionBase))
	require.Equal(t, int64(2), purge(time.Hour))
	require.Equal(t, []string{"b"}, r.secretsAt(src, subscriptionBase), "the ended secret is deleted, not only hidden")
	require.Equal(t, []string{"b"}, r.secretsAt(other, subscriptionBase))
	require.Zero(t, purge(1000*time.Hour), "a current secret has no end")
}
