// Package faucet turns GitHub webhooks into events that agents can wait for.
package faucet

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"golang.org/x/xerrors"
)

// Event is one stored GitHub webhook, already normalized, or one webhook of a
// source, as its sender wrote it.
type Event struct {
	// ID is assigned by the store. It counts the events of every target and
	// source, so no caller may see it.
	ID int64
	// Source is "github", or the name of the webhook source.
	Source string
	// SourceID is the ID of the webhook source, and 0 for a GitHub event. An
	// event of a source names no repository and no owner.
	SourceID int64
	// DeliveryID is the X-GitHub-Delivery header, or the webhook-id header of
	// a source's sender. It is unique among the events of GitHub and among
	// those of each source.
	DeliveryID string
	// Type is the normalized event type, for example "ci.run_completed".
	Type   string
	RepoID int64
	// OwnerID is the GitHub ID of the repository's owner, and RepoName its
	// full name, owner/name, as the delivery wrote it. An event stored before
	// faucet recorded them, or of a payload that names none, has 0 and "".
	OwnerID  int64
	RepoName string
	PRs      []int32
	// HeadSHA is empty when the event carries none.
	HeadSHA string
	Data    json.RawMessage
	// ReceivedAt is assigned by the store.
	ReceivedAt time.Time
	// RepoPosition and OwnerPosition are the event's places on the line of its
	// repository and on the line of its owner, which it lacks (0) when
	// OwnerID is 0. SourcePosition is the event's place on the line of its
	// source, and AllPosition a GitHub event's place on the line of the all
	// target. An event of a source has a SourcePosition and no other. The
	// store assigns them.
	RepoPosition   Position
	OwnerPosition  Position
	SourcePosition Position
	AllPosition    Position
}

// Validate checks the fields a caller supplies to Store.InsertEvent.
// ID, ReceivedAt and the positions are ignored because the store assigns them.
//
// Validate accepts any valid JSON without NUL characters. Postgres jsonb
// rejects a few other values, such as numbers beyond the float64 range or lone
// UTF-16 surrogates. Data built with encoding/json never contains them, and
// InsertEvent returns the database error if a caller sends one anyway.
func (e Event) Validate() error {
	switch {
	case e.Source == "":
		return xerrors.New("source is required")
	case e.DeliveryID == "":
		return xerrors.New("delivery ID is required")
	case e.Type == "":
		return xerrors.New("type is required")
	case e.SourceID < 0:
		return xerrors.New("source ID must not be negative")
	case e.SourceID > 0 && (e.RepoID != 0 || e.OwnerID != 0 || e.RepoName != "" || len(e.PRs) > 0 || e.HeadSHA != ""):
		return xerrors.New("an event of a webhook source names no repository, owner, pull request or commit")
	case e.SourceID == 0 && e.RepoID <= 0:
		return xerrors.New("repo ID must be positive")
	case e.OwnerID < 0:
		return xerrors.New("owner ID must not be negative")
	case e.SourceID == 0 && strings.HasPrefix(e.DeliveryID, sourceKeyPrefix):
		return errReservedDeliveryID
	case len(e.Data) == 0:
		return xerrors.New("data is required")
	case !json.Valid(e.Data):
		return xerrors.New("data is not valid JSON")
	}
	var v any
	if err := json.Unmarshal(e.Data, &v); err != nil {
		return xerrors.Errorf("decode data: %w", err)
	}
	if hasNUL(v) {
		// Postgres jsonb rejects U+0000 in any string.
		return xerrors.New("data contains a NUL character")
	}
	return nil
}

// EventFilter selects the events one reader wants to see.
type EventFilter struct {
	Target Target
	// Repos limits the result to events of these repositories. Empty means no
	// limit.
	Repos NamedRepos
	// Types limits the result to these event types. Empty means every type.
	Types []string
	// HeadSHA limits the result to events with this head SHA. Empty means no limit.
	HeadSHA string
	// PR limits the result to events that mention this pull request number.
	// Zero means no limit.
	PR int32
	// Fields limits the result to events that pass every filter.
	Fields []FieldFilter
	// A nonzero Membership requires a private observation made at receipt.
	Membership MembershipFilter
}

// MembershipFilter requires every selected role to have been a member of
// OrgID at receipt. A missing or stale roster never matches. Never read a
// membership decision from Event.Data or add it to the payload.
type MembershipFilter struct {
	OrgID  int64 `json:"org_id"`
	Author bool  `json:"author,omitempty"`
	Sender bool  `json:"sender,omitempty"`
}

func (m MembershipFilter) Validate() error {
	if m.OrgID <= 0 || (!m.Author && !m.Sender) {
		return xerrors.New("a membership filter needs an organization ID and an author or sender")
	}
	return nil
}

// Validate checks the fields of a filter.
func (f EventFilter) Validate() error {
	switch {
	case f.Target.Validate() != nil:
		return xerrors.Errorf("target: %w", f.Target.Validate())
	case f.PR < 0:
		return xerrors.New("pr must not be negative")
	case slices.ContainsFunc(f.Fields, func(f FieldFilter) bool { return f.Field == "author_member_of" || f.Field == "sender_member_of" }):
		return xerrors.New("membership is not a public field filter")
	case slices.ContainsFunc(f.Fields, func(f FieldFilter) bool { return f.Field == "" }):
		return xerrors.New("a field filter must name a field")
	case f.Membership != (MembershipFilter{}):
		return f.Membership.Validate()
	}
	return nil
}

// PollQuery reads one page of the line of its Target, for a caller of that
// target.
type PollQuery struct {
	EventFilter
	// After is the cursor: only events at positions above After are returned.
	After Position
	// Limit is the page size. It must be positive.
	Limit int32
	// Through, when positive, limits the result to events at positions at or
	// below Through, so a read looks at no more than Through - After events of
	// the Target however few of them match. Zero means no limit.
	Through Position
}

// Validate checks the fields a caller supplies to Store.PollEvents.
func (q PollQuery) Validate() error {
	return validateRead(q.EventFilter, int64(q.After), int64(q.Through), q.Limit)
}

// ScanQuery reads the events of a subscription by event ID, as the delivery
// scan keeps its read position.
type ScanQuery struct {
	EventFilter
	// After is the read position: only events with ID > After are returned.
	After int64
	// Limit is the page size. It must be positive.
	Limit int32
	// Through, when positive, limits the result to events with ID <= Through,
	// so a read looks at no more than Through - After IDs however few of them
	// match or belong to the Target. Zero means no limit.
	Through int64
}

// Validate checks the fields a caller supplies to Store.ScanEvents.
func (q ScanQuery) Validate() error {
	return validateRead(q.EventFilter, q.After, q.Through, q.Limit)
}

func validateRead(f EventFilter, after, through int64, limit int32) error {
	switch {
	case f.Validate() != nil:
		return f.Validate()
	case limit <= 0:
		return xerrors.New("limit must be positive")
	case after < 0:
		return xerrors.New("after must not be negative")
	case through < 0:
		return xerrors.New("through must not be negative")
	}
	return nil
}

// StartQuery is where a subscription of Target asks to start.
type StartQuery struct {
	Target Target
	// Cursor is the position that delivery starts after. Nil starts at Since.
	Cursor *Position
	// Since, when not zero, is the oldest receive time that the subscription
	// reads: a start below the position of the line at Since moves up to it.
	// Zero sets no time floor, so the store reads nothing but the purge mark.
	Since time.Time
}

// Validate checks the fields a caller supplies to Store.StartSubscription.
func (q StartQuery) Validate() error {
	if q.Cursor != nil && *q.Cursor < 0 {
		return xerrors.New("cursor must not be negative")
	}
	return nil
}

// Start is where Store.StartSubscription starts a subscription.
type Start struct {
	// Position is the position on the line of the Target that delivery
	// starts after: the Cursor, moved up to the line's purge mark and to its
	// position at Since, and down to its head. With no Cursor, it is the
	// position at Since, which is never below the purge mark.
	Position Position
	// After is the event ID to store as Subscription.Cursor: the events of
	// the Target above After are the events above Position. It is never below
	// the purge mark of the all target, and when Position is the head it is
	// the highest event ID, so a subscription of a quiet target does not read
	// the other targets' events, or a purge of them, as a gap.
	After int64
	// Truncated is true when Position is above the Cursor because the line's
	// purge mark or its position at Since is.
	Truncated bool
}

// FieldFilter narrows the events of some types by one member of their data.
type FieldFilter struct {
	// Field names a string, integer or boolean member of the data, for example
	// "head_branch".
	Field string
	// Values are the texts that pass: the string itself, a decimal integer or
	// "true" or "false". An event without the member does not pass.
	Values []string
	// Types are the event types that the filter narrows. An event of another
	// type passes it.
	Types []string
	// IgnoreCase, when set, passes a string member whose value in lower case
	// is one of Values, which the caller gives in lower case.
	IgnoreCase bool
}

// PollPage is the result of Store.PollEvents. Every number in it is a
// position on the line of the query's Target.
type PollPage struct {
	// Events are the matching events in the order of the line.
	Events []Event
	// Next is the cursor to poll with next. It is the position of the last
	// event when the page is full. Otherwise it is the head of the line when
	// the store answered, or Through when that is lower. It is never lower
	// than the query's After unless After is above the head, which reads as
	// the head, and not lower than PurgedThrough unless Through is.
	Next Position
	// PurgedThrough is the purge mark of the line: the highest position that a
	// purge has deleted, or 0. The store reads it in the same snapshot as
	// Events, so a caller whose cursor is below it knows that events above the
	// cursor may be gone, whatever a purge did while the page was read.
	PurgedThrough Position
}

// ScanPage is the result of Store.ScanEvents. Its numbers are event IDs.
type ScanPage struct {
	// EventIDs are the IDs of the matching events, in order. The scan queues a
	// page of up to MaxPendingDeliveries events, and the payload of each can be
	// as large as a webhook source sends, so a store reads no payload for it.
	EventIDs []int64
	// Next is the read position to scan from next. It is the last event's ID
	// when the page is full. Otherwise it is the highest event ID the store
	// had when it answered, or Through when that is lower, so a subscription
	// whose target is quiet does not rescan other targets' events. It is
	// never lower than the query's After, and not lower than PurgedThrough
	// unless Through is.
	Next int64
	// PurgedThrough is the purge mark: the highest event ID any purge has
	// deleted, or 0, read in the same snapshot as EventIDs.
	PurgedThrough int64
}

// PurgeResult is what Store.Purge reports.
type PurgeResult struct {
	// Deleted is the number of events this call deleted.
	Deleted int64
	// PurgedThrough is the purge mark after the call.
	PurgedThrough int64
	// ExpiredSubscriptions and EndedDeliveries are what Service.Purge removed
	// with the expired subscriptions: the subscriptions, and the deliveries that
	// they still held and that no run was sending. A run that held one of those
	// deliveries counts it as superseded. Store.Purge leaves both at zero.
	ExpiredSubscriptions int64
	EndedDeliveries      int64
	// Raw is what Service.Purge removed of the raw events, when the service
	// has a RawStore. Its raw deliveries are counted in EndedDeliveries.
	// Store.Purge leaves it at zero.
	Raw RawPurgeResult
	// RawFailures is the number of the RawStore calls of Service.Purge that
	// failed. Store.Purge leaves it at zero.
	RawFailures int64
}

func hasNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []any:
		return slices.ContainsFunc(v, hasNUL)
	case map[string]any:
		for k, e := range v {
			if strings.ContainsRune(k, 0) || hasNUL(e) {
				return true
			}
		}
	}
	return false
}

// Store persists events and serves them to pollers.
//
// Implementations must guarantee that event IDs, and the positions of each
// line, are visible in commit order: a reader that has seen ID n has already
// seen every ID below n that will ever be visible. Without this, a poller that
// advances its cursor to n can skip an event that commits late.
type Store interface {
	// InsertEvent stores ev once per DeliveryID, of GitHub or of its source. It
	// returns the stored event and inserted=false when the DeliveryID already
	// exists there, in which case stored is the existing row and ev is
	// discarded. A stored GitHub event gets the next position of its
	// repository's line, and of its owner's when OwnerID is not 0: one above
	// the head of the line. An event of a source gets the next position of its
	// source's line, and changes no answer of any other line. It returns
	// ErrUnknownSource, and stores nothing, when the source was removed.
	InsertEvent(ctx context.Context, ev Event) (stored Event, inserted bool, err error)
	// EventsAfter returns events with ID > afterID in ID order, at most limit rows.
	// limit must be positive.
	EventsAfter(ctx context.Context, afterID int64, limit int32) ([]Event, error)
	// PollEvents returns one page of the line of q.Target. Every filter is
	// applied before the limit, and the events and PollPage.Next come from one
	// snapshot. Because the events of a line are visible in the order of their
	// positions, polling again with After set to Next never skips a matching
	// event. What it returns depends on the events of q.Target alone: other
	// targets' events, and purges of them, change none of it.
	PollEvents(ctx context.Context, q PollQuery) (PollPage, error)
	// ScanEvents returns one page for q by event ID, as PollEvents did before
	// targets had lines, for the delivery scan, which keeps its read position
	// as an event ID. Nothing that it returns reaches a caller.
	ScanEvents(ctx context.Context, q ScanQuery) (ScanPage, error)
	// PositionAt returns the highest position on target's line of an event
	// received before t, or 0 when there is none. It is never lower than the
	// line's purge mark, so polling with it as the cursor returns the events
	// from t on and is not reported as a gap. It returns the events from t on
	// only if InsertEvent stamps ReceivedAt in ID order: an event must never
	// carry an earlier time than a lower ID.
	PositionAt(ctx context.Context, target Target, t time.Time) (Position, error)
	// StartSubscription works out where a subscription of q.Target starts,
	// from one snapshot, so that a purge that commits alongside it is either
	// in Start.Truncated or below Start.After, where the delivery scan reports
	// it as a gap.
	StartSubscription(ctx context.Context, q StartQuery) (Start, error)
	// Purge deletes the events received before the given time and raises the
	// purge mark to the highest ID it deleted, and the purge mark of every line
	// that lost events to the highest position it lost, in one transaction. A
	// mark never moves down, and a line whose events are all deleted keeps its
	// head, so the next event of the target gets the next position. It needs no insert lock: events commit in ID order, so
	// no event at or below the mark can appear after the purge.
	//
	// In the same transaction it moves every subscription whose read position
	// is at or above the old mark and below the new one up to the new mark,
	// unless an event that its target covers, of its event types, lies above
	// its position and at or below the new mark. What stays below the mark
	// is then exactly what lost events, so a subscription that had nothing to
	// read is not reported as a gap.
	Purge(ctx context.Context, before time.Time) (PurgeResult, error)
	// UpsertSubscription stores sub and returns the stored row. It calls
	// sub.Validate(now). A row with the same KeyHash that expires after now is
	// live: the call replaces its Target, SecretEnc and ExpiresAt and keeps its
	// CreatedAt, Cursor and Position, except that a changed Target gets the
	// position of its own line at Cursor: the newest position at or below
	// Cursor, raised to the line's purge mark unless Cursor is below the
	// purge mark of the all target. When the new SecretEnc differs from the row's, the
	// row's becomes PreviousSecretEnc until now plus RotationGrace (and a
	// previous secret from an earlier rotation is dropped). When it is equal,
	// the previous secret and its end stay as they were. A row that has
	// expired counts as absent and is replaced whole. When the principal
	// already holds maxLive live subscriptions under other keys it returns
	// ErrSubscriptionLimit and writes nothing. maxLive must be positive.
	// With the row it records the IDs in sub.Repos for SubscriptionRepos,
	// which outlive the row when it expires.
	// A store that supports membership filters must check sub.MembershipRequirements
	// at the write and return ErrMembershipAccess if either grant was revoked.
	// If the grants no longer cover the target, or an owner's login names
	// another account than the target's, atomically delete the live row matching sub.KeyHash, Principal and Target
	// and its deliveries. Return that row with ErrMembershipAccess so the caller
	// can send the termination notice. Return a zero Subscription on any other
	// failure, including when no matching row was removed.
	// A subscription of a source is written only while the source exists and,
	// unless its principal is a service, while the connection_id of its
	// arguments is the connection of one of its readers: otherwise the call
	// writes nothing and returns ErrNoSourceAccess, so a subscribe that raced
	// with RemoveSource or DenySourceReader leaves nothing behind. The login
	// does not decide, because GitHub can give it to another account.
	UpsertSubscription(ctx context.Context, sub Subscription, now time.Time, maxLive int) (Subscription, error)
	// DeleteSubscription deletes the subscription with this key if it belongs
	// to principal, live or not, and reports whether it did. Another
	// principal's subscription is never deleted, whatever key is given. It
	// forgets the repositories of the key, as DeleteLiveSubscription and
	// DeleteSubscriptionsOf do, so a later subscribe looks its names up anew.
	DeleteSubscription(ctx context.Context, principal string, key SubscriptionKeyHash) (bool, error)
	// DeleteLiveSubscription deletes the subscription with this key if it
	// belongs to principal and is live at now, and returns the row it deleted.
	// found is false, and nothing is deleted, for another principal's key, an
	// unknown key and a row that has expired, which counts as absent, but the
	// repositories of a key of principal are forgotten in each case. Of
	// concurrent callers for one row, exactly one gets found=true.
	DeleteLiveSubscription(ctx context.Context, principal string, key SubscriptionKeyHash, now time.Time) (deleted Subscription, found bool, err error)
	// DeleteSubscriptionsOf deletes every subscription of principal, live or
	// not, with the deliveries and gaps that it holds, and returns how many
	// it deleted. It deletes no other principal's subscription.
	DeleteSubscriptionsOf(ctx context.Context, principal string) (int64, error)
	// DeleteExpiredSubscriptions deletes every subscription that expired at or
	// before now and returns how many it deleted. The repositories of its key
	// stay, so that a subscriber that comes back reads the same ones.
	DeleteExpiredSubscriptions(ctx context.Context, now time.Time) (int64, error)
	// ClearExpiredPreviousSecrets removes the previous secret of every
	// subscription whose PreviousSecretUntil is at or before now, and returns
	// how many rows it cleared.
	ClearExpiredPreviousSecrets(ctx context.Context, now time.Time) (int64, error)
	// RecordRepository records the names that a signed delivery gave repo at
	// seenAt, the time of record. The latest delivery counts: a repository
	// that the store holds under another name takes repo's, and its full name
	// until then becomes a former one. A call with a seenAt before the one that
	// the store holds for the repository changes nothing, and one with
	// RepositorySeenLate only adds a repository that the store lacks. When repo
	// names an owner that the repository had before its current one, the owner is in
	// doubt from then on: this call, and each later one that names another
	// owner than the store holds, changes no name and returns ErrOwnerInDoubt.
	// A store may leave seenAt up to RepositorySeenInterval behind when the
	// names are the ones that it holds. The login of repo's owner is
	// RecordOwner's or AddOwner's to record. It calls repo.Validate.
	RecordRepository(ctx context.Context, repo Repository, seenAt time.Time) error
	// RecordOwner records that GitHub gives the account owner.ID the login
	// owner.Login, and lifts its quarantine. The account keeps the login of
	// its latest call, because GitHub sends no event for each repository of
	// an account that it renames. One login names one account, ignoring
	// case: another account that held the login gives it up and is
	// quarantined. It calls owner.Validate.
	RecordOwner(ctx context.Context, owner Owner) error
	// AddOwner records owner as RecordOwner does when the store holds no row
	// of the account and no row holds its login, quarantined or not, and
	// reports whether it did. A delivery names an account as it was when
	// GitHub signed it, so it may add an account but must move no login. It
	// calls owner.Validate.
	AddOwner(ctx context.Context, owner Owner) (bool, error)
	// ConfirmOwner calls lookup.Ask, which asks GitHub for the login of the
	// account owner.ID now, while it holds the lock of the account, so that
	// two calls for one account write GitHub's answers in the order in which
	// they asked. When another call holds the lock for longer than
	// lookup.Wait, it returns ErrNameBusy and changes nothing. When, with the
	// lock, the account holds owner.Login and is not quarantined, as after a
	// call that GitHub answered for the same login, it asks nothing. An
	// answer is recorded as RecordOwner records it. An error
	// quarantines the account owner.ID and the account that holds
	// owner.Login: owner is a delivery's name for the account, which the
	// store cannot check, so neither login resolves until GitHub gives one.
	// It calls owner.Validate, and takes an answer that is not valid, or of
	// another ID, as an error.
	ConfirmOwner(ctx context.Context, owner Owner, lookup Lookup[Owner]) error
	// OwnerByID returns the account of id with the login that the store
	// holds for it, ErrUnknownOwner when it holds no row of it, and
	// ErrQuarantinedOwner with the account and the last login that it held
	// when it is quarantined.
	OwnerByID(ctx context.Context, id int64) (Owner, error)
	// RepositoryByID returns the repository of id with the names that its
	// latest delivery gave it, and ErrUnknownRepository when no delivery named
	// it. Its OwnerID is 0 while the owner is in doubt (ErrOwnerInDoubt), so
	// that no grant of an account covers it.
	RepositoryByID(ctx context.Context, id int64) (Repository, error)
	// RepositoryByName returns the repository that holds fullName now,
	// ignoring case as GitHub does: its latest delivery gave it the name part,
	// and the account that owns it holds the owner part as its login. When
	// more than one holds the name, as when a repository was deleted and
	// another took its name, it is one that RecordRepositoryDeleted did not
	// record, and of those the one that a delivery named latest. When
	// none holds the name, it is the one that held it last, so a name from
	// before a rename still finds its repository until another takes the name.
	// The result has the names that the repository holds now, and the OwnerID
	// that RepositoryByID returns. It returns
	// ErrUnknownRepository when no repository held the name, and when the
	// owner of the one found is quarantined.
	RepositoryByName(ctx context.Context, fullName string) (Repository, error)
	// RepositoryIDs returns, for each of names that RepositoryByName finds,
	// the ID of its repository. names are in lower case, as the keys are.
	RepositoryIDs(ctx context.Context, names []string) (map[string]int64, error)
	// RecordRepositoryDeleted records that GitHub said at at that the
	// repository of id was deleted. It does nothing for one that the store
	// lacks. The repository keeps its names, so they find it until another one
	// takes them, and a RecordRepository that gives it another name takes the
	// deletion back, because GitHub can restore a repository.
	RecordRepositoryDeleted(ctx context.Context, id int64, at time.Time) error
	// DeletedRepositories returns those of ids whose deletion
	// RecordRepositoryDeleted recorded.
	DeletedRepositories(ctx context.Context, ids []int64) ([]int64, error)
	// SubscriptionRepos returns the repositories that UpsertSubscription
	// recorded for key, and none when it recorded none.
	SubscriptionRepos(ctx context.Context, key SubscriptionKeyHash) (NamedRepos, error)
	// DeleteUnusedSubscriptionRepos deletes what UpsertSubscription recorded
	// of the repositories of every subscription that it last wrote before
	// before, and returns how many names it deleted.
	DeleteUnusedSubscriptionRepos(ctx context.Context, before time.Time) (int64, error)
	// OwnerByLogin returns the account that holds login now, ignoring case,
	// with the login as RecordOwner or AddOwner last wrote it. It returns
	// ErrUnknownOwner when no account holds it, a quarantined one included.
	OwnerByLogin(ctx context.Context, login string) (Owner, error)

	// The rest of the interface is the delivery queue. A subscription's
	// deliveries end with it: deleting a subscription deletes the deliveries it
	// holds. A new subscription starts reading the log after its Cursor, and a
	// refresh of a live one leaves the read position alone.

	// ScanTargets returns the live subscriptions at now that hold fewer than
	// maxPending unsent deliveries and have something to read: an event that
	// their target covers, of their event types, above their read position,
	// or a purge mark above it, and whose principal is none of
	// skipPrincipals. The ones furthest behind come first, at most limit.
	ScanTargets(ctx context.Context, now time.Time, maxPending, limit int32, skipPrincipals ...string) ([]ScanTarget, error)
	// EnqueueDeliveries queues e.Deliveries and moves the subscription's read
	// position to e.NewScannedThrough in one transaction, and only if the
	// subscription is live at now and still at e.ExpectedScannedThrough. It
	// reports whether it did. The queued deliveries are due at now. A non-zero
	// e.GapThrough is recorded as a gap that ClaimGap hands out.
	EnqueueDeliveries(ctx context.Context, now time.Time, e Enqueue) (bool, error)
	// ClaimDelivery takes the due delivery with the earliest due time, of a
	// subscription that is live at now, and no other caller holds. A delivery
	// is due when its next attempt time is at or before now, and held while
	// its lease runs. The call sets the lease to now+lease and raises the
	// attempt count by one in one step, so no two callers hold one attempt.
	// It passes over the deliveries whose subscription's CallbackOrigin is in
	// skip, so a caller can keep one endpoint from taking all its workers. ok
	// is false when nothing else is due.
	ClaimDelivery(ctx context.Context, now time.Time, lease time.Duration, skip []string) (claim DeliveryClaim, ok bool, err error)
	// ClaimGap takes a gap envelope that no other caller holds, of a
	// subscription that is live at now and whose CallbackOrigin is not in skip,
	// sets its lease to now+lease and raises its count of sends by one in one
	// step, which GapRef.Attempt returns. The envelope covers what the
	// subscription is owed: the purge gap that EnqueueDeliveries recorded, the
	// lost gap that FinishDelivery recorded, or both, and GapClaim.Cursor says
	// which cursor it carries. A gap stays owed until FinishGap, so a gap that
	// no run took goes to the next run, one whose run died goes to a run after
	// its lease, and one whose send failed goes to a run at the time that
	// FailGap recorded. While it is owed, ClaimDelivery holds the watermark at
	// it, as DeliveryClaim.Watermark says. A gap that starts while no gap is
	// owed starts its count at 0. The claim carries the subscription's secrets
	// as of now. ok is false when no gap can be taken.
	ClaimGap(ctx context.Context, now time.Time, lease time.Duration, skip []string) (claim GapClaim, ok bool, err error)
	// FinishGap ends the gaps in ref, releases the lease and sets the count of
	// sends back to 0. It changes nothing for a subscription that is gone or is
	// another incarnation. A purge gap with a mark above ref.Through, or a lost
	// gap through an event above ref.LostThrough, recorded since the claim,
	// stays owed.
	FinishGap(ctx context.Context, ref GapRef) error
	// FailGap records what the run decided after a send of the gap in ref that
	// the endpoint did not take: the gap is due again at f.At, or, with
	// f.Lapse, the subscription expires at f.At if it would expire later. It
	// changes nothing and returns false unless the subscription's CreatedAt is
	// ref.Incarnation and its count of sends is still ref.Attempt.
	FailGap(ctx context.Context, ref GapRef, f GapFailure) (bool, error)
	// FinishDelivery records how the attempt in ref ended. It changes nothing
	// and reports Accepted=false unless ref.Attempt is the delivery's current
	// attempt and the subscription's CreatedAt is ref.Incarnation. Delivered and
	// Failure update the subscription's DeliveryStatus at now: a delivered
	// attempt sets LastDeliveryAt and clears the failure, and a failure sets
	// LastError and keeps the earlier FailedSince. A give-up with f.Gap records
	// in the same step a lost gap through ref.EventID, which ClaimGap hands
	// out. Its cursor is the place on the line below the lowest event that the
	// subscription still holds a delivery of, ref.EventID included, and stays
	// at the lowest place that such a give-up named until FinishGap ends the
	// gap. A FinishDead with f.Gap records it only when the subscription
	// stays, because a renewal sealed a new secret after the claim.
	// FinishResult.GapOwed says whether it recorded the gap.
	FinishDelivery(ctx context.Context, ref DeliveryRef, now time.Time, f Finish) (FinishResult, error)
	// ExpireDeliveries deletes the deliveries of subscriptions that expired at
	// or before now, except the ones that a claim holds, and returns how many
	// it deleted.
	ExpireDeliveries(ctx context.Context, now time.Time) (int64, error)
}
