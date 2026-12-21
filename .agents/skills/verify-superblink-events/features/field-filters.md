# Field filters

An agent asks for only the events it wants by a field of their data: `base_branch`, `head_branch`, `conclusion`, `author_association`, or a sender or author login or ID, in `events/poll`, `events/subscribe` and the [wait tool](wait-tool.md). A list means any of its values, and different filters must all match.

## Sub-features

- `events/list` offers `sender_login` and `sender_id` on every typed family and exact type, and `author_login`, `author_id`, `author_member_of` and `sender_member_of` on every PR family and exact type. Only families take the other filters in [the table](../../../../docs/events.md). A null field, such as the `conclusion` of a job that has not completed, matches no value. A filter that the name does not offer, an empty list or a value that is not a list of strings is `InvalidParams` for a poll and for a subscribe, and the subscribe stores nothing.
- "CI failed on main" is `ci.runs` with `actions: ["completed"]`, `head_branch: ["main"]` and `conclusion: ["failure", "timed_out"]`. "Pull requests into main to review" is `pr.activity` with the actions that ask for a review and `base_branch: ["main"]`.
- The store applies the filters before the page limit, so `maxEvents` and `hasMore` count only the matching events, a full page's cursor stands at its last matching event, and a webhook subscription is sent only them.
- `head_branch` never matches a branch of a fork. `ci.runs` and `pr.activity` events carry `from_fork`, true when the head repository is another one or, for a pull request, a fork that was deleted, and the filter matches only events whose `from_fork` is false.
- `author_association` is GitHub's value, copied as sent: that of the review's or the comment's author, of the comment that started a thread, and for `pr.activity` of the pull request's author, never the sender's. A payload without one stores no field. It is a hint, not a permission, as the payload schemas and `docs/security.md` say. Its items take only GitHub's eight values, so `member` is `InvalidParams` for a poll and a subscribe and a tool error for the wait tool, and an event stored before the field existed matches no value.
- In a wait with `pr.activity`, `author_login` narrows only that family. `author_id` narrows all PR names. The sender made the change. The author opened the pull request, wrote the review or comment, or started the thread. `author_login` matches `user_login` on reviews, comments and threads. IDs are positive decimal strings. Neither filter matches an event that lacks its field.
- The subscription key sorts each list and drops repeats, so reordered or repeated values address the same subscription, and login values that differ only in case do too.
- Membership filters never appear in event data. A repository grant alone gets `Forbidden` for a poll or subscribe, and a wait error. The Go integration tests in `faucet/memberfilters_test.go` exercise authorized matches with a private roster and Postgres.
- The wait tool takes the same filters. Membership filters require only PR names. Each other filter narrows only the names in `types` that offer it and leaves the others whole, as `actions` does, and a filter that no name in `types` offers is a tool error that lists the names that do.

## How to get to it (user POV)

As for [events/poll](events-poll.md), [events/subscribe](events-subscribe.md) and the [wait tool](wait-tool.md), with the filters in `arguments` (or in the tool's arguments). The test sends recorded GitHub payloads from `faucet/testdata`, edited to the branch, the conclusion, the `author_association` or the pull request's author that a case needs. octokit/webhooks records no payload from a fork, so the fork cases edit the head repository of a recorded one.

## Driving it with e2e

`tests/field-filters.e2e.ts`. Live: not reachable from a browser, use `run_tests {files: ["tests/field-filters.e2e.ts"]}`.

## Proof

Response: the `eventId` of each polled event is the `delivery_id` of a matching row, in order, and the receiver gets one signed request for each matching event and none for the others (`GET /cron/deliver` counts two). A refused call is -32602, and `faucet.subscriptions(marker)` stays empty. For `author_login`, a filter of `codertocat` and `Dependabot[bot]` returns the pull requests that `Codertocat` and `dependabot[bot]` opened and none of the others, though `Codertocat` sent every event. The wait tool rejects an invalid login. On a dismissal it matches the reviewer as author and the account that dismissed the review as sender. Two subscriptions whose logins differ only in case, order or repeats have one `id`.
