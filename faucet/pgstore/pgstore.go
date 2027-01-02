// Package pgstore implements faucet.Store on Postgres.
package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore/database"
)

// eventsLockKey is the FNV-1a 64-bit hash of "faucet_events", read as an int64.
// Every writer of faucet_events must take this advisory lock first.
const eventsLockKey int64 = 1664114494957747203

var _ faucet.Store = (*Store)(nil)

type Store struct {
	db *sql.DB
	q  *database.Queries
}

// New returns a Store that uses db. The schema must already be migrated.
func New(db *sql.DB) *Store {
	return &Store{db: db, q: database.New(db)}
}

// endedBy makes the error of a call that its context cut short wrap the context
// error. lib/pq ends such a query with the server's cancel error, which wraps
// neither context.Canceled nor context.DeadlineExceeded, and the callers tell
// the end of their own run from a store failure by those two.
// It wraps any error after the end, because a cancel can also fail a call with
// driver.ErrBadConn or sql.ErrTxDone, and a narrower test would report those as
// store failures. A real failure at the same instant then reads as incomplete.
// The next run reports it only if the failure lasts.
func endedBy(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil || xerrors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w: %w", ctx.Err(), err)
}

// MemberSyncTime uses the same clock as received_at so host clock skew
// cannot make an otherwise fresh roster appear to be from the future.
func (s *Store) MemberSyncTime(ctx context.Context) (time.Time, error) {
	at, err := s.q.MemberSyncTime(ctx)
	return at, endedBy(ctx, err)
}

// SaveMembers publishes the whole roster of an organization. A refresh
// checked no later than the one already stored leaves it in place.
func (s *Store) SaveMembers(ctx context.Context, orgID int64, checkedAt time.Time, ids []int64) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if orgID <= 0 {
		return xerrors.New("organization ID must be positive")
	}
	for _, id := range ids {
		if id <= 0 {
			return xerrors.New("member ID must be positive")
		}
	}
	if err := s.q.SaveMembers(ctx, database.SaveMembersParams{OrgID: orgID, CheckedAt: checkedAt, Ids: ids}); err != nil {
		return xerrors.Errorf("save members: %w", err)
	}
	return nil
}

// InsertEvent stores ev in one transaction that holds eventsLockKey until it
// commits. Sequence values are therefore handed out and committed in the same
// order, so a reader that sees ID n has seen every lower ID that will commit.
// The row's time is taken at the insert, under the lock, and not by the
// column default at the start of the transaction, so a higher ID never carries
// an earlier time and PositionAt returns a prefix of each line.
func (s *Store) InsertEvent(ctx context.Context, ev faucet.Event) (_ faucet.Event, _ bool, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := ev.Validate(); err != nil {
		return faucet.Event{}, false, xerrors.Errorf("validate event: %w", err)
	}
	// pq.Array encodes a nil slice as NULL, which the NOT NULL column rejects.
	prs := ev.PRs
	if prs == nil {
		prs = []int32{}
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return faucet.Event{}, false, xerrors.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)

	// Before eventsLockKey: an insert that waited for a change of its source
	// with the events locked would hold up every other sender.
	if ev.SourceID > 0 {
		if err := shareSource(ctx, q, ev.SourceID); err != nil {
			return faucet.Event{}, false, err
		}
	}
	if err := q.LockEvents(ctx, eventsLockKey); err != nil {
		return faucet.Event{}, false, xerrors.Errorf("lock events: %w", err)
	}
	row, err := q.InsertEvent(ctx, database.InsertEventParams{
		Source:     ev.Source,
		SourceID:   ev.SourceID,
		DeliveryID: ev.DeliveryKey(),
		Type:       ev.Type,
		RepoID:     ev.RepoID,
		OwnerID:    ev.OwnerID,
		RepoName:   ev.RepoName,
		Prs:        prs,
		HeadSha:    ev.HeadSHA,
		Data:       string(ev.Data),
	})
	inserted := true
	if xerrors.Is(err, sql.ErrNoRows) {
		inserted = false
		row, err = q.GetEventByDelivery(ctx, ev.DeliveryKey())
	}
	if err != nil {
		return faucet.Event{}, false, xerrors.Errorf("insert event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return faucet.Event{}, false, xerrors.Errorf("commit: %w", err)
	}
	return toEvent(row), inserted, nil
}

func (s *Store) EventsAfter(ctx context.Context, afterID int64, limit int32) (_ []faucet.Event, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if limit <= 0 {
		return nil, xerrors.Errorf("limit must be positive, got %d", limit)
	}
	rows, err := s.q.EventsAfter(ctx, database.EventsAfterParams{AfterID: afterID, RowLimit: limit})
	if err != nil {
		return nil, xerrors.Errorf("select events: %w", err)
	}
	events := make([]faucet.Event, len(rows))
	for i, row := range rows {
		events[i] = toEvent(row)
	}
	return events, nil
}

// PollEvents runs one statement, so the page and the head of the line that it
// reports share a snapshot. The head is read in the same statement as the
// page because positions become visible in commit order: every position at or
// below it that will ever exist is already visible, so a cursor set to it
// cannot skip an event.
func (s *Store) PollEvents(ctx context.Context, q faucet.PollQuery) (_ faucet.PollPage, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := q.Validate(); err != nil {
		return faucet.PollPage{}, xerrors.Errorf("validate poll query: %w", err)
	}
	f, err := filterParams(q.EventFilter)
	if err != nil {
		return faucet.PollPage{}, err
	}
	through := q.Through
	if through == 0 {
		through = math.MaxInt64
	}
	rows, err := s.q.PollLine(ctx, database.PollLineParams{
		TargetKind:   f.kind,
		RepoID:       f.repoID,
		OwnerID:      f.ownerID,
		SourceID:     f.sourceID,
		After:        int64(q.After),
		Through:      int64(through),
		RepoIds:      f.repoIDs,
		RepoNames:    f.repoNames,
		Types:        f.types,
		HeadSha:      f.headSHA,
		Pr:           f.pr,
		Fields:       f.fields,
		MemberOrgID:  f.membership.OrgID,
		MemberAuthor: f.membership.Author,
		MemberSender: f.membership.Sender,
		RowLimit:     q.Limit,
	})
	if err != nil {
		return faucet.PollPage{}, xerrors.Errorf("poll events: %w", err)
	}
	if len(rows) == 0 {
		return faucet.PollPage{}, xerrors.New("poll events: statement returned no head row")
	}
	page := faucet.PollPage{Next: faucet.Position(min(rows[0].Head, int64(through))), PurgedThrough: faucet.Position(rows[0].PurgedThrough)}
	for _, row := range rows {
		if row.ID.Valid {
			page.Events = append(page.Events, eventOf(row))
		}
	}
	if len(page.Events) == int(q.Limit) {
		page.Next = q.Target.PositionOf(page.Events[len(page.Events)-1])
	}
	return page, nil
}

// ScanEvents runs one statement, so the page and the head ID it reports share
// a snapshot. The head ID is read in the same statement as the page because
// IDs become visible in commit order: every ID at or below it that will ever
// exist is already visible, so a read position set to it cannot skip an
// event.
func (s *Store) ScanEvents(ctx context.Context, q faucet.ScanQuery) (_ faucet.ScanPage, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := q.Validate(); err != nil {
		return faucet.ScanPage{}, xerrors.Errorf("validate scan query: %w", err)
	}
	f, err := filterParams(q.EventFilter)
	if err != nil {
		return faucet.ScanPage{}, err
	}
	through := q.Through
	if through == 0 {
		through = math.MaxInt64
	}
	rows, err := s.q.ScanEvents(ctx, database.ScanEventsParams{
		TargetKind:   f.kind,
		RepoID:       f.repoID,
		OwnerID:      f.ownerID,
		SourceID:     f.sourceID,
		RepoIds:      f.repoIDs,
		RepoNames:    f.repoNames,
		AfterID:      q.After,
		Types:        f.types,
		HeadSha:      f.headSHA,
		Pr:           f.pr,
		Fields:       f.fields,
		MemberOrgID:  f.membership.OrgID,
		MemberAuthor: f.membership.Author,
		MemberSender: f.membership.Sender,
		RowLimit:     q.Limit,
		Through:      through,
	})
	if err != nil {
		return faucet.ScanPage{}, xerrors.Errorf("scan events: %w", err)
	}
	if len(rows) == 0 {
		return faucet.ScanPage{}, xerrors.New("scan events: statement returned no head row")
	}

	page := faucet.ScanPage{Next: max(min(rows[0].Head, through), q.After), PurgedThrough: rows[0].PurgedThrough}
	for _, row := range rows {
		if row.ID.Valid {
			page.EventIDs = append(page.EventIDs, row.ID.Int64)
		}
	}
	if len(page.EventIDs) == int(q.Limit) {
		page.Next = page.EventIDs[len(page.EventIDs)-1]
	}
	return page, nil
}

// readFilter is a faucet.EventFilter as the read statements take it.
type readFilter struct {
	kind                      string
	repoID, ownerID, sourceID int64
	// repoIDs and repoNames are the repositories of the filter: those with an
	// ID, and the names of the others.
	repoIDs    []int64
	repoNames  []string
	types      []string
	headSHA    string
	pr         int32
	fields     string
	membership faucet.MembershipFilter
}

func filterParams(f faucet.EventFilter) (readFilter, error) {
	filters := make([]fieldFilter, len(f.Fields))
	for i, field := range f.Fields {
		filters[i] = fieldFilter(field)
	}
	fields, err := json.Marshal(filters)
	if err != nil {
		return readFilter{}, xerrors.Errorf("encode field filters: %w", err)
	}
	repoIDs, repoNames := []int64{}, []string{}
	for name, id := range f.Repos {
		if id > 0 {
			repoIDs = append(repoIDs, id)
		} else {
			repoNames = append(repoNames, name)
		}
	}
	return readFilter{
		membership: f.Membership,
		kind:       string(f.Target.Kind()),
		repoID:     f.Target.RepoID(),
		ownerID:    f.Target.OwnerID(),
		sourceID:   f.Target.SourceID(),
		repoIDs:    repoIDs,
		repoNames:  repoNames,
		// lib/pq sends a nil slice as NULL, which makes the type filter match nothing.
		types:   nonNil(f.Types),
		headSHA: f.HeadSHA,
		pr:      f.PR,
		fields:  string(fields),
	}, nil
}

// fieldFilter is the JSON of a faucet.FieldFilter that PollEvents reads with
// jsonb_to_recordset. A null list there matches nothing, as an empty one does,
// and a null ignore_case compares the case.
type fieldFilter struct {
	Field      string   `json:"field"`
	Values     []string `json:"matches"`
	Types      []string `json:"types"`
	IgnoreCase bool     `json:"ignore_case"`
}

func (s *Store) PositionAt(ctx context.Context, target faucet.Target, t time.Time) (_ faucet.Position, err error) {
	defer func() { err = endedBy(ctx, err) }()
	p, err := s.q.PositionAt(ctx, database.PositionAtParams{TargetKind: string(target.Kind()), RepoID: target.RepoID(), OwnerID: target.OwnerID(), SourceID: target.SourceID(), Before: t})
	if err != nil {
		return 0, xerrors.Errorf("select position: %w", err)
	}
	return faucet.Position(p), nil
}

func (s *Store) StartSubscription(ctx context.Context, q faucet.StartQuery) (_ faucet.Start, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := q.Validate(); err != nil {
		return faucet.Start{}, xerrors.Errorf("validate start: %w", err)
	}
	var cursor sql.NullInt64
	if q.Cursor != nil {
		cursor = sql.NullInt64{Int64: int64(*q.Cursor), Valid: true}
	}
	row, err := s.q.StartSubscription(ctx, database.StartSubscriptionParams{
		TargetKind: string(q.Target.Kind()), RepoID: q.Target.RepoID(), OwnerID: q.Target.OwnerID(), SourceID: q.Target.SourceID(),
		Since:  sql.NullTime{Time: q.Since, Valid: !q.Since.IsZero()},
		Cursor: cursor,
	})
	if err != nil {
		return faucet.Start{}, xerrors.Errorf("select start: %w", err)
	}
	return faucet.Start{Position: faucet.Position(row.Position), After: row.After, Truncated: row.Truncated}, nil
}

// Purge deletes the old events and raises the mark in one transaction. A
// trigger of the delete raises the purge marks of the lines. The mark is the
// highest ID the same statement deleted, so it is exact whatever
// inserts run alongside: an insert that the statement's snapshot cannot see is
// not deleted and gets an ID above every ID the snapshot can see. Purge does
// not take eventsLockKey, so an insert of a new delivery does not wait for a
// large delete. An insert of a delivery ID that the purge is deleting does wait
// for the purge to commit, and it holds eventsLockKey meanwhile, so the inserts
// behind it wait too. Only a redelivery of an event older than the retention
// does that. Purge locks the mark row first, so concurrent purges queue up
// instead of deadlocking.
func (s *Store) Purge(ctx context.Context, before time.Time) (_ faucet.PurgeResult, err error) {
	defer func() { err = endedBy(ctx, err) }()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return faucet.PurgeResult{}, xerrors.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)

	if err := q.LockPurgeMark(ctx); err != nil {
		return faucet.PurgeResult{}, xerrors.Errorf("lock purge mark: %w", err)
	}
	if _, err := q.AdvanceSubscriptionsThatLostNothing(ctx, before); err != nil {
		return faucet.PurgeResult{}, xerrors.Errorf("advance subscriptions that lose nothing: %w", err)
	}
	deleted, err := q.DeleteEventsBefore(ctx, before)
	if err != nil {
		return faucet.PurgeResult{}, xerrors.Errorf("delete events: %w", err)
	}
	mark, err := q.RaisePurgeMark(ctx, deleted.MaxID)
	if err != nil {
		return faucet.PurgeResult{}, xerrors.Errorf("raise purge mark: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return faucet.PurgeResult{}, xerrors.Errorf("commit: %w", err)
	}
	return faucet.PurgeResult{Deleted: deleted.Deleted, PurgedThrough: mark}, nil
}

// UpsertSubscription takes a lock per principal, so two subscribes of one
// principal cannot both pass the limit. It deletes the principal's expired
// rows first, so a lapsed subscription is replaced whole and does not count
// against the limit.
func (s *Store) UpsertSubscription(ctx context.Context, sub faucet.Subscription, now time.Time, maxLive int) (_ faucet.Subscription, err error) {
	defer func() { err = endedBy(ctx, err) }()
	return s.upsertSubscriptionChecked(ctx, sub, now, maxLive, nil)
}

// upsertSubscriptionChecked runs check, when it is not nil, in the transaction of
// the upsert, after the principal's limit passed and before the write.
func (s *Store) upsertSubscriptionChecked(ctx context.Context, sub faucet.Subscription, now time.Time, maxLive int, check func(*database.Queries) error) (faucet.Subscription, error) {
	if maxLive <= 0 {
		return faucet.Subscription{}, xerrors.Errorf("max live subscriptions must be positive, got %d", maxLive)
	}
	if err := sub.Validate(now); err != nil {
		return faucet.Subscription{}, xerrors.Errorf("validate subscription: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return faucet.Subscription{}, xerrors.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)

	if err := q.LockSubscriptions(ctx, sub.Principal); err != nil {
		return faucet.Subscription{}, xerrors.Errorf("lock subscriptions: %w", err)
	}
	// Revocation locks the client before deleting subscriptions. Take
	// the locks in that order even if an expired row needs cleaning up.
	if err := s.checkMembershipGrants(ctx, q, sub); err != nil {
		if xerrors.Is(err, faucet.ErrNoAccess) {
			return endRevokedMembership(ctx, tx, q, sub, now)
		}
		return faucet.Subscription{}, err
	}
	if sub.Target.SourceID() > 0 {
		if err := checkSourceAccess(ctx, q, sub); err != nil {
			return faucet.Subscription{}, err
		}
	}
	if err := q.DeleteExpiredSubscriptionsOf(ctx, database.DeleteExpiredSubscriptionsOfParams{Principal: sub.Principal, Now: now}); err != nil {
		return faucet.Subscription{}, xerrors.Errorf("delete expired subscriptions: %w", err)
	}
	others, err := q.CountOtherSubscriptions(ctx, database.CountOtherSubscriptionsParams{Principal: sub.Principal, KeyHash: sub.KeyHash[:]})
	if err != nil {
		return faucet.Subscription{}, xerrors.Errorf("count subscriptions: %w", err)
	}
	if others >= int64(maxLive) {
		return faucet.Subscription{}, faucet.ErrSubscriptionLimit
	}
	if check != nil {
		if err := check(q); err != nil {
			return faucet.Subscription{}, err
		}
	}
	row, err := q.UpsertSubscription(ctx, database.UpsertSubscriptionParams{
		KeyHash:             sub.KeyHash[:],
		Principal:           sub.Principal,
		CallbackUrl:         sub.CallbackURL,
		EventType:           sub.EventType,
		EventTypes:          sub.EventTypes,
		Arguments:           string(sub.Arguments),
		TargetKind:          string(sub.Target.Kind()),
		RepoID:              sub.Target.RepoID(),
		OwnerID:             sub.Target.OwnerID(),
		SourceID:            sub.Target.SourceID(),
		SecretEnc:           sub.SecretEnc,
		Cursor:              sub.Cursor,
		Position:            int64(sub.Position),
		Now:                 now,
		ExpiresAt:           sub.ExpiresAt,
		PreviousSecretUntil: sql.NullTime{Time: now.Add(sub.RotationGrace), Valid: sub.RotationGrace > 0},
	})
	if err != nil {
		return faucet.Subscription{}, xerrors.Errorf("upsert subscription: %w", err)
	}
	names, ids := repoLists(sub.Repos)
	if err := q.RecordSubscriptionRepos(ctx, database.RecordSubscriptionReposParams{
		KeyHash: sub.KeyHash[:], Principal: sub.Principal, Names: names, RepoIds: ids, UsedAt: now,
	}); err != nil {
		return faucet.Subscription{}, xerrors.Errorf("record the repositories of the subscription: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return faucet.Subscription{}, xerrors.Errorf("commit: %w", err)
	}
	return toSubscription(row)
}

// DeleteSubscription implements faucet.Store.
func (s *Store) DeleteSubscription(ctx context.Context, principal string, key faucet.SubscriptionKeyHash) (_ bool, err error) {
	defer func() { err = endedBy(ctx, err) }()
	var deleted int64
	err = s.inTx(ctx, func(q *database.Queries) error {
		if deleted, err = q.DeleteSubscription(ctx, database.DeleteSubscriptionParams{KeyHash: key[:], Principal: principal}); err != nil {
			return xerrors.Errorf("delete subscription: %w", err)
		}
		return forgetRepos(ctx, q, principal, key)
	})
	if err != nil {
		return false, err
	}
	return deleted > 0, nil
}

// DeleteLiveSubscription implements faucet.Store.
func (s *Store) DeleteLiveSubscription(ctx context.Context, principal string, key faucet.SubscriptionKeyHash, now time.Time) (_ faucet.Subscription, _ bool, err error) {
	defer func() { err = endedBy(ctx, err) }()
	var row database.FaucetSubscription
	found := true
	err = s.inTx(ctx, func(q *database.Queries) error {
		row, err = q.DeleteLiveSubscription(ctx, database.DeleteLiveSubscriptionParams{KeyHash: key[:], Principal: principal, Now: now})
		switch {
		case xerrors.Is(err, sql.ErrNoRows):
			found = false
		case err != nil:
			return xerrors.Errorf("delete live subscription: %w", err)
		}
		return forgetRepos(ctx, q, principal, key)
	})
	if err != nil || !found {
		return faucet.Subscription{}, false, err
	}
	deleted, err := toSubscription(row)
	if err != nil {
		return faucet.Subscription{}, false, xerrors.Errorf("the subscription was deleted and its row does not decode: %w", err)
	}
	return deleted, true, nil
}

// forgetRepos deletes the repositories that the names of principal's
// subscription of key meant.
func forgetRepos(ctx context.Context, q *database.Queries, principal string, key faucet.SubscriptionKeyHash) error {
	if err := q.DeleteSubscriptionRepos(ctx, database.DeleteSubscriptionReposParams{KeyHash: key[:], Principal: principal}); err != nil {
		return xerrors.Errorf("delete the repositories of the subscription: %w", err)
	}
	return nil
}

// DeleteSubscriptionsOf implements faucet.Store. A subscription's
// deliveries go with it on the foreign key, and its gap lives on its row.
func (s *Store) DeleteSubscriptionsOf(ctx context.Context, principal string) (_ int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	var deleted int64
	err = s.inTx(ctx, func(q *database.Queries) error {
		if deleted, err = q.DeleteSubscriptionsOf(ctx, principal); err != nil {
			return xerrors.Errorf("delete the subscriptions of a principal: %w", err)
		}
		if err := q.DeleteSubscriptionReposOf(ctx, principal); err != nil {
			return xerrors.Errorf("delete the repositories of the subscriptions of a principal: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) DeleteExpiredSubscriptions(ctx context.Context, now time.Time) (_ int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	deleted, err := s.q.DeleteExpiredSubscriptions(ctx, now)
	if err != nil {
		return 0, xerrors.Errorf("delete expired subscriptions: %w", err)
	}
	return deleted, nil
}

func (s *Store) ClearExpiredPreviousSecrets(ctx context.Context, now time.Time) (_ int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	cleared, err := s.q.ClearExpiredPreviousSecrets(ctx, now)
	if err != nil {
		return 0, xerrors.Errorf("clear expired previous secrets: %w", err)
	}
	return cleared, nil
}

func toSubscription(row database.FaucetSubscription) (faucet.Subscription, error) {
	key, err := toKeyHash(row.KeyHash)
	if err != nil {
		return faucet.Subscription{}, err
	}
	target, err := toTarget(row.TargetKind, row.RepoID, row.OwnerID, row.SourceID)
	if err != nil {
		return faucet.Subscription{}, err
	}
	return faucet.Subscription{
		KeyHash:             key,
		Principal:           row.Principal,
		CallbackURL:         row.CallbackUrl,
		EventType:           row.EventType,
		EventTypes:          row.EventTypes,
		Arguments:           row.Arguments,
		Target:              target,
		SecretEnc:           row.SecretEnc,
		PreviousSecretEnc:   row.PreviousSecretEnc,
		PreviousSecretUntil: row.PreviousSecretUntil.Time,
		Cursor:              row.Cursor,
		Position:            faucet.Position(row.Position),
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
		ExpiresAt:           row.ExpiresAt,
		Status: faucet.DeliveryStatus{
			LastDeliveryAt: row.LastDeliveryAt.Time,
			LastError:      faucet.CallbackReason(row.LastError.String),
			FailedSince:    row.FailedSince.Time,
		},
	}, nil
}

func eventOf(row database.PollLineRow) faucet.Event {
	return faucet.Event{
		ID:             row.ID.Int64,
		Source:         row.Source.String,
		SourceID:       row.SourceID.Int64,
		DeliveryID:     deliveryID(row.DeliveryID.String, row.SourceID.Int64),
		Type:           row.Type.String,
		RepoID:         row.RepoID.Int64,
		OwnerID:        row.OwnerID.Int64,
		RepoName:       row.RepoName.String,
		PRs:            row.Prs,
		HeadSHA:        row.HeadSha.String,
		Data:           row.Data,
		ReceivedAt:     row.ReceivedAt.Time,
		RepoPosition:   faucet.Position(row.RepoSeq.Int64),
		OwnerPosition:  faucet.Position(row.OwnerSeq.Int64),
		SourcePosition: faucet.Position(row.SourceSeq.Int64),
		AllPosition:    allPosition(row.ID.Int64, row.AllOffset.Int64, row.SourceID.Int64),
	}
}

func toEvent(row database.FaucetEvent) faucet.Event {
	return faucet.Event{
		ID:             row.ID,
		Source:         row.Source,
		SourceID:       row.SourceID,
		DeliveryID:     deliveryID(row.DeliveryID, row.SourceID),
		Type:           row.Type,
		RepoID:         row.RepoID,
		OwnerID:        row.OwnerID,
		RepoName:       row.RepoName,
		PRs:            row.Prs,
		HeadSHA:        row.HeadSha.String,
		Data:           row.Data,
		ReceivedAt:     row.ReceivedAt,
		RepoPosition:   faucet.Position(row.RepoSeq.Int64),
		OwnerPosition:  faucet.Position(row.OwnerSeq.Int64),
		SourcePosition: faucet.Position(row.SourceSeq.Int64),
		AllPosition:    allPosition(row.ID, row.AllOffset, row.SourceID),
	}
}

// deliveryID is the delivery ID that Event.DeliveryKey made key from.
func deliveryID(key string, sourceID int64) string {
	if sourceID == 0 {
		return key
	}
	return strings.TrimPrefix(key, faucet.SourceKeyPrefix(sourceID))
}

// allPosition is the place on the line of the all target of the event with
// this ID, and 0 for a source's event, which has none.
func allPosition(id, offset, sourceID int64) faucet.Position {
	if sourceID > 0 {
		return 0
	}
	return faucet.Position(id - offset)
}

func toTarget(kind string, repoID, ownerID, sourceID int64) (faucet.Target, error) {
	target, err := faucet.ParseTarget(kind, repoID, ownerID, sourceID)
	if err != nil {
		return faucet.Target{}, xerrors.Errorf("stored target: %w", err)
	}
	return target, nil
}
