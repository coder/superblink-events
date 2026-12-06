# Control envelopes

Superblink Events POSTs two signed bodies with a top-level `type` to a subscription's callback URL, besides the event deliveries (SEP-3415, "Non-event webhook bodies"). Each goes once, with one attempt and no retry.

## Sub-features

- `gap`: `{"type":"gap","cursor":"v2.<n>"}`, sent by `GET /cron/deliver` to a subscription that a purge overtook: the purge deleted an event of its repository and event name that it had not read, so its read position stayed below what the purge deleted. A purge that deleted only other repositories' events sends it nothing. The request goes out in the send phase, after every subscription's events are queued, and a gap that the run ended before sending stays recorded, so the next run sends it. `n` is the purge mark of the target's line, the highest place on it that a purge deleted (`faucet_event_lines.purged_through`), never the global `purged_through` that `/cron/purge` replies. Resuming from that cursor replays every event that still exists. The run reports the subscription in `gaps` and in `gaps_sent` or `gaps_failed`. Events keep flowing. A second run sends no second gap.
- `gap` after a give-up: a delivery that ended without the event (`413`, `attempts_exhausted`, `window_expired`, `event_too_large`, `event_malformed`, `event_purged`) owes the subscription a gap, and `410`, `repo_mismatch` and the reasons that end the subscription owe none. The give-up records it with the end of the delivery (`faucet_subscriptions.lost_through` and `lost_after`), and the envelope goes out in the next run of `/cron/deliver`, or in the same run when a worker had not taken its first delivery yet, so its count is in `gaps_sent` or `gaps_failed` of either run and never in `gaps`. `n` is the place below the lost event, or below an earlier event of the subscription that was still unsent, and never below the line's purge mark. `events/poll` from it returns the lost event, and `events/subscribe` with it after a lapse sends it again with the same `webhook-id`. A subscription owed a purge gap too gets one envelope with the purge mark. A raw subscription's gap names the newest raw ID it missed (`r1.<n>`).
- `terminated`: `{"type":"terminated","error":{"code":-32024,"message":"Forbidden","data":{"reason":"Access revoked"}}}`, sent by `events/subscribe` when a renewal of an existing subscription fails the repository access check with no access. The subscription is deleted and the renewal still answers `-32024`. A second renewal finds nothing to end and sends nothing. A renewal that keeps its access, a first subscribe that is denied, a rejected token and a failed access check send nothing.
- Both: `webhook-id` is `msg_<type>_` and 22 URL-safe characters, new for each envelope. The signature is Standard Webhooks, keyed with the secret that the subscription stored (for `terminated`, never the secret in the renewal). The headers are those of an event, with `X-MCP-Subscription-Id`. An endpoint that answers anything but 2xx makes a failed send: it is counted (`gaps_failed`, or `Service.Terminations()`), logged once with its category and never retried. No log line holds the secret or the callback URL.

## How to get to it (user POV)

An agent that subscribes and then goes quiet through a purge, or whose endpoint refused an event with 413 or failed it five times, learns that it missed events when the `gap` envelope reaches its endpoint, and resumes from the cursor. An agent whose access to the repository was removed learns it when its next renewal fails, and its endpoint gets `terminated` once.

## Driving it with e2e

`tests/envelopes.e2e.ts`, on a Superblink Events server that the test starts with `withDeliveryFaucet`, so that the purge deletes no other test's events. A gap test subscribes, stores two events and ages them with `faucet.backdate(deliveryId, 40)`, runs `cronJob('purge')`, stores a fresh event, then runs `cronJob('deliver')`. A give-up gap test subscribes an endpoint `toolarge-once`, stores a run, and runs `cronJob('deliver')` twice: the first gives up, the second sends the gap. `exceptGapSends(reply)` drops `gaps_sent` and `gaps_failed` from a reply, because the gap can go out in either run, and the test counts the envelopes on the receiver instead. A terminated test runs on a delivery Superblink Events server with the browser login and subscribes as the person (`started.as('person')`), whose access the stub decides, then calls `receiver.revoke(repoId)` and renews with the same params. `envelopeRequests(receiver, at, type)` returns the envelopes of one type, and `expectSignedEnvelope` checks what each owes the receiver.

## Proof

Response: the reply of `/cron/deliver` has every count, with `gaps_sent` or `gaps_failed` set. Receiver: the request has a `valid` signature, which the receiver's own Node HMAC computes, a `msg_<type>_` webhook-id, the subscription's ID and no credential, and the body is exactly `{type, cursor}` or the SEP's `terminated` object. The cursor equals `v2.` and `faucet.repoMark(repoId)`, and `events/poll` from it returns the surviving event. A give-up's gap cursor equals `v2.` and the lost row's `repo_seq` less one, `events/poll` from it returns the lost event, and a subscribe with it after `faucet.expireSubscriptions` delivers the event with the `webhook-id` of the refused attempt. Store: after `terminated` the subscription row is gone. Log: one line per envelope, and no secret and no token of the callback URL.

## Charters

No charter. Every check needs the receiver's records, the cron secret and a purge of a database that the test owns.

## Gotchas

- A purge deletes the old events of the whole table, so a test that purges runs on its own Superblink Events server (`withDeliveryFaucet`). Events must be stored after the subscription, or the subscription starts above them.
- The receiver answers an envelope like an event: the behavior `ok` needs a valid signature and answers 200, `fail500` answers 500, and an envelope counts as one of the requests that a `-once` behavior counts, so `toolarge-once` answers the gap after the 413 with 200.
- `Service.Terminations()` has no route. The e2e test checks the log line for a failed `terminated`, and the Go test checks the counter.
- A GitHub rate limit (429, or 403 with no quota left, `Retry-After` or a message that names the limit) is a failed check and ends nothing, while any other 403 is no access. The stub cannot make GitHub's limiter answer, so only the Go tests (`TestTokenAuthorizerRepoID`, `TestRenewalDuringAGitHubRateLimit...`) pin it.
