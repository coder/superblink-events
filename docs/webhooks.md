# Webhook subscriptions

An MCP client can call `events/subscribe` to have Superblink Events push matching events to a callback URL, as an alternative to waiting or polling. This page is the contract for whoever writes the receiver. It follows the draft MCP Events extension (SEP-3415) and [Standard Webhooks](https://www.standardwebhooks.com).

```mermaid
sequenceDiagram
    participant G as GitHub
    participant A as Agent
    participant F as Superblink Events
    participant R as Receiver
    A->>F: events/subscribe with url and secret
    opt handshake mode, url not verified here in the last 10 minutes
        F->>R: POST signed challenge
        R-->>F: 2xx with the challenge
    end
    F-->>A: id, refreshBefore, cursor
    G->>F: POST /webhook/github
    F->>R: POST event, signed, webhook-id
    R-->>F: 2xx, or Superblink Events retries
    F-->>G: 200 stored
    loop each GET /cron/deliver
        F->>R: POST retries and what the webhook request left, same webhook-id
        R-->>F: 2xx, or Superblink Events retries
    end
    opt a purge deleted events not read yet, or a delivery gave up without the event
        F->>R: POST gap with a cursor
    end
    A->>F: events/subscribe again before refreshBefore
    alt the caller still reads the target
        F-->>A: same id, deliveryStatus
    else access revoked
        F->>R: POST terminated
    end
```

## Turn it on

Webhook mode is off until the operator sets `FAUCET_WEBHOOK_KEY` (`openssl rand -base64 32`; it seals subscriber secrets at rest) and chooses how Superblink Events checks callback URLs:

- **`allowlist`** (default): set `FAUCET_WEBHOOK_ALLOWED_ORIGINS` to the `https://host[:port]` origins that may receive events. Superblink Events makes no request to a callback URL until it has an event to send.
- **`handshake`**: set `FAUCET_WEBHOOK_CALLBACK_VERIFICATION=handshake` and leave the allowlist unset. A subscribe or a renewal makes Superblink Events send a signed challenge, which the endpoint must echo back, unless the same Superblink Events instance verified that login and URL in the last 10 minutes (see [Handshake](#handshake)).

While webhook mode is off, `events/list` offers `poll` only, `events/subscribe` and `events/unsubscribe` answer `Unsupported`, and `/cron/deliver` answers 503.

Keep `FAUCET_WEBHOOK_KEY` stable. Rows sealed under another key can't be read. Their deliveries end with `secret_unreadable` and the subscription is deleted until its subscriber renews.

## Subscribe

`events/subscribe` takes `name` (an [event name](events.md)), `arguments` (a [target](events.md#targets), which is `repo`, or for a service `owner` or `all` with an optional `repos`, optionally `sha`, `pr`, the field filters the name offers and, for a family, `actions`), `delivery` (`url` and `secret`) and optionally `cursor`, `maxAgeMs` and `ttlMs`. The HTTP request must carry an `Mcp-Name` header with the event name (see [the header rule](events.md#the-mcp-name-header)).

- The caller must be able to read the target: a person the repository, a service a grant that covers it. Superblink Events checks again on every renewal. A subscription whose caller lost access ends at its next renewal. For subscriptions with [membership filters](events.md#membership-filters), removing any service grant ends the subscription and drops queued deliveries immediately. A request already in flight can finish.
- `delivery.secret` is `whsec_` followed by base64 of 24 to 64 random bytes. The client makes it. Superblink Events never returns or logs it.
- `delivery.url` must be `https` with a public host, and it must pass the server's callback check.
- A subscription is the tuple (login, URL, event name, arguments). Arguments that differ only in key order, in the order or repeats of the values of `actions` or a field filter, or in the order, repeats or case of `repos`, are the same, and a family with `actions` and the same family without them are two subscriptions. Subscribing again with the same tuple renews it: same `id`, new expiry, and the secret is replaced (see [Secret rotation](#secret-rotation)).
- A subscription lives for `ttlMs`, clamped to between 30 seconds and 10 minutes (default 10 minutes). Renew before `refreshBefore`.
- A login can hold 100 live subscriptions. The next subscribe gets `ResourceExhausted` with `data.limit` `subscriptions`.

A renewal keeps the subscription's read position and ignores any `cursor` it carries. A subscribe after the subscription lapsed (it expired or was unsubscribed) starts after the `cursor` you send, read among the events of the target (see [cursors](events.md#cursors)): one above the target's newest event starts at the newest, and a `v1.` cursor starts there too, with `truncated: true`. A renewal also reports `deliveryStatus`: `lastDeliveryAt`, `lastError` and `failedSince`. `lastError`, and the `data.reason` of a `CallbackEndpointError`, take these values:

<!-- BEGIN generated:callback-reasons -->
| Value | In lastError | In data.reason | Meaning |
| --- | --- | --- | --- |
| `connection_refused` | yes | yes | The connection failed: the port refused it, the name did not resolve, or the address is not public. |
| `timeout` | yes | yes | No answer within 8 seconds to a handshake, or 5 seconds to a delivery. |
| `tls_error` | yes | yes | The TLS handshake or the certificate check failed. |
| `http_4xx` | yes | yes | A 4xx answer. For a delivery, also any other answer that is not 2xx, 5xx, `410` or `413`, such as a redirect. |
| `http_5xx` | yes | yes | A 5xx answer. For a delivery, also a response that declares a body over 64 KiB or has headers over 16 KiB. A delivery closes the body unread, so only a declared length counts. |
| `challenge_failed` | no | yes | The callback URL's origin is not on the allowlist, or the handshake got no 2xx answer of at most 1 KiB that echoes the challenge. |
<!-- END generated:callback-reasons -->

`events/unsubscribe` takes `name`, `arguments` (read as `events/subscribe` reads them) and `delivery.url`, and deletes the caller's own live subscription.

## Latency

The GitHub webhook request that stores an event also sends the deliveries that it queued, before Superblink Events answers GitHub. That send has a deadline 8 seconds after the request arrived and starts a read or an attempt only while 7 of those seconds are left, so in the first second of the request: an attempt's request takes at most 6 seconds, so one that starts in time ends before the deadline. The time is checked before the claim, so a store that is slow to hand out a claim can start an attempt later, and the deadline then cuts it short: `/cron/deliver` sends that delivery again after its lease, with the same webhook-id. It records each attempt's result by that deadline too: a result that the store could not record by then leaves the delivery to `/cron/deliver` once its lease ends, and the receiver gets it again with the same webhook-id. It makes at most 8 attempts, and no more than it queued. For a typed event it queues every event that the subscriptions have not read yet, so in a burst it can queue other requests' events, and none of its own when another request queued them first. It takes the oldest due deliveries, as `/cron/deliver` does, so a retry that is due can go out in place of one of the event's own. It sends no [gap](#control-messages).

`GET /cron/deliver` is the fallback, once a minute with Vercel Cron. It sends the retries, the deliveries past the first 8, the ones whose request spent its first second elsewhere, the ones that the store failed to hand out, and every gap. A request spends its first second elsewhere on a lookup of a renamed repository at GitHub, and in a burst of webhooks, where the store writes one event at a time and the request waits for the others. In a burst, the first requests to read also queue the events that the other requests stored, and each sends at most 8 deliveries, while a request whose event another request queued sends nothing of its own. So the more deliveries a burst brings, the more of them wait for `/cron/deliver`. **A delivery that the webhook request did not send can wait up to a minute.** A claim leases a delivery for 30 seconds, so the two never both send one delivery. A server that stops after it stored the event and before the send loses nothing: `/cron/deliver` queues a typed event's deliveries itself, a raw event's are queued and due, and a claimed one waits out its lease.

GitHub's answer waits for the sends, up to 8 seconds after the request arrived, inside the 10 seconds that GitHub waits. Set `FAUCET_WEBHOOK_SEND_ON_INGEST=false` to answer GitHub without that wait and leave every send to `/cron/deliver`. A host that embeds Superblink Events turns the send on with `WebhookDeps.SendOnIngest`, and one that calls `Service.DeliverDue` in its own loop every few seconds may not need it.

## The request

```http
POST <delivery.url>
Content-Type: application/json
X-MCP-Subscription-Id: <subscription id>
webhook-id: msg_...
webhook-timestamp: <unix seconds>
webhook-signature: v1,<base64 HMAC-SHA256>

{"eventId": "msg_...", "name": "ci.run_completed", "timestamp": "...", "data": {...}, "cursor": "v2.123"}
```

- The signature is the Standard Webhooks HMAC over `<webhook-id>.<webhook-timestamp>.<body>`, keyed with the subscriber's secret. Verify it with any Standard Webhooks library.
- `name` is the subscribed name, and `name` and `data` match what `events/poll` of that name returns. `timestamp` is when Superblink Events received the event.
- `webhook-id` (and `eventId`, which equals it) is stable for one event to one subscription, across every retry and replay, while `FAUCET_WEBHOOK_KEY` stays the same: it is an HMAC under that key. **Deduplicate on it.** After a key change, a replay of an event that the receiver already has arrives with a new ID, once (see [deploy.md](deploy.md#rotating-faucet_webhook_key)). It differs from the GitHub delivery ID that `events/poll` reports.
- `cursor` is a safe watermark: every event of the subscription at or below it has been delivered or given up. It is a place among the events of the subscription's target, as an `events/poll` cursor is (see [cursors](events.md#cursors)), so other repositories' events never move it. Persist it, and pass it to `events/subscribe` if the subscription lapses. When the lowest unsent event was purged, the watermark lies below the target's purge mark, so a resume from it reports the loss. While a typed subscription is owed a [gap](#control-messages), the watermark stays at or below the gap's `cursor`, and below the target's purge mark for a purge gap, so no body's `cursor` passes an event that you lost and were not told of.
- For a [raw name](events.md#raw-events), `data` is GitHub's payload, or the `fields` of it that the subscription named, and the `cursor` has the form `r1.<n>`. Superblink Events keeps no raw event for a subscription that does not exist, so a subscribe after a lapse answers `truncated: true` when it carries a cursor, and delivery starts with the next event.
- The request carries no `Authorization` header and no cookies. Nothing the endpoint sends back reaches Superblink Events' replies, logs or tables.

## Retries and outcomes

Any `2xx` answer ends the delivery. `410 Gone` and `413` end that delivery but not the subscription. A `413` owes the subscription a [gap](#control-messages), and a `410` does not. Anything else, including a redirect (never followed), a refused connection, a TLS error or a 5 second timeout, is retried after 15 seconds, 1, 3 and 6 minutes: at most 5 attempts within 15 minutes. A retry goes out from the first run of `/cron/deliver` after its wait, or from the send of a webhook request that takes it first.

Delivery is **at least once**. An attempt whose result Superblink Events could not record is sent again with the same `webhook-id`.

A delivery that a run takes and that doesn't succeed ends with one of these reasons, which `/cron/deliver` counts in `gave_up` and logs. The send in the webhook request logs them, and counts them in the `gave_up` of its `deliveries run at ingest` line. Gap says whether the subscriber did not get the event, so that the subscription is owed a [gap](#control-messages):

<!-- BEGIN generated:give-up-reasons -->
| Reason | Gap | Meaning |
| --- | --- | --- |
| `endpoint_gone` | no | The endpoint answered `410 Gone`. This ends the delivery, not the subscription. A receiver answers 410 to turn a delivery down on purpose, so it is owed no gap. |
| `endpoint_payload_too_large` | yes | The endpoint answered `413`. This ends the delivery, not the subscription. |
| `event_too_large` | yes | The body would be over 256 KiB, so Superblink Events never sent it. |
| `event_malformed` | yes | Superblink Events could not build a body from the stored event. |
| `attempts_exhausted` | yes | All 5 attempts failed. |
| `window_expired` | yes | The next attempt would come more than 15 minutes after the event was queued. |
| `event_purged` | yes | A retention purge deleted the event before the delivery ended, or, for a raw event, a purge dropped its payload. |
| `repo_mismatch` | no | The event is outside the target that the subscription is granted now: another repository, or a repository of another owner. It was never the subscription's to get, so it is owed no gap. |
| `secret_unreadable` | no | The subscriber's sealed secret does not open, as after a change of `FAUCET_WEBHOOK_KEY`. The subscription is deleted too, until its subscriber renews, so no subscription is left to send a gap to. When a renewal sealed a new secret first, the subscription stays and is owed a gap. |
| `subscription_expired` | no | The subscription expired before the delivery ended. A raw delivery also ends so when its subscription was unsubscribed, or deleted after a renewal found access revoked. No subscription is left to send a gap to: a typed subscribe from the cursor that the subscriber kept sends the event again, and a raw one answers `truncated: true`. |
| `arguments_undecodable` | no | The subscription's stored arguments do not decode, or hold a list longer than an argument may now be, so Superblink Events deleted the subscription with its deliveries, and no subscription is left to send a gap to. When a renewal of a raw subscription sealed a new secret first, the subscription stays and is owed a gap. |
<!-- END generated:give-up-reasons -->

A delivery can also end with its subscription and no reason: `events/unsubscribe` and a renewal that finds access revoked delete the subscription with the deliveries it still holds, and `/cron/purge` counts the deliveries of the expired subscriptions that it deletes in `ended_deliveries`.

A subscription that holds 100 unsent deliveries reads no new events until some of them end.

Superblink Events rechecks target access at renewal, not before each delivery. Removing any service grant ends [membership subscriptions](#subscribe) immediately and drops their queued deliveries. Other subscriptions can continue until the next renewal or expiry.

## Control messages

Superblink Events also sends two bodies with a top-level `type` and no `eventId` or `data`. They carry the same headers and signature. A `gap` goes again until your endpoint takes it, at most 5 times, and every send of one gap carries the same `webhook-id`, `msg_gap_` followed by an HMAC under `FAUCET_WEBHOOK_KEY`, as SEP-3415 asks of a retry: **deduplicate on it**. A gap that covers more lost events, or carries another `cursor`, has a new one. A `terminated` gets a fresh `webhook-id`, `msg_terminated_` followed by random characters, and is attempted once.

- `{"type":"gap","cursor":"v2.<n>"}`: the subscription missed events. Superblink Events owes one when a retention purge deleted events that the subscription hadn't read yet, and when a delivery ended without the event for a reason that [the table above](#retries-and-outcomes) marks with a gap. The `cursor` of a purge gap is the highest place among the target's events that a purge deleted, so every event of the target that still exists lies above it. The `cursor` of a give-up's gap is the place below the lowest event that the subscription still had to send when the delivery ended, the lost one included. It stays at the lowest place that a give-up named until the gap goes out, and is never below the target's purge mark. Every event of the target at or below it was delivered, given up or purged, and the lost event lies above it: while the event is stored, `events/poll` from the `cursor` returns it, and `events/subscribe` with it after a lapse sends it again with the same `webhook-id`. A subscription owed both gets one envelope with the purge gap's `cursor`. The envelope goes out from a run of `/cron/deliver`: for a purge in the run that finds it, and for a give-up in the next run, or in the same run when a worker has not taken its first delivery yet. A purge or a give-up that the send in the webhook request finds waits for the next run of `/cron/deliver`. It ends when your endpoint answers `2xx`, `410` or `413`, the answers that also end a delivery. After any other answer, a timeout or a refused connection, as when the endpoint is still down after a delivery used all its attempts, it stays owed and goes again after 15 seconds, 1, 3 and 6 minutes, as a delivery's attempts do: at most 5 sends. A send that the end of a run cut short counts too. When the fifth send fails, the subscription lapses at once, and `/cron/deliver` counts it in `gaps_lapsed` and logs it as a warning. Your next renewal then makes the subscription again from the `cursor` it carries (SEP-3415 has a client carry the one it received last), so the loss is not silent: a typed subscription gets the lost event again, as below, and a raw one answers `truncated: true`. A renewal without a `cursor` starts from now and skips the loss. A gap that no run takes stays owed too: a subscription that expires first takes it with it, and a subscribe after the lapse starts from the `cursor` you send. While a typed subscription is owed a gap, the `cursor` of its event bodies stays at or below the gap's, and a renewal answers the `cursor` that the subscription started from, so a subscribe after a lapse from the `cursor` you kept sends the lost event again with the same `webhook-id`, or answers `truncated: true` when a purge took it. The purge check ignores the `sha`, `pr`, `repos` and field filter arguments, so a filtered subscription can get a gap for an event that its filter would have dropped. Treat a gap like `truncated: true` and persist its `cursor`, as you persist the `cursor` of each event: SEP-3415 has the client keep the most recent cursor it received. A gap's `cursor` can be lower than the `cursor` of an event that arrived before it. Both are safe to resume from, and the lower one sends more again. A gap can arrive more than once, with the same `webhook-id` while it is the same gap. A raw subscription gets a gap, with a cursor `r1.<n>` that names the newest raw event it missed, for the events that arrived while it held 100 unsent deliveries, for an event whose payload, or the `fields` of it, or the body that carries them, is over 256 KiB, for an event whose payload a purge dropped before its delivery ended, and for every other delivery that the table marks with a gap.
- `{"type":"terminated","error":{"code":-32024,"message":"Forbidden","data":{"reason":"Access revoked"}}}`: a renewal found that the caller can no longer read the target, so the subscription was deleted. Delivery is at most once.

## Secret rotation

To rotate, call `events/subscribe` again with a new `delivery.secret`. For a grace window of up to 10 minutes (never longer than the subscription's TTL), Superblink Events signs with both secrets: `webhook-signature` holds `v1,<new> v1,<old>`, so a receiver that knows either one still verifies. Superblink Events keeps one previous secret, so a second rotation inside the window drops the first one.

Give your receiver the new secret before you rotate: a handshake that the rotating call triggers is signed with the new secret only.

## Handshake

In `handshake` mode, an `events/subscribe`, a renewal included, makes Superblink Events send one signed `POST` before the call returns, unless the same Superblink Events instance verified that login and URL in the last 10 minutes:

```json
{"type": "verification", "challenge": "<nonce>"}
```

The endpoint must verify the signature and answer `2xx` within 8 seconds, with `{"challenge": "<nonce>"}`. Any other answer fails the subscribe with `CallbackEndpointError` and stores nothing. Each instance remembers a success for that login and URL for 10 minutes, in its memory. A renewal that reaches another instance, or one that started since, sends the challenge again, so on many short-lived instances, as on Vercel, expect a handshake on most renewals.

Each instance limits handshakes with two token buckets. Each login has one per destination: 5 at once, then one every 12 seconds. Each destination has one for all logins: 60 at once, then one a second. An endpoint that answers correctly gives the tokens back. The buckets are per instance, so N instances allow N times as many. A call over a limit gets `ResourceExhausted` with `data.limit` `callbackVerifications` and stores nothing. If a public endpoint can front an internal service, prefer `allowlist` mode. See [security.md](security.md#callback-urls) for how Superblink Events guards callback URLs.
