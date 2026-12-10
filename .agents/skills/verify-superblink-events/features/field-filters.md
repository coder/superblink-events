# Field filters

An agent asks for only the events it wants by a field of their data: `base_branch`, `head_branch`, `conclusion`, `author_association` or `author_login`, in `events/poll`, `events/subscribe` and the [wait tool](wait-tool.md). Each filter is named after the data field it matches. A list means any of its values, and different filters must all match.

## Sub-features

- `events/list` offers a filter only on a family whose data has the field: `ci.runs` takes `head_branch` and `conclusion`, `ci.jobs`, `ci.checks` and `ci.suites` take `conclusion`, `pr.activity` takes `base_branch`, `head_branch`, `author_association` and `author_login`, and `pr.reviews`, `pr.comments`, `pr.review_comments` and `pr.review_threads` take `author_association`. `ci.statuses` and the exact types offer none. A null field, such as the `conclusion` of a job that has not completed, matches no value. A filter that the name does not offer, an empty list or a value that is not a list of strings is `InvalidParams` for a poll and for a subscribe, and the subscribe stores nothing.
- "CI failed on main" is `ci.runs` with `actions: ["completed"]`, `head_branch: ["main"]` and `conclusion: ["failure", "timed_out"]`. "Pull requests into main to review" is `pr.activity` with the actions that ask for a review and `base_branch: ["main"]`.
- The store applies the filters before the page limit, so `maxEvents` and `hasMore` count only the matching events, a full page's cursor stands at its last matching event, and a webhook subscription is sent only them.
- `head_branch` never matches a branch of a fork. `ci.runs` and `pr.activity` events carry `from_fork`, true when the head repository is another one or, for a pull request, a fork that was deleted, and the filter matches only events whose `from_fork` is false.
- `author_association` is GitHub's value, copied as sent: that of the review's or the comment's author, of the comment that started a thread, and for `pr.activity` of the pull request's author, never the sender's. A payload without one stores no field. It is a hint, not a permission, as the payload schemas and `docs/security.md` say. Its items take only GitHub's eight values, so `member` is `InvalidParams` for a poll and a subscribe and a tool error for the wait tool, and an event stored before the field existed matches no value.
- `author_login` is the login of the account that opened the pull request, as GitHub authenticated it, never a commit author or the sender. It matches without regard to case, so `codertocat` matches `Codertocat`, and the subscription key holds it in lower case. Its items take only the form of a GitHub login, with `[bot]` at the end for an app's bot, so `-bad`, `a b` or `x[bot]y` is `InvalidParams` for a poll and a subscribe and a tool error for the wait tool. An event stored without the field matches no login. Only `pr.activity` offers it: a review or a comment names its author `user_login`.
- The subscription key sorts each list and drops repeats, so reordered or repeated values address the same subscription, and `author_login` values that differ only in case do too.
- The wait tool takes the same filters. Each narrows only the names in `types` that offer it and leaves the others whole, as `actions` does, and a filter that no name in `types` offers is a tool error that names the families that do.

## How to get to it (user POV)

As for [events/poll](events-poll.md), [events/subscribe](events-subscribe.md) and the [wait tool](wait-tool.md), with the filters in `arguments` (or in the tool's arguments). The test sends recorded GitHub payloads from `faucet/testdata`, edited to the branch, the conclusion, the `author_association` or the pull request's author that a case needs. octokit/webhooks records no payload from a fork, so the fork cases edit the head repository of a recorded one.

## Driving it with e2e

`tests/field-filters.e2e.ts`. Live: not reachable from a browser, use `run_tests {files: ["tests/field-filters.e2e.ts"]}`.

## Proof

Response: the `eventId` of each polled event is the `delivery_id` of a matching row, in order, and the receiver gets one signed request for each matching event and none for the others (`GET /cron/deliver` counts two). A refused call is -32602, and `faucet.subscriptions(marker)` stays empty. For `author_login`, a filter of `codertocat` and `Dependabot[bot]` returns the pull requests that `Codertocat` and `dependabot[bot]` opened and none of the others, though `Codertocat` sent every event. The wait tool answers an invalid login, or `author_login` with `pr.reviews`, with a tool error. Two subscriptions whose logins differ only in case, order or repeats have one `id`.
