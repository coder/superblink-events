package faucet

import (
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"golang.org/x/xerrors"
)

const (
	// MaxPendingDeliveries is the most unsent deliveries one subscription
	// holds. The enqueue stops there, and the events behind the cap stay in
	// the log until the deliveries ahead of them end.
	MaxPendingDeliveries = 100
	// MaxDeliveryAttempts is the most requests that one delivery gets, and
	// the most sends of one gap.
	MaxDeliveryAttempts = 5
	// DeliveryWindow is how long after the enqueue a delivery may still send.
	DeliveryWindow = 15 * time.Minute
	// DeliveryLease is how long a claim keeps a delivery from other runs. A
	// run that crashes leaves the lease to run out.
	DeliveryLease = 30 * time.Second
)

// deliveryBackoff is the wait after attempt n, at index n-1, of a delivery
// and of the sends of a gap. The fifth attempt has no wait, because nothing
// follows it.
var deliveryBackoff = [MaxDeliveryAttempts - 1]time.Duration{15 * time.Second, time.Minute, 3 * time.Minute, 6 * time.Minute}

// DeliveryStatus is what a subscription has recorded about its deliveries, for
// the deliveryStatus object of SEP-3415. A zero time means never.
type DeliveryStatus struct {
	// LastDeliveryAt is when the endpoint last answered 2xx.
	LastDeliveryAt time.Time
	// LastError is the category of the last failed attempt since then. It is
	// empty while the endpoint is healthy.
	LastError CallbackReason
	// FailedSince is when the first failed attempt since the last 2xx came.
	FailedSince time.Time
}

// ScanTarget is a live subscription whose events the enqueue has not read to
// the end of the log.
type ScanTarget struct {
	KeyHash SubscriptionKeyHash
	// Principal owns the subscription. It lets the run end a subscription that
	// it cannot read events for.
	Principal string
	// EventTypes and Arguments are the subscription's own.
	EventTypes []string
	Arguments  json.RawMessage
	// Target is what the principal could read at the last subscribe.
	Target Target
	// Repos are the IDs that the store recorded for names in Arguments.
	Repos NamedRepos
	// ScannedThrough is the highest event ID the enqueue has read for it.
	ScannedThrough int64
	// Pending is the number of deliveries it holds that have not ended.
	Pending int32
}

// NewDelivery is one event that a subscription is to receive.
type NewDelivery struct {
	EventID int64
	// MessageID is the webhook-id of the delivery: an HMAC of the subscription
	// and the event, so it is the same on every attempt and in every incarnation
	// of the subscription.
	MessageID string
}

// Enqueue is a request to queue the deliveries that a read of the event log
// found, and to move the subscription's read position past them.
type Enqueue struct {
	Key SubscriptionKeyHash
	// ExpectedScannedThrough is the position the caller read from. The store
	// queues nothing when the subscription is no longer at it.
	ExpectedScannedThrough int64
	NewScannedThrough      int64
	Deliveries             []NewDelivery
	// GapThrough is the purge mark when the caller read the subscription from
	// below it, so that events were lost, and zero otherwise. The store records
	// it as a gap the subscription is owed, in the same step as the new
	// position, and keeps the higher mark when one is already owed.
	GapThrough int64
}

// Validate checks the fields a caller supplies to Store.EnqueueDeliveries.
func (e Enqueue) Validate() error {
	switch {
	case e.ExpectedScannedThrough < 0:
		return xerrors.New("expected position must not be negative")
	case e.NewScannedThrough < e.ExpectedScannedThrough:
		return xerrors.New("the position must not move back")
	case e.GapThrough < 0:
		return xerrors.New("gap mark must not be negative")
	}
	for _, d := range e.Deliveries {
		switch {
		case d.EventID <= e.ExpectedScannedThrough || d.EventID > e.NewScannedThrough:
			return xerrors.New("every event must lie above the old position and at or below the new one")
		case !validMessageID(d.MessageID):
			return xerrors.New("message ID is not a valid webhook id")
		}
	}
	return nil
}

// DeliveryRef names one attempt of one delivery. Store.FinishDelivery changes
// a delivery only for the attempt that the claim returned, and only while the
// subscription is still the incarnation that the claim saw. A subscription that
// was deleted and made again queues the same event under the same message ID
// and may reach the same attempt number, so the attempt number alone would let
// the result of an older attempt end the new delivery.
type DeliveryRef struct {
	Key       SubscriptionKeyHash
	EventID   int64
	MessageID string
	// Attempt counts from 1 and rises at every claim.
	Attempt int32
	// Incarnation is the CreatedAt of the subscription row that the claim read.
	// A refresh keeps it, and a deleted subscription that is made again has a
	// new one.
	Incarnation time.Time
}

// DeliveryClaim is a delivery that a run now owns for DeliveryLease.
type DeliveryClaim struct {
	Ref        DeliveryRef
	MessageID  string
	EnqueuedAt time.Time
	// EventType is the subscription's event name, which the body names.
	EventType string
	// CallbackURL and SecretEnc are the subscription's. SecretEnc is the sealed
	// secret, never the plaintext.
	CallbackURL string
	SecretEnc   []byte
	// PreviousSecretEnc and PreviousSecretUntil are the subscription's,
	// as of the claim: the rotation window that signs the attempt too.
	PreviousSecretEnc   []byte
	PreviousSecretUntil time.Time
	// Target is what the subscription is granted now.
	Target Target
	// Watermark is the position on the line of Target below the
	// subscription's lowest unsent event of Target: every event of the
	// subscription at or below it has been delivered or given up. Unsent
	// events of a target that a renewal moved the subscription from do not
	// count. When a purge deleted the lowest unsent event, which may have been
	// of Target, or no unsent event is of Target, it is the line's purge mark
	// less one, so a resume from it reports the loss. While the subscription is
	// owed a gap it is at most the gap's hold, so that no body moves the
	// subscriber past a loss that it was not told of: the cursor that ClaimGap
	// gives a lost gap, and the line's purge mark less one for a purge gap, so
	// that a resume from it reports the purge.
	Watermark Position
	// Event is nil when a purge deleted the event.
	Event *Event
}

// GapRef names one claim of a gap envelope, and what the envelope covers.
// Store.FinishGap ends only the gap of the subscription incarnation that the
// claim saw, and only as far as the claim covered it.
type GapRef struct {
	Key SubscriptionKeyHash
	// Incarnation is the CreatedAt of the subscription row that the claim read.
	Incarnation time.Time
	// Attempt counts the sends of the gap from 1 and rises at every claim, as
	// DeliveryRef.Attempt does. It starts at 1 again once the endpoint took the
	// gap, also for what stays owed of a gap that grew since the claim, and for
	// a gap that starts while the subscription owes none.
	Attempt int32
	// Through is the purge mark of the purge gap that the envelope covers, and
	// zero when none is owed. For a raw gap it is the newest raw event that the
	// subscription missed.
	Through int64
	// LostThrough is the highest event ID of a given-up delivery whose gap the
	// envelope covers, and zero when none is owed. A raw gap leaves it at
	// zero: Through covers what a raw subscription missed.
	LostThrough int64
}

// GapClaim is a gap envelope that a run now owns for DeliveryLease, with the
// subscription's callback and secrets as of the claim.
type GapClaim struct {
	Ref GapRef
	// Cursor is the position on the line of the subscription's target that a
	// typed gap carries, as of the claim. With a purge gap owed it is the
	// line's purge mark. With only a lost gap owed it is the place below the
	// lowest event that the subscription still had to send when a delivery
	// gave up, the given-up one included, or the line's purge mark if that is
	// higher. Either way every event of the target at or below it was
	// delivered, given up or purged when the claim was made, and every event
	// that the subscription missed and that still exists lies above it. A raw
	// gap leaves it at zero.
	Cursor Position
	// CallbackURL and SecretEnc are the subscription's. SecretEnc is the sealed
	// secret, never the plaintext.
	CallbackURL string
	SecretEnc   []byte
	// PreviousSecretEnc and PreviousSecretUntil are the rotation window that
	// signs the envelope too.
	PreviousSecretEnc   []byte
	PreviousSecretUntil time.Time
}

// GapFailure is what a run decided after a send of a gap that the endpoint did
// not take. With Lapse the send was the gap's last, and the subscription
// expires at At. Without it the gap is due again at At.
type GapFailure struct {
	At    time.Time
	Lapse bool
}

// CallbackOrigin is the scheme, host and port of a callback URL, in the form
// that the skip list of Store.ClaimDelivery and Store.ClaimGap names. It is empty
// for a URL that does not parse.
func CallbackOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// FinishKind says how an attempt ended.
type FinishKind int

const (
	// FinishDelivered ends the delivery: the endpoint answered 2xx.
	FinishDelivered FinishKind = iota + 1
	// FinishRetry keeps the delivery and sets the time of the next attempt.
	FinishRetry
	// FinishGiveUp ends the delivery without a success.
	FinishGiveUp
	// FinishDead ends the delivery because the sealed secret cannot be opened,
	// and deletes the subscription if it still holds those sealed bytes.
	FinishDead
)

// Finish is the outcome of one attempt.
type Finish struct {
	Kind FinishKind
	// RetryAt is the time of the next attempt, for FinishRetry.
	RetryAt time.Time
	// Failure is the category that the subscription records as lastError.
	// FinishRetry needs one. FinishGiveUp carries one when a failed attempt was
	// the last, and leaves it empty when faucet ended the delivery or the
	// endpoint refused this one with 410 or 413.
	Failure CallbackReason
	// Unreadable is the sealed secret that could not be opened, for FinishDead.
	Unreadable []byte
	// Gap owes the subscription a gap through the delivery's event, for a
	// FinishGiveUp whose subscriber did not get the event, and for every
	// FinishDead. Store.FinishDelivery and RawStore.FinishRawDelivery record it
	// with the end of the delivery, and only for an attempt that they accept.
	// For a FinishDead they record it only when the subscription stays,
	// because a renewal sealed a new secret after the claim.
	Gap bool
}

// Validate checks the fields a caller supplies to Store.FinishDelivery.
func (f Finish) Validate() error {
	switch {
	case f.Kind == FinishDelivered && (!f.RetryAt.IsZero() || f.Failure != "" || f.Unreadable != nil):
		return xerrors.New("a delivered attempt carries no retry time, failure or sealed secret")
	case f.Kind == FinishRetry && (f.RetryAt.IsZero() || !f.Failure.valid() || f.Unreadable != nil):
		return xerrors.New("a retry needs a retry time and a failure category")
	case f.Kind == FinishGiveUp && (!f.RetryAt.IsZero() || f.Unreadable != nil || f.Failure != "" && !f.Failure.valid()):
		return xerrors.New("a give-up carries no retry time or sealed secret, and its failure must be a category")
	case f.Kind == FinishDead && (len(f.Unreadable) == 0 || !f.RetryAt.IsZero() || f.Failure != ""):
		return xerrors.New("a dead delivery needs the sealed secret and nothing else")
	case f.Gap && f.Kind != FinishGiveUp && f.Kind != FinishDead:
		return xerrors.New("only a give-up or a dead delivery owes a gap")
	case f.Kind < FinishDelivered || f.Kind > FinishDead:
		return xerrors.New("unknown finish kind")
	}
	return nil
}

// FinishResult is what Store.FinishDelivery reports.
type FinishResult struct {
	// Accepted is false when the attempt is not the delivery's current one, or
	// the delivery is gone. The store then changed nothing.
	Accepted bool
	// Removed is the number of deliveries the call ended: one, and for a
	// FinishDead that deleted the subscription, the others it held.
	Removed int64
	// GapOwed says that the call recorded the gap that Finish.Gap asked for.
	// It is false when Finish.Gap was false, and for a FinishDead that deleted
	// the subscription, which leaves no one to owe it to.
	GapOwed bool
}

// GiveUpReason says why a delivery ended without a success. Every reason is
// counted in DeliverResult and named in one log line.
type GiveUpReason string

// losesEvent says whether the subscriber of a delivery that ends for this
// reason did not get the event, so that the subscription is owed a gap. The
// other reasons owe none:
//   - endpoint_gone: SEP-3415 has a receiver answer 410 when it rejects a
//     delivery on purpose, so it knows what it turned down.
//   - repo_mismatch: the event is outside what the subscription is granted,
//     so it was never the subscriber's to get.
//   - secret_unreadable and arguments_undecodable: the subscription is
//     deleted with its deliveries, and nothing is left to sign a gap. When a
//     renewal sealed a new secret first, the subscription stays, and the
//     FinishDead's own Gap owes it one.
//   - subscription_expired: no subscription is left to tell, and a subscribe
//     from the cursor that the subscriber kept sends the event again.
func (r GiveUpReason) losesEvent() bool {
	switch r {
	case GiveUpEndpointPayloadTooLarge, GiveUpEventTooLarge, GiveUpEventMalformed,
		GiveUpAttemptsExhausted, GiveUpWindowExpired, GiveUpEventPurged:
		return true
	}
	return false
}

const (
	GiveUpEndpointGone            GiveUpReason = "endpoint_gone"
	GiveUpEndpointPayloadTooLarge GiveUpReason = "endpoint_payload_too_large"
	GiveUpEventTooLarge           GiveUpReason = "event_too_large"
	GiveUpEventMalformed          GiveUpReason = "event_malformed"
	GiveUpAttemptsExhausted       GiveUpReason = "attempts_exhausted"
	GiveUpWindowExpired           GiveUpReason = "window_expired"
	GiveUpEventPurged             GiveUpReason = "event_purged"
	GiveUpRepoMismatch            GiveUpReason = "repo_mismatch"
	GiveUpSecretUnreadable        GiveUpReason = "secret_unreadable"
	GiveUpSubscriptionExpired     GiveUpReason = "subscription_expired"
	GiveUpArgumentsUndecodable    GiveUpReason = "arguments_undecodable"
)

// DeliverResult counts what one DeliverDue run did. Every delivery that ended
// in the run is in Delivered or in one entry of GaveUp.
type DeliverResult struct {
	// Enqueued is the deliveries queued for events that the run read. A raw
	// delivery is queued when its webhook delivery arrives, not by a run, so
	// it is never in Enqueued. It is in the other counts when a run sends or
	// ends it.
	Enqueued int
	// Gaps is the subscriptions that missed events because a purge deleted
	// them before the run read them, and for which the run queued a gap
	// envelope. GapsSent and GapsFailed count the envelopes that the run
	// attempted, which can include one that an earlier run queued but did not
	// send or sent and failed, and one that a delivery that gave up owes: the
	// endpoint answered with 2xx, or it did not. A failed gap stays owed and a
	// later run sends it again after the backoff of a delivery's attempts,
	// unless the endpoint answered 410 or 413, which end it. A gap that no
	// worker took stays queued for the next run, and Incomplete says so.
	// GapsLapsed counts the subscriptions that lapsed because their endpoint
	// took none of the MaxDeliveryAttempts sends of a gap.
	Gaps       int
	GapsSent   int
	GapsFailed int
	GapsLapsed int
	// Claimed is the attempts that the run took. Sent is how many of them made
	// a request.
	Claimed int
	Sent    int
	// Delivered is the deliveries that the endpoint answered with 2xx.
	Delivered int
	// Retried is the failed attempts that were scheduled again.
	Retried int
	// GaveUp is the deliveries that ended without a success, by reason.
	GaveUp map[GiveUpReason]int
	// PreviousSecretsCleared is the subscriptions whose rotation window had
	// ended, so that the run removed their previous secret.
	PreviousSecretsCleared int
	// Superseded is the attempts whose result the store refused, because
	// another run owns the delivery now or its subscription was deleted. The
	// other run counts its end.
	Superseded int
	// Incomplete says that due work was left, because the run reached its
	// limit or its deadline, or a subscription's read ran out of time.
	Incomplete bool
	// RawFailures counts the calls of the RawStore that failed. The first
	// ends the raw part of the run, which then sends no more raw deliveries or
	// raw gaps and goes on with the typed ones. The log has each error.
	RawFailures int
}

// GaveUpTotal is the number of deliveries that ended without a success.
func (r DeliverResult) GaveUpTotal() int {
	total := 0
	for _, n := range r.GaveUp {
		total += n
	}
	return total
}
