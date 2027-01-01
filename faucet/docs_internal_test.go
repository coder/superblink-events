package faucet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
)

// The docs state numbers that come from the constants of this package. A
// change to a constant fails here until the docs say the new number.
func TestDocsStateTheNumbersThatTheConstantsGive(t *testing.T) {
	t.Parallel()

	defaultTTL, err := parseTTL(nil)
	require.NoError(t, err)
	seconds := func(d time.Duration) int { return int(d / time.Second) }
	minutes := func(d time.Duration) int { return int(d / time.Minute) }
	kib := func(n int) int { return n >> 10 }

	for _, p := range []struct {
		file, format string
		args         []any
	}{
		{"README.md", "long-polls (up to %d seconds)", []any{maxWaitSeconds}},
		{"docs/deploy.md", "(a wait lasts up to %d seconds)", []any{maxWaitSeconds}},
		{"docs/deploy.md", "which a live subscriber does within %d minutes", []any{minutes(maxSubscriptionTTL)}},
		{"docs/deploy.md", "in ranges of %d event IDs", []any{readWindow}},
		{"docs/deploy.md", "the reads of one principal's subscriptions get %d second of the run", []any{seconds(scanTimeout)}},
		{"docs/security.md", "can run for up to %d more seconds", []any{maxWaitSeconds}},
		{"docs/browser-login.md", "can run for up to %d more seconds", []any{maxWaitSeconds}},
		{"docs/security.md", "One login can hold %d waits open at once", []any{defaultMaxWaitsPerLogin}},
		{"docs/security.md", "per process, and run %d `events/poll` calls at once", []any{defaultMaxPollsPerLogin}},
		{"docs/events.md", "one read looks at no more than %d events of the target", []any{readWindow}},
		{"docs/security.md", "and times out after %d seconds, a handshake after %d.", []any{seconds(callbackRequestTimeout), seconds(handshakeTimeout)}},
		{"docs/security.md", "no answer within the %d seconds that the lookups of one delivery get", []any{seconds(githubAskBudget)}},
		{"docs/security.md", "One process runs at most %d lookups at once", []any{maxConcurrentLookups}},
		{"docs/security.md", "waits for a free lookup and for the lock included, end %d seconds after the first wait starts", []any{seconds(githubAskBudget)}},
		{"docs/upgrading.md", "One process runs at most %d lookups at once", []any{maxConcurrentLookups}},
		{"docs/upgrading.md", "for another delivery's lookup of the same name, end %d seconds after the first wait starts", []any{seconds(githubAskBudget)}},
		{"docs/security.md", "declares a body over %d KiB or that has headers over %d KiB", []any{kib(maxCallbackResponseBytes), kib(maxCallbackHeaderBytes)}},
		{"docs/events.md", "the cursor and the %d deliveries that a subscription may hold", []any{MaxPendingDeliveries}},
		{"docs/events.md", "starts a lease, which ends %d minutes after its last poll", []any{minutes(rawLeaseTTL)}},
		{"docs/events.md", "A login can hold %d leases", []any{maxLiveRawLeases}},
		{"docs/events.md", "One event of one target has at most %d live subscriptions and leases, and one login at most %d leases and %d subscriptions of it", []any{maxRawInterestsPerTarget, maxRawInterestsPerLogin, maxRawInterestsPerLogin}},
		{"docs/events.md", "and any payload older than %d minutes", []any{minutes(rawLeaseTTL)}},
		{"docs/events.md", "A lease holds at most %d unread events", []any{maxUnreadPerLease}},
		{"docs/events.md", "A poller left an event unread for over %d minutes", []any{minutes(rawLeaseTTL)}},
		{"docs/events.md", "of it, is over %d KiB", []any{kib(maxEventBodyBytes)}},
		{"docs/events.md", "of it, fits in %d KiB", []any{kib(maxEventBodyBytes)}},
		{"docs/events.md", "A delivery waited for over %d minutes", []any{minutes(rawLeaseTTL)}},
		{"docs/events.md", "A raw subscription holds %d unsent deliveries", []any{MaxPendingDeliveries}},
		{"docs/security.md", "A wait that runs then can go on for up to %d more seconds", []any{maxWaitSeconds}},
		{"docs/webhook-sources.md", "One login can hold %d waits open at once", []any{defaultMaxWaitsPerLogin}},
		{"docs/webhook-sources.md", "A page holds at most %d events", []any{sourcePageLimit}},
		{"docs/webhook-sources.md", "takes its payloads to %d MiB", []any{sourcePageBytes >> 20}},
		{"docs/webhook-sources.md", "would be over %d KiB with the payload in it", []any{kib(maxEventBodyBytes)}},
		{"docs/webhooks.md", "while it held %d unsent deliveries", []any{MaxPendingDeliveries}},
		{"docs/webhooks.md", "or the body that carries them, is over %d KiB", []any{kib(maxEventBodyBytes)}},
		{"docs/webhooks.md", "url not verified here in the last %d minutes", []any{minutes(callbackVerificationTTL)}},
		{"docs/webhooks.md", "verified that login and URL in the last %d minutes", []any{minutes(callbackVerificationTTL)}},
		{"docs/webhooks.md", "remembers a success for that login and URL for %d minutes", []any{minutes(callbackVerificationTTL)}},
		{"docs/webhooks.md", "clamped to between %d seconds and %d minutes (default %d minutes)", []any{seconds(minSubscriptionTTL), minutes(maxSubscriptionTTL), minutes(defaultTTL)}},
		{"docs/webhooks.md", "A login can hold %d live subscriptions", []any{maxLiveSubscriptions}},
		{"docs/webhooks.md", "a TLS error or a %d second timeout", []any{seconds(callbackRequestTimeout)}},
		{"docs/webhooks.md", "is retried after %s: at most %d attempts within %d minutes", []any{retrySchedule(deliveryBackoff[:]), MaxDeliveryAttempts, minutes(DeliveryWindow)}},
		{"docs/webhooks.md", "A subscription that holds %d unsent deliveries", []any{MaxPendingDeliveries}},
		{"docs/webhooks.md", "A `gap` goes again until your endpoint takes it, at most %d times", []any{MaxDeliveryAttempts}},
		{"docs/webhooks.md", "it stays owed and goes again after %s, as a delivery's attempts do: at most %d sends", []any{retrySchedule(deliveryBackoff[:]), MaxDeliveryAttempts}},
		{"docs/upgrading.md", "Subscribers get each gap until their endpoint takes it, at most %d times", []any{MaxDeliveryAttempts}},
		{"docs/upgrading.md", "after any other answer goes again after %s, as a delivery's attempts do", []any{retrySchedule(deliveryBackoff[:])}},
		{"docs/upgrading.md", "A receiver that answers a gap with an error to refuse it gets it %d times", []any{MaxDeliveryAttempts}},
		{"docs/upgrading.md", "the endpoint took none of the %d sends of a gap, the subscription lapsed", []any{MaxDeliveryAttempts}},
		{"docs/upgrading.md", "so a gap that is owed at the upgrade gets %d sends", []any{MaxDeliveryAttempts}},
		{"docs/upgrading.md", "that gap gets fewer than %d sends", []any{MaxDeliveryAttempts}},
		{"docs/webhooks.md", "For a grace window of up to %d minutes", []any{minutes(rotationGrace)}},
		{"docs/webhooks.md", "answer `2xx` within %d seconds", []any{seconds(handshakeTimeout)}},
		{"docs/webhooks.md", "Each login has one per destination: %d at once, then one %s", []any{handshakeLoginBurst, refillText(handshakeLoginRefill)}},
		{"docs/webhooks.md", "Each destination has one for all logins: %d at once, then one %s", []any{handshakeHostBurst, refillText(handshakeHostRefill)}},
		{"docs/webhooks.md", "That send has a deadline %d seconds after the request arrived", []any{seconds(ingestRunTimeout)}},
		{"docs/webhooks.md", "starts a read or an attempt only while %d of those seconds are left, so in the first %s of the request", []any{seconds(ingestTimeToStart), spanText(ingestRunTimeout - ingestTimeToStart)}},
		{"docs/webhooks.md", "an attempt's request takes at most %d seconds", []any{seconds(callbackRequestTimeout + time.Second)}},
		{"docs/webhooks.md", "It makes at most %d attempts", []any{maxIngestClaims}},
		{"docs/webhooks.md", "the deliveries past the first %d", []any{maxIngestClaims}},
		{"docs/webhooks.md", "A claim leases a delivery for %d seconds", []any{seconds(DeliveryLease)}},
		{"docs/webhooks.md", "GitHub's answer waits for the sends, up to %d seconds after the request arrived", []any{seconds(ingestRunTimeout)}},
		{"README.md", "the deliveries past its first %d", []any{maxIngestClaims}},
		{"docs/deploy.md", "and lasts as long as those sends, up to %d seconds", []any{seconds(ingestRunTimeout)}},
		{"docs/webhook-sources.md", "for up to %d seconds after the request arrived", []any{seconds(ingestRunTimeout)}},
		{"docs/upgrading.md", "GitHub's answer waits for the sends,** up to %d seconds after the request arrived", []any{seconds(ingestRunTimeout)}},
		{"docs/diagrams/source.html", "waits up to %d s<", []any{maxWaitSeconds}},
		{"docs/diagrams/source.html", ">within %d min<", []any{minutes(maxSubscriptionTTL)}},
	} {
		doc, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(p.file)))
		require.NoError(t, err)
		requireDocSays(t, p.file, string(doc), p.format, p.args...)
	}
}

// requireDocSays fails unless doc says the phrase that format and args give,
// each time it says the words before the first verb, so that a second copy
// with an old number fails too.
func requireDocSays(t *testing.T, file, doc, format string, args ...any) {
	t.Helper()
	phrase := fmt.Sprintf(format, args...)
	lead, _, _ := strings.Cut(format, "%")
	require.NotEmpty(t, lead, "a pin starts with words")
	require.True(t, strings.Contains(doc, phrase), "%s does not say %q", file, phrase)
	require.Equal(t, strings.Count(doc, lead), strings.Count(doc, phrase), "%s: every %q must go on as %q", file, lead, phrase)
}

// spanText writes a span as docs/webhooks.md does: "second" for one, and
// "<n> seconds" for more.
func spanText(d time.Duration) string {
	if d == time.Second {
		return "second"
	}
	return fmt.Sprintf("%d seconds", int(d/time.Second))
}

// retrySchedule writes the waits as docs/webhooks.md does, one unit per run
// of waits: "15 seconds, 1, 3 and 6 minutes".
func retrySchedule(waits []time.Duration) string {
	var runs []string
	for i := 0; i < len(waits); {
		unit, name := time.Second, "seconds"
		if waits[i] >= time.Minute {
			unit, name = time.Minute, "minutes"
		}
		var numbers []string
		for ; i < len(waits) && (waits[i] >= time.Minute) == (unit == time.Minute); i++ {
			numbers = append(numbers, strconv.Itoa(int(waits[i]/unit)))
		}
		last := len(numbers) - 1
		if last == 0 {
			runs = append(runs, numbers[0]+" "+name)
		} else {
			runs = append(runs, strings.Join(numbers[:last], ", ")+" and "+numbers[last]+" "+name)
		}
	}
	return strings.Join(runs, ", ")
}

// refillText writes a token bucket's refill as docs/webhooks.md does.
func refillText(every time.Duration) string {
	if every == time.Second {
		return "a second"
	}
	return fmt.Sprintf("every %d seconds", every/time.Second)
}

// docs/webhooks.md says which CallbackReason values a delivery records as
// lastError and which events/subscribe answers as data.reason. internal/docgen
// renders both columns from its registry, and this test checks them against
// what the code returns for each kind of failure.
func TestWebhookDocSaysWhereEachCallbackReasonComesFrom(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	transport := []error{
		ErrResponseTooLarge,
		xerrors.New("net/http: server response headers exceeded 16384 bytes; aborted"),
		context.DeadlineExceeded,
		http.ErrSchemeMismatch,
		&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
		xerrors.New("dial tcp: connect: connection refused"),
	}
	now := time.Now()
	claim := outbound{ref: DeliveryRef{Attempt: 1}, enqueuedAt: now}

	lastError := map[CallbackReason]bool{}
	for _, err := range transport {
		lastError[classify(claim, now, 0, deliveryFailureOf(err)).finish.Failure] = true
	}
	for status := 100; status < 600; status++ {
		if failure := classify(claim, now, status, "").finish.Failure; failure != "" {
			lastError[failure] = true
		}
	}

	dataReason := map[CallbackReason]bool{}
	note := func(err error) {
		var cbErr *CallbackError
		if errors.As(err, &cbErr) {
			dataReason[cbErr.Reason] = true
		}
	}
	for _, err := range transport {
		note(transportFailure(ctx, err))
	}
	for status := 100; status < 600; status++ {
		note(checkAnswer(ctx, &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"challenge":"other"}`))}, "nonce"))
	}
	allowlist, err := NewCallbackAllowlist([]string{"https://allowed.example.com"}, false)
	require.NoError(t, err)
	note(allowlist.VerifyCallback(ctx, CallbackRequest{URL: "https://other.example.com/hook"}))

	rows := webhookDocRows(t, "callback-reasons")
	seen := map[CallbackReason]bool{}
	for reason := range lastError {
		seen[reason] = true
	}
	for reason := range dataReason {
		seen[reason] = true
	}
	require.Len(t, rows, len(seen), "a row for each value that the code gives")
	for _, row := range rows {
		cells := strings.Split(row, " | ")
		require.GreaterOrEqual(t, len(cells), 4, row)
		value := CallbackReason(strings.Trim(cells[0], "| `"))
		require.True(t, value.valid(), row)
		require.Equal(t, lastError[value], cells[1] == "yes", "%s: In lastError", value)
		require.Equal(t, dataReason[value], cells[2] == "yes", "%s: In data.reason", value)
	}
}

// webhookDocRows are the rows of a generated table of docs/webhooks.md, the
// header rows left out.
func webhookDocRows(t *testing.T, block string) []string {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "docs", "webhooks.md"))
	require.NoError(t, err)
	_, table, found := strings.Cut(string(doc), "<!-- BEGIN generated:"+block+" -->\n")
	require.True(t, found)
	table, _, found = strings.Cut(table, "<!-- END generated:"+block+" -->")
	require.True(t, found)
	return strings.Split(strings.TrimSpace(table), "\n")[2:]
}

func TestWebhookDocSaysWhichGiveUpReasonsOweAGap(t *testing.T) {
	t.Parallel()

	rows := webhookDocRows(t, "give-up-reasons")
	require.NotEmpty(t, rows)
	for _, row := range rows {
		cells := strings.Split(row, " | ")
		require.GreaterOrEqual(t, len(cells), 3, row)
		reason := GiveUpReason(strings.Trim(cells[0], "| `"))
		require.Equal(t, reason.losesEvent(), cells[1] == "yes", "%s: Gap", reason)
	}
}
