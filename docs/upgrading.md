# Upgrading

The server applies every schema change at start (on Vercel, in production only, see [deploy.md](deploy.md#previews-are-off-on-purpose)). This page lists what else an upgrade asks of you.

## To subscriptions that survive a repository made again (migration 32)

A subscription whose repository was deleted moves to the one that has its name now (see [security.md](security.md#repository-names)).

- **Tick Repositories** in the GitHub webhook's events, or Superblink Events doesn't learn of a deletion. It learns of none from before the upgrade: unsubscribe and subscribe again for those.
- **The migration** `000032_repo_deleted` adds an empty column to `faucet_repos`.
- **A host that embeds Superblink Events:** a `Store` of your own needs `RecordRepositoryDeleted` and `DeletedRepositories`, and must pass the new `storetest` subtest.

## To subscriptions that follow a repository (migrations 29 to 31)

A subscription, the `repos` of a subscription, and a `repo:` grant now follow a repository by its ID, so a rename ends none of them (see [security.md](security.md#repository-names)). Superblink Events takes a repository's name from its latest delivery, whatever the event, and no longer asks GitHub about repositories. What the sections below say about a quarantined repository no longer applies. A repository that is quarantined at the upgrade is found by its names again, but no `org:` grant covers it until you settle its owner (see [security.md](security.md#repository-names)). A quarantined account works as before.

- **Stale names correct themselves** with the next delivery of each repository. A subscription by `repo` that is live at the upgrade keeps the repository that it had. One with `repos` takes the repositories that its names find at its next renewal, so one that lists an old name which another repository holds by now gets that one: subscribe again with the current name.
- **`repo:` grants made before** hold no ID, and cover whichever repository their name finds. To bind one, set it again with `faucet clients update`. That ends the client's membership subscriptions, as any change of a grant does.
- **The migrations** are `000029_repo_names`, `000030_raw_lease_repos` and `000031_repo_grant_ids`. The first reads `faucet_events` once, for the names that its events carried. `faucet_repo_renames` stays and has no reader.
- **A rolling deploy:** an instance of the build before that is already running keeps working, and renews by name as before. It reads no `repo:` grant with an ID, so set no `repo:` grant until every instance runs the new build. One that starts after the migrations can't (`no migration found for version 31`).
- **A rollback** past these migrations must also apply their down files, the newest first (see [deploy.md](deploy.md#rolling-back)). They forget which repository each subscription had and take the IDs off the `repo:` grants, which the build before reads by name. So before a rollback, compare the grants in `faucet clients list` with the names on GitHub, because another repository can have a grant's name by now. The down file of migration 31 also ends the membership subscriptions of every client whose `repo:` grant has an ID, because the database takes the grant without its ID for another one. Their subscribers must subscribe again.
- **A host that embeds Superblink Events:** `Service.RedeliveryWants` and `Store.RenameRepository` are gone. Give `Service.RawWants` to `redelivery.Deps.Wants`. An `Authorizer` needs `RepoByIDFresh`, `EventFilter.Repos` replaces `RepoNames`, and a `Store` of your own must pass the new `storetest` subtests.

## To one MCP endpoint for all webhook sources

`/webhooks/mcp` serves every [webhook source](webhook-sources.md#read-several-sources) that the caller may read, with one login. The endpoint of each source stays as it is, and so does every client. There is no migration, and the firewall rule "Rate limit MCP" already covers the path.

- **A client can hold several `source:` grants**, and is then for `/webhooks/mcp`. `faucet clients update -add-grant` adds a grant and keeps the others.
- **During a rolling deploy**, an older instance answers 404 on the new path and refuses a login for it. Connect agents after the deploy.
- **A host that embeds Superblink Events** serves the endpoint with `Service.RegisterSources`, and `oauth.ServerDeps.Sources` lets its login server issue tokens for it. A `SourceAccess` of your own must add `SourceNames`, and a `SourceStore` must add `SourcesOfReader`. `oauth.SourcesOfGrants` replaces `oauth.SourceOfGrants`.

## To MCP endpoints for webhook sources

Agents read a [webhook source](webhook-sources.md#read-a-source) at `/{source}/mcp`, with a browser login or as a service client. Nothing changes at `/github/mcp`, there is no migration, and nobody reads a source until you allow them.

- **On Vercel, publish the changed firewall rule** "Rate limit MCP" (see [deploy.md](deploy.md#firewall)). It now covers every path that ends in `/mcp`. Until then the new endpoints have no limit per IP.
- **A client that holds a `source:` grant** and was made for `/github/mcp` reads nothing with it. Make a client again with `faucet clients create -grant source:<name>`, which now picks the endpoint of the source and takes no other grant beside it.
- **During a rolling deploy**, an older instance answers 404 on the new paths and refuses a login for them. Connect agents after the deploy.
- **A host that embeds Superblink Events** serves a source with `Service.RegisterSource` and the new `Deps.SourceAccess`, and lets its login server issue tokens for the endpoints with `oauth.ServerDeps.Sources`. Without them nothing changes. A `faucet.Store` of your own must return `ScanPage.EventIDs` in place of `ScanPage.Events`, and find the reader of a subscription to a source by the `connection_id` of its arguments.

## To receiving webhooks of sources

`POST /webhook/{source}` takes the signed webhooks of the [sources](webhook-sources.md) that an operator added, and stores them. Nothing changes for GitHub's webhooks, there is no migration, and a server without `FAUCET_WEBHOOK_KEY` answers 503 on the new route.

- **During a rolling deploy**, an older instance answers 404 on the new route, and the sender tries again. Register a sender after the deploy.
- **On Vercel, publish the new firewall rule** "Rate limit source webhooks" (see [deploy.md](deploy.md#firewall)). Vercel doesn't read the file at deploy.
- **A host that embeds Superblink Events** can mount `inbound.Receiver` (`faucet/inbound`), which stores through the new `Service.IngestSourceEvent`.

## To the commands for webhook sources (migration 28)

`faucet sources` adds and manages [webhook sources](webhook-sources.md). Nothing receives or serves them yet, and settings, routes and answers do not change.

- **The migration** `000028_source_secrets` makes two new tables and waits for no request. An instance of the build before that starts after it can't (`no migration found for version 28`).
- **At start, a server with `FAUCET_WEBHOOK_KEY`** writes the public key for the secrets of sources to the database, and a Vercel preview doesn't. Servers that share a database must share `FAUCET_WEBHOOK_KEY`: the newest key counts, and a server with another one can't read the secrets set since (see [deploy.md](deploy.md#rotating-faucet_webhook_key)).
- **A rollback** past the migration must also apply its down file (see [deploy.md](deploy.md#rolling-back)), which deletes the secrets of every source.
- **A host that embeds Superblink Events:** `faucet.SourceStore` has new methods for the keys and the secrets, and `storetest.RunSources` checks them.

## To storage for webhook sources (migrations 25 to 27)

This prepares the store for webhooks of other senders than GitHub. Nothing receives or serves them yet, and settings, routes and answers do not change. Every cursor stays good, those of `all` included.

- **The migrations** are `000025_webhook_sources`, `000026_source_line_marks` and `000027_source_events`. The first adds the sources, their readers and a column of the subscriptions, and the second widens the checks of `faucet_event_lines`. The third adds three columns to `faucet_events` and builds three indexes on it while it holds a lock on the table, so webhook deliveries wait for it. Its time grows with the rows that the retention keeps. It rewrites no row. They are three so that none locks two tables that a running instance uses, which could deadlock with it, fail the migration and leave the schema dirty.
- **A rolling deploy:** an instance of the build before that is already running keeps working. One that starts after the migrations can't (`no migration found for version 27`).
- **A rollback** past these migrations must also apply their down files, the newest first (see [deploy.md](deploy.md#rolling-back)). They delete every source with its events, subscriptions, readers and grants. Once sources have sent events, a cursor of `all` can then repeat GitHub events, and skips none.
- **A GitHub delivery whose `X-GitHub-Delivery` starts with `source:`** gets 400. GitHub sends a GUID there and does not sign it, so nobody can use a kept body to take the place of a source's event.
- **A host that embeds Superblink Events:** a `faucet.Store` of your own must set the new `Event.AllPosition`, which is the event ID as long as you store no source's events, because `Target.PositionOf` reads it for `all`. `ParseTarget` takes a source ID as its last argument. `oauth.BindGrants` and `oauth.RebindGrants` take an `oauth.GrantNames`, which also finds sources by name. A store that keeps sources implements `faucet.SourceStore` and must pass `storetest.RunSources`.

## To sender and author filters

Wait until every instance runs the new build before using the new [account filters](events.md#field-filters). An older instance can send a subscription events that its filters exclude, or skip reviews and comments whose author it cannot match. End those subscriptions before rolling back. A store of your own must match integer fields by their decimal text.

Existing waits with `pr.activity` and `author_login` keep returning all the other names they request. For example, a wait that also names `pr.reviews` still gets reviews by anyone. To filter both by the same account, use `author_id`. To select different authors, run separate waits with independent cursors.

Migrations 23 and 24 add a private roster, per-event membership observations and subscription grant enforcement. They leave existing events without membership observations. Membership filters require [additional configuration](deploy.md#membership-filters). If you embed the library, leave them off unless the store separates private observations from event data and enforces grant revocation on queued deliveries.

Before a rollback, remove membership grants and end subscriptions that use new filters. The previous build can ignore unknown filters. Rolling back the migrations removes the subscription checks and permanently deletes the stored rosters and membership observations. It leaves the public event data intact.

## To a gap that waits for its endpoint (migration `000022_gap_attempts`)

This came in [#99](https://github.com/coder/superblink-events/pull/99). Settings and routes do not change. A gap used to get one send and end whatever the answer, so an endpoint that was down when a delivery gave up never learned of the loss, and the `cursor` of the next event passed the lost one. Now a gap stays owed until the endpoint takes it, for as many sends as a delivery's attempts, and then the subscription lapses (see [webhooks.md](webhooks.md#control-messages)).

- **Subscribers get each gap until their endpoint takes it, at most 5 times.** A gap ends at a `2xx`, `410` or `413`, and after any other answer goes again after 15 seconds, 1, 3 and 6 minutes, as a delivery's attempts do. Every send of one gap carries the same `webhook-id`, an HMAC under `FAUCET_WEBHOOK_KEY` where it used to be random, so a receiver that deduplicates on it drops a repeat. A receiver that answers a gap with an error to refuse it gets it 5 times and then loses its subscription: answer `410` instead.
- **When the fifth send fails, the subscription lapses at once.** The subscriber's next renewal makes it again from the `cursor` that the renewal carries: a typed one sends the lost event again, or answers `truncated: true` when a purge took it, and a raw one answers `truncated: true`. A subscriber that renews without a `cursor` starts from now and skips the loss. `/cron/deliver` counts each lapse in the new `gaps_lapsed`.
- **The `cursor` of a typed event body stays at or below an owed gap's**, and below the target's purge mark for a purge gap. A subscriber that lapses before the gap arrives gets the lost event again from the `cursor` it kept, or `truncated: true`. While a gap is owed, the `cursor` can stay put across many events, and a resume from it sends them again under their `webhook-id`s.
- **The migration** adds `faucet_subscriptions.gap_attempts` and `faucet_raw_gaps.attempts`, the count of sends of the gap that is owed, at 0 for every row, so a gap that is owed at the upgrade gets 5 sends from then on. After a failed send, `gap_lease_until` and `faucet_raw_gaps.lease_until` hold the time that the next send is due.
- **A rolling deploy:** an instance of the build before that is already running and takes an owed gap sends it once, with a random `webhook-id`, and ends it whatever the answer, and its event bodies do not hold the `cursor`. It does not set the count back to 0, so when it ends a gap that the new build sent and then records the subscription's next gap itself, that gap gets fewer than 5 sends. One that starts after the migration can't (`no migration found for version 22`).
- **A rollback** past this migration must also apply its down file (see [deploy.md](deploy.md#rolling-back)). It drops the two columns and changes no gap: a gap still owed after a failed send goes out from the build before once, at the time its next send was due, and ends whatever the answer.
- **The log:** "the gap envelope was not delivered" carries `attempt`, `retry`, which says whether the gap goes again, and `retry_at` when it does. A lapse logs the warning "the endpoint took none of the 5 sends of a gap, the subscription lapsed" with the subscription, and "deliveries run" carries `gaps_lapsed`. `gap_owed` of "webhook given up" says whether the store recorded a gap, so it is `false` for a dead delivery whose subscription the store deleted.
- **A host that embeds Superblink Events:** `Store.ClaimDelivery` must hold `DeliveryClaim.Watermark` at an owed gap, and `Store.FinishDelivery` and `RawStore.FinishRawDelivery` must set the new `FinishResult.GapOwed` when they record a gap. `Store.ClaimGap` and `RawStore.ClaimRawGap` must count the send in the new `GapRef.Attempt`, the new `Store.FailGap` and `RawStore.FailRawGap` record when the next send is due or lapse the subscription, and `FinishGap`, `FinishRawGap` and a gap that starts while none is owed set the count back to 0. A `Store` of your own must pass the new `storetest` subtests.

## To sends inside the webhook request

The GitHub webhook request that stores an event now sends the deliveries that the event queued before it answers, so a subscriber no longer waits for `/cron/deliver` (see [webhooks.md](webhooks.md#latency)). It needs no migration.

- **It is on by default.** `FAUCET_WEBHOOK_SEND_ON_INGEST=false` turns it off. A host that embeds Superblink Events gets it only with `WebhookDeps.SendOnIngest`.
- **GitHub's answer waits for the sends,** up to 8 seconds after the request arrived, and the request holds its function that long on Vercel.
- **`/cron/deliver` counts less.** Its `enqueued`, `claimed` and `delivered` leave out what the webhook requests sent. Each of those requests logs a `deliveries run at ingest` line with the same fields.
- **A rolling deploy:** an instance of the build before sends nothing in the webhook request, so the events that it stores wait for `/cron/deliver` as before.

## To a gap for each lost delivery (migration `000021_lost_gaps`)

This came in [#98](https://github.com/coder/superblink-events/pull/98). A delivery that ended without its subscriber getting the event used to end in silence for a typed subscription, and for a raw one on a `413`, its last attempt or the end of its window. Now each such give-up owes the subscription a `gap` control message (see [webhooks.md](webhooks.md#control-messages)).

- **Subscribers get a gap** after a `413`, a body too large to send or that cannot be built, the last failed attempt, the end of the window or a purge of the event, and after a secret that does not open, or the arguments of a raw subscription that do not decode, when a renewal sealed a new secret first, so the subscription stays. A typed gap's cursor is the place below the lost event, or below an earlier event that was still unsent, so a resume from it gets the lost event again while it is stored. A `410`, an event outside the grant and the end of a subscription owe none. A receiver that took every `gap` for a purge must now also take one for a give-up, and must not keep only the highest gap `cursor`: persist the one it received last.
- **The migration** adds `faucet_subscriptions.lost_through` and `lost_after`, the lost gap that a subscription is owed and the place its cursor names, and an index on the rows that owe one. It changes no row.
- **A rolling deploy:** an instance of the build before that is already running sends no lost gaps and records none for its own give-ups. When it sends a purge gap to a subscription that also owes a lost gap, the subscription gets the lost gap from the new build after it, one gap more. One that starts after the migration can't (`no migration found for version 21`).
- **A rollback** past this migration must also apply its down file (see [deploy.md](deploy.md#rolling-back)). It drops the two columns, and the lost gaps still owed go with them: those subscribers never get them.
- **A host that embeds Superblink Events:** `Store.FinishDelivery` takes `Finish.Gap` for a typed give-up and for every `FinishDead`, and records the lost gap with the end of an accepted attempt (for a `FinishDead` only when the subscription stays), `Store.ClaimGap` hands it out with the cursor that `GapClaim.Cursor` names, and `Store.FinishGap` ends it as far as the new `GapRef.LostThrough`. `RawStore.FinishRawDelivery` gets `Gap` for more reasons than before, `FinishDead` among them, and records it for a `FinishDead` only when the subscription stays. A `Store` of your own must pass the new `storetest` subtests.

## To Superblink Events in the server's output

This came in [#94](https://github.com/coder/superblink-events/pull/94). It needs no migration, and settings, routes, tokens and sealed values do not change. What the server shows and sends says Superblink Events where it said faucet:

- Webhook deliveries send `User-Agent: superblink-events-webhook`, and handshakes `superblink-events-webhook-verification`. A receiver that matches the old value must change.
- Calls to GitHub send `User-Agent: coder-superblink-events`.
- The MCP server's `serverInfo` names `superblink-events`, with the title `Superblink Events`.
- Error messages, log lines and the login pages name Superblink Events. A log query that matches the old text must change.

## To the module path `github.com/coder/superblink-events`

This came in [#81](https://github.com/coder/superblink-events/pull/81). It needs no migration, and the server, its settings and its routes do not change. A host that embeds Superblink Events imports `github.com/coder/superblink-events/faucet` and the packages under it instead of `github.com/coder/faucet/...`. The package names stay the same.

## To names that GitHub confirms (migration `000020_owner_quarantine`)

This came in [#93](https://github.com/coder/superblink-events/pull/93). It changes how a host that records repositories (with `FAUCET_PUBLIC_URL`) moves the names that a `repo:` grant resolves through (see [security.md](security.md#repository-names)).

- **Superblink Events asks GitHub before a delivery changes a name that it holds**, at `FAUCET_GITHUB_API_URL`, with no token: `GET /user/{id}` before it moves an account's login, and `GET /repositories/{id}` for each rename or transfer that it has not judged. The host must reach that URL. GitHub allows 60 such requests an hour for each IP address. One process runs at most 4 lookups at once, and each holds one database connection while it runs. A delivery's lookups, with its waits for a free lookup and for another delivery's lookup of the same name, end 4 seconds after the first wait starts. A lookup that gets no slot or no lock in that time asks nothing.
- **A login moves only to the one that GitHub gives the account.** A delivery sent again, by Superblink Events' redelivery, by a hook admin, or by someone who kept its body, gives no account an old login back. When GitHub does not answer, the account and the account that holds the delivered login are quarantined: they hold no login, and grants that read their repositories by name refuse, until a later delivery of the account gets GitHub's answer. GitHub answers 404 without a token for an [Enterprise Managed User](https://docs.github.com/en/rest/users/users#get-a-user-using-their-id), or a GitHub App bot in an organization that uses them, so such an account stays quarantined after a rename until you write its login, and so does every renamed account of a GitHub Enterprise Server that answers no request without a token (see [security.md](security.md#repository-names)).
- **A public repository takes the names that GitHub gives it** on each rename or transfer, and a quarantine of it lifts then. An answer that still gives the name that the rename moved it from quarantines it instead, until a later rename or transfer that GitHub answers, or until you write its current name to its row. A private one moves as before, from the name that Superblink Events holds.
- **No rename lifts a quarantine.** Before, a fresh rename from the name that Superblink Events held lifted it. Now only GitHub's answer for a public repository, or the row update in [security.md](security.md#repository-names), does. Look for `a rename or transfer of the repository never reached Superblink Events` in the logs to find a quarantined repository, and for `GitHub did not give the account a login` to find a quarantined account.
- **The migration** adds `faucet_owners.quarantined_at`, and makes the unique login of `faucet_owners` hold for accounts that are not quarantined. An account that gives its login up to another is now quarantined instead of deleted. The down file deletes the quarantined accounts, which the build before reads as accounts that Superblink Events has not seen.
- **A host that embeds Superblink Events:** `Deps` takes `GitHubAPIURL`, which `RecordRepositories` needs, and `GitHubClient`. `Store.RenameRepository` takes the lookup that it calls under the repository's lock and no longer lifts a quarantine without an answer, `Store.ConfirmOwner` is new, `Store.AddOwner` reports whether it added the account, and `Store.OwnerByID` returns `ErrQuarantinedOwner` for a quarantined account. A `Store` of your own must pass the new `storetest` subtests.

## To a login that checks the GitHub authorization it replaces

This came in [#84](https://github.com/coder/superblink-events/pull/84). It changes nothing for a host with the browser login off.

- **A login of a user whose stored GitHub tokens GitHub no longer takes ends that user's other sessions**, and the codes that no client has redeemed yet. When GitHub takes them, the other sessions stay (see [browser-login.md](browser-login.md#how-a-session-ends)).
- **A host that embeds Superblink Events:** `oauth.LoginStore.ApproveAuthRequest` takes an `alive` check that the store runs while it holds the user's connection, and a `LoginStore` of your own must pass the new `storetest` subtests.

## To renames taken once (migration `000019_repo_renames`)

This came in [#83](https://github.com/coder/superblink-events/pull/83). It fixes how a host that records repositories (with `FAUCET_PUBLIC_URL`) moves a repository's name, which a `repo:` grant resolves through (see [service-accounts.md](service-accounts.md#grants)).

- **A rename or transfer whose write fails is answered 500**, so GitHub records the failure and redelivery asks for it again. Every other delivery whose repository write fails goes on as before.
- **A rename or transfer from a name that Superblink Events does not hold now unbinds the repository**, and logs `a rename or transfer of the repository never reached Superblink Events`: Superblink Events quarantines it, and no grant reads it by name until a fresh rename or transfer from the name that Superblink Events holds, or until you write its current name to its row in `faucet_repos` (see [security.md](security.md#repository-names)). Before, it changed nothing and left the old name bound. One that redelivery asked for still changes nothing then.
- **The migration** adds `faucet_repo_renames`, which keeps the SHA-256 of each rename or transfer that Superblink Events took, so the same body never moves a name twice, and `faucet_repos.quarantined_at`. A body that Superblink Events took before the migration has no row (see [security.md](security.md#repository-names)). The down file drops both, which gives a quarantined repository its stale name back.
- **Bodies signed before the migration:** someone who kept one, such as a hook admin, can send it again once, and Superblink Events takes it as new. To make those bodies useless, give the hook a new secret and `GITHUB_WEBHOOK_SECRET` the same value after the deploy. GitHub signs with the new secret at once, so deliveries that arrive before Superblink Events runs with it fail and need a redelivery.
- **A rolling deploy:** an instance of the build before that is already running keeps taking renames as before, with no row of their bodies. One that starts after the migration can't (`no migration found for version 19`).
- **A host that embeds Superblink Events:** `Store.RenameRepository` takes a `RepositoryRename` and returns a `RenameOutcome`, and a `Store` of your own must pass the new `storetest` subtests. Give `Service.RedeliveryWants` to `redelivery.Deps.Wants` instead of `Service.RawWants`, so that redelivery asks for a failed rename again.

## To cursors per target (migration `000018_target_lines`)

This came in [#78](https://github.com/coder/superblink-events/pull/78). A cursor used to be Superblink Events' event ID, which counts the events of every repository, so a caller of one repository could tell from its cursors how many events, and when, other repositories received. A cursor is now a place among the events of the target that the call names, written `v2.<n>` (see [events.md](events.md#cursors)).

- **A `v1.` cursor restarts once.** `events/poll`, the wait tool and `events/subscribe` answer it with `truncated: true` and start at the newest event of the target, never with an error. A client loses at most the events between its stored cursor and the upgrade, and hears so. Webhook bodies and gap envelopes carry `v2.` cursors from the first run of this build.
- **The wait tool's `cursor` is a string**, in its input and its result, the same string that `events/poll` returns, and each event's `id` is its place among the target's events. The input schema refuses the old integer cursor, and the error names `cursor`. A client that stores the integer must store the string instead.
- **The migration** numbers every row of `faucet_events` per repository and per owner and builds two unique indexes, while it holds the lock of the migration and a lock on the table, so webhook deliveries wait for it. Its time grows with the rows that the retention keeps. It also adds `faucet_event_lines`, the purge mark of each target, and the start position of every subscription. The down file drops all of them.
- **A rolling deploy:** an instance of the build before that is already running keeps working, but one that starts after the migration can't (`no migration found for version 18`). Triggers number the events that it stores and raise the purge marks of what it purges, and a subscription that it stores gets the position of its cursor. Its answers and webhooks still carry `v1.` cursors, so a client that reaches both builds during the deploy may restart once with `truncated: true`.
- **The build before refuses `v2.` cursors.** Its `events/poll` and `events/subscribe`, renewals included, answer -32602 (`cursor is not one this server returned`), and its wait tool takes only an integer cursor. During the deploy, a client that gets this error retries the same call, which reaches the new build once the deploy ends.
- **A rollback** past this migration must also apply its down file (see [deploy.md](deploy.md#rolling-back)), because the build before can't start against it. From then on every `v2.` cursor gets that error, so a client must call again without it. A renewal of a live subscription keeps the subscription's own start and loses nothing. A poll or a wait starts at the newest event, so it misses the events after its cursor. Deploying this build again restarts each `v1.` cursor once more.
- **A host that embeds Superblink Events:** a `faucet.Store` of your own must number each target's events (`Event.RepoPosition`, `Event.OwnerPosition`), serve `PollEvents` by position and `ScanEvents` by event ID, replace `CursorAt` with `PositionAt`, and implement `StartSubscription`, which works out a subscription's start in one snapshot. It must keep `Subscription.Position`, count it on the new target's line when a renewal changes the target, count in the watermark only the unsent events of the current target, and return the watermark and gap cursor as positions. It must pass the new `storetest.Run` subtests.

## GitHub tokens are refused

This came in [#76](https://github.com/coder/superblink-events/pull/76). It needs no migration. **Turn on the [browser login](browser-login.md) in production before you deploy it**: from this release a person has no other way in, and a caller that sends a GitHub token gets 401.

- **A GitHub token as the bearer token is refused.** `/github/mcp` and `/mcp` answer it as they answer a request with no token: 401, with the `WWW-Authenticate` challenge that names the endpoint's metadata. Superblink Events sends it nowhere. GitHub's `GET /repos/{owner}/{name}` answers a fine-grained token that holds only the `Metadata` permission, or a user token of another GitHub App, for a private repository whose pull requests and checks that token cannot read, and no GitHub API says what a fine-grained token may read (see [security.md](security.md#access-to-events)).
- **What a caller does instead.** A person's coding agent drops its token and connects with none, and its user logs in through a browser (see [browser-login.md](browser-login.md#what-the-user-sees)). A service agent logs in as a client that an operator makes, with its secret or with its workload's own token (see [service-accounts.md](service-accounts.md)).
- **The server needs a public URL.** It refuses to start without `FAUCET_PUBLIC_URL`, and the error names it. On Vercel production an unset one is still `https://` and `VERCEL_PROJECT_PRODUCTION_URL`. A preview or development deployment never takes that URL, so it exits at start unless `FAUCET_PUBLIC_URL` is set for it (see [deploy.md](deploy.md#the-public-url)). For a local run, `http://localhost:8080` will do.
- **`/cron/purge`** always answers `expired_access_tokens`, `expired_auth_requests`, `ended_sessions`, `unused_connections` and `unused_access_checks`. Before, it left them out without `FAUCET_PUBLIC_URL`.
- **A rolling deploy:** until every instance runs this build, an instance of the build before still takes a GitHub token.
- **A host that embeds Superblink Events:** `TokenAuthorizer.Authenticate` and `AccessCache` are gone. `TokenAuthorizer` still answers `RepoID` and `RepoIDFresh` for a principal from `NewPrincipal`, for a GitHub token that the host got itself, as the browser login of `faucet/oauth` does (see [security.md](security.md#principals-and-scopes)).

## To clients updated in place

This came in [#74](https://github.com/coder/superblink-events/pull/74). It needs no migration.

- **A token of a service holds only the scopes that its client holds now.** Before, a token kept every scope that it was issued with until it expired. No client could lose a scope before, so this changes nothing for one made earlier.
- **A rolling deploy:** until every instance runs this build, an instance of the build before lets a token use every scope that it was issued with, so a narrowed `-scope` reaches it only when the token expires, 15 minutes at most. Grants reach every instance at once.
- **A host that embeds Superblink Events:** an `oauth.Store` of your own must also implement `UpdateClient`, which takes an `oauth.ClientUpdate`, and pass the new `storetest.RunOAuth` subtests.

## To workload logins (migration `000017_workload_trusts`)

This came in [#63](https://github.com/coder/superblink-events/pull/63) and, with the token exchange, [#65](https://github.com/coder/superblink-events/pull/65). A Vercel function or a Kubernetes pod can now log in as a service client with the token that its platform signs for it (see [service-accounts.md](service-accounts.md#log-in-with-a-workload-identity)). Nothing changes until an operator runs `faucet clients trust`.

- **`faucet clients trust`** refuses the issuers of GitHub Actions (github.com and GHE.com) and gitlab.com, which the build of #63 took. A rule for them that it stored matches no token: remove it with `faucet clients untrust`.
- **The migration** lets a client have no secret and adds `faucet_workload_trusts`, which holds the trust rules. The down file deletes every trust rule, of every client, and gives each client without a secret an all-zero secret hash, which no known secret hashes to, so the build before gives it no token. The up file turns that hash back into no secret, but the rules are gone: add them again with `faucet clients trust`.
- **The metadata** lists `urn:ietf:params:oauth:grant-type:token-exchange` in `grant_types_supported` and `none` in `token_endpoint_auth_methods_supported`, also with the browser login off. A service client logs in with its secret as before, and the revocation endpoint takes the same methods as before.
- **A rolling deploy:** until every instance runs this build, an instance of the build before answers a token exchange `unsupported_grant_type`.
- **A host that embeds Superblink Events:** an `oauth.Store` of your own must also implement `AddTrustRule`, `TrustRules` and `RemoveTrustRule` and pass the new `storetest.RunOAuth` subtests, and `oauth.Client.SecretHash` is now a pointer, nil for a client with no secret. `oauth.ServerDeps.WorkloadKeys` sets up the client that fetches the keys of issuers, which Superblink Events builds with `faucet.NewHTTPClient`. Leave it at its zero value in production: `AllowInsecureLoopback` is for tests, and `oauth.NewServer` logs a warning when it is set.

## To a public URL from Vercel

This came in [#60](https://github.com/coder/superblink-events/pull/60). On Vercel production with `FAUCET_PUBLIC_URL` unset, Superblink Events now takes `https://` and `VERCEL_PROJECT_PRODUCTION_URL` as its public URL, so the routes of its login server exist there from this deploy on: the metadata documents, `/oauth/token`, `/oauth/authorize` and `/oauth/revoke`, and a 401 from `/github/mcp` names the metadata. A preview or development deployment, and every host outside Vercel, sees no change. Set `FAUCET_PUBLIC_URL` to pin the URL, because a shorter custom domain added later changes it (see [deploy.md](deploy.md#the-public-url)).

## To org grants bound to their account (migration `000016_org_grant_accounts`)

This came in [#60](https://github.com/coder/superblink-events/pull/60). An `org:` grant now names the account that held its login when `faucet clients create` made it, so it follows the account through a rename, and neither a later holder of the login nor a delivery that a hook admin sends again by hand points it at another account (see [service-accounts.md](service-accounts.md#grants)).

- **The migration binds the `org:` grants of existing clients** to the account that holds each login at the migration, which is the account that each grant reads at that moment, so it gives no client more than it had. After the migration, check the account ID after each `#` in `faucet clients list`. A grant whose login no account holds then keeps its form, reads nothing from then on, and shows in `faucet clients list` without `#<account ID>`. Make a new client for it once a delivery has named the account. The down file turns each bound grant back into the login that its account holds then, so the build before reads the same account. A grant whose account holds no login then keeps its bound form, which the build before reads as no grant.
- **`faucet clients create` refuses an `org:` grant of a login that no delivery has named.** Make the client after GitHub has sent a delivery from the account or one of its repositories.
- **A rolling deploy:** until every instance runs this build, an instance of the build before reads a bound grant as no grant and refuses what only that grant allows.
- **A host that embeds Superblink Events:** `oauth.NewClient` takes an `org:` grant only as `org:<login>#<account ID>`. `oauth.BindGrants` turns the `org:<login>` that an operator writes into that form.

## To Superblink Events' own document client

This came in [#60](https://github.com/coder/superblink-events/pull/60). It matters to a host that embeds Superblink Events. `oauth.BrowserLogin.Documents` is now a `faucet.HTTPClientOptions`, not an `*http.Client`: Superblink Events builds the client that fetches client ID metadata documents itself, with `faucet.NewHTTPClient`, because the client of the login chooses their URL. Leave it at its zero value in production. Before, a host that passed a client of its own, such as `http.DefaultClient`, let anyone who opened `/oauth/authorize` make Superblink Events fetch from the host's network and follow redirects. `AllowInsecureLoopback` exists for tests only, and `oauth.NewServer` logs a warning when it is set.

## To stored repository checks (migration `000015_access_checks`)

This came in [#56](https://github.com/coder/superblink-events/pull/56). Superblink Events stores the repository checks of browser logins, so a poll or a wait of a browser login asks GitHub only when no check newer than its session's last refresh answers (see [browser-login.md](browser-login.md#how-superblink-events-checks-a-repository)). Each refresh of a browser login asks GitHub again about up to 50 repositories, which can make the refresh take up to 5 seconds longer. The migration adds `faucet_access_checks`, which stays empty until a browser login checks a repository. `/cron/purge` deletes a stored check a day after a session last used it, and a stored denial 15 minutes after its check, and counts both in `unused_access_checks`, which is 0 while the browser login is off.

A host that embeds Superblink Events: an `oauth.Store` of your own must also implement `oauth.AccessCheckStore` and pass the new `storetest.RunOAuth` subtests, and an `oauth.ServerDeps` with a `Login` now needs `Repos`. The down migration drops every stored check, and Superblink Events then asks GitHub at the next use of each repository.

## To owner and all targets

This came in [#55](https://github.com/coder/superblink-events/pull/55). A service can now read every repository of an owner or every repository (see [service-accounts.md](service-accounts.md#grants) and [events.md](events.md#targets)). A caller that names `repo` sees no change, and a subscription made before keeps its key.

- **Grant a service an owner or all repositories** with `faucet clients create -grant org:<login>` or `-grant all`. A client made before keeps its `repo:` grants.
- **Grant again a repository whose owner was renamed before the upgrade.** Superblink Events now finds a repository by the login that its owner's latest delivery carried. A `repo:<old login>/<name>` grant of an owner renamed before the upgrade works until that owner's next delivery and then finds nothing. Make a client with `repo:<current login>/<name>` instead.
- **Migration `000014_owner_targets`** adds the owner and the name of the repository to each event, the kind of target to subscriptions and raw leases, the table `faucet_owners` of each account's latest login (filled from `faucet_repos`), and indexes for each kind of target. It rewrites no row, but it builds `faucet_events_owner` over the events table, which blocks event writes while it runs. An event stored before it records no owner, so an `owner` target never reads it, while an `all` target does. Its down file deletes every owner and all subscription and lease, and the raw events of deliveries that named no repository.
- **Issue no `org:` or `all` grant until every instance runs this build.** Only a service with one of them can make an owner or all subscription or lease, and an instance of the build before cannot serve one:
  - Its delivery run fails at such a subscription when it sits below the purge mark, and queues no event for the subscriptions after it.
  - Its purge moves such a subscription past the events it lost, so the subscriber gets no gap.
  - It gives up a queued event of such a subscription, typed or raw, as `repo_mismatch`.
  - It stores no raw event that only an owner or all interest wants.
  - It refuses the renewal, poll or wait of an owner or all target as invalid arguments, so a subscription whose renewals reach only such instances expires.
- **Redelivery asks again for more.** An owner or all interest wants every failed delivery of its raw event, whatever the repository, because GitHub's list of deliveries names no owner.
- **A host that embeds Superblink Events** turns owner and all targets on for services with `Deps.ServiceGrants`, which `oauth.ServiceAccess` implements. Without it Superblink Events refuses them. `Subscription`, `PollQuery`, `ScanTarget`, `DeliveryClaim` and the raw lease, read, claim and want types hold a `Target` in place of `RepoID`.
- **A host that embeds Superblink Events and sets `Deps.RecordRepositories`** must now also set `Deps.Redelivered`, or `New` refuses: pass `pgstore.Store.Redelivered`, or a func that answers false when the host runs no redelivery. A delivery that it reports moves no login. There is no default, because a func that always answered false would let the host's own redeliveries give renamed accounts their old logins back, and one that always answered true would keep every login as first seen.
- **A `Store` or `RawStore` of your own** must pass the new `storetest` subtests. `Store` gains `RecordOwner`, `AddOwner`, `OwnerByID` and `OwnerByLogin`; `RecordRepository` and `RenameRepository` no longer record the owner's login, which the webhook records first; and `RenameRepository` also matches `from` under the login that the row's owner holds now.

## To the browser login (migration `000013_browser_login`)

This came in [#54](https://github.com/coder/superblink-events/pull/54). Nothing that a client sees changes until you set `FAUCET_GITHUB_APP_CLIENT_ID`, `FAUCET_GITHUB_APP_CLIENT_SECRET` and `FAUCET_TOKEN_KEY` next to `FAUCET_PUBLIC_URL` (see [browser-login.md](browser-login.md#how-a-session-ends)). With only some of them set, the server refuses to start and names the missing ones. Then:

- `/oauth/authorize` shows the consent page and takes its form, the new route `/oauth/github/callback` takes GitHub's answer, `/oauth/token` also takes the `authorization_code` and `refresh_token` grants, and the new route `/oauth/revoke` revokes a client's own tokens (RFC 7009), service clients' included. The authorization server metadata lists the new grants and the revocation endpoint, and says that Superblink Events takes client ID metadata documents.
- Superblink Events keeps the GitHub App tokens of the users who log in, sealed under `FAUCET_TOKEN_KEY` (see [security.md](security.md#three-kinds-of-caller)).

Whether or not you set them:

- The migration adds the tables of the browser login, which stay empty until you do.
- `/cron/purge` also deletes login requests once they expired, or a day after for those with a code, sessions that ended or went unused for 180 days, and a user's sealed GitHub tokens a day after no session and no login request names them. It counts them in `expired_auth_requests`, `ended_sessions` and `unused_connections`, which are 0 while the browser login is off.

A host that embeds Superblink Events: an `oauth.Store` of your own must also implement `oauth.LoginStore` and pass the new `storetest.RunOAuth` subtests. An Instant Rollback past this migration cannot start (see [deploy.md](deploy.md#rolling-back)), and its down migration drops every session and every GitHub token that Superblink Events keeps, so every user must log in again.

## To raw events

This came in [#51](https://github.com/coder/superblink-events/pull/51). The server offers no [raw event](events.md#raw-events) until you list it in `FAUCET_RAW_EVENTS`, and stores none until someone polls or subscribes to one.

- **List the events you want raw in `FAUCET_RAW_EVENTS`, and tick them on the GitHub hook.** Superblink Events can only offer what the hook sends. The server refuses to start on an event whose payload GitHub shows only to people with more than read access.
- **A host that embeds Superblink Events** turns raw events on with `Deps.RawStore`, which must be the same database as `Deps.Store`, and `Deps.RawEvents`, which lists the events. `pgstore.Store` is both stores. Without them nothing changes. To have failed raw deliveries asked for again, give `Service.RawWants` to `redelivery.Deps.Wants`.
- **A `Store` of your own** needs no change. A `RawStore` of your own must pass `storetest.RunRaw`.
- **Migration `000012_raw_events`** adds five tables and one index on `faucet_subscriptions`. An instance of the build before it never reads them, and an Instant Rollback past it cannot start (see [deploy.md](deploy.md#rolling-back)).
- **A rolling deploy drops some raw events.** Until every instance runs the new build, an old instance answers 202 to a delivery that a new instance would have stored, and `NotFound` to a raw name.
- **`/cron/purge`** answers four more members, and `/cron/deliver` one more (see [deploy.md](deploy.md#scheduled-routes)).

## To service accounts (migration `000011_service_clients_and_repos`)

This came in [#50](https://github.com/coder/superblink-events/pull/50). Nothing changes until you set `FAUCET_PUBLIC_URL` (see [service-accounts.md](service-accounts.md)). Then:

- Every signed delivery that names a repository writes a row first, ping and ignored events too. A failed write is logged, and the delivery goes on. Tick Repositories on the GitHub hook so that renames reach Superblink Events.
- A 401 from `/github/mcp` or `/mcp` names the path's metadata document and both scopes in `WWW-Authenticate`, for a GitHub token too. A client that reads only the status sees no change.
- `/cron/purge` also deletes expired access tokens and counts them in `expired_access_tokens`, which the reply leaves out without `FAUCET_PUBLIC_URL`.

A host that embeds Superblink Events: a `Store` of your own must pass the new `storetest` subtests, and an `Authorizer` may now return an error that wraps `ErrNoAccess` and says why, because the caller reads its text. An Instant Rollback past this migration cannot start (see [deploy.md](deploy.md#rolling-back)).

## To principal kinds and scopes

This came in [#49](https://github.com/coder/superblink-events/pull/49). It matters to a host that embeds Superblink Events (see [security.md](security.md#principals-and-scopes)).

- **An `Authorizer` of your own** needs a second method, `RepoIDFresh`, which `events/subscribe` calls for every renewal. `AccessCache.RepoIDUncached` is now `AccessCache.RepoIDFresh`, and `TokenAuthorizer.RepoIDFresh` is its `RepoID`.
- **A `Principal` from `NewPrincipal`** holds both scopes, as before, and `NewPrincipal` refuses a login with a colon, which GitHub never gives. One built by hand, as `faucet.Principal{Login: ...}`, or one whose `Login` changed after a constructor built it, is no kind of caller (`Principal.Authenticated` says so): every method but `events/list` answers it `authentication required`.
- **`TokenAuthorizer`** answers a caller without a GitHub token with `ErrNoAccess` and asks GitHub nothing. Before, the caller saw `could not verify repository access, try again`.
- **Migration `000010_access_tokens`** adds the table `faucet_access_tokens`, which nothing writes yet.

## To `/github/mcp`

This came in [#48](https://github.com/coder/superblink-events/pull/48). The MCP endpoint is now `/github/mcp`, because Superblink Events will serve one MCP endpoint per service and this one serves GitHub events. Point MCP clients at `https://<your host>/github/mcp`. `/mcp` still serves the same endpoint with the same token check, and a later release removes it. An Instant Rollback to a build before this one answers 404 to clients that already call `/github/mcp`.

## To event families, every PR and CI action, and field filters

These came in [#44](https://github.com/coder/superblink-events/pull/44), [#45](https://github.com/coder/superblink-events/pull/45), [#46](https://github.com/coder/superblink-events/pull/46) and [#47](https://github.com/coder/superblink-events/pull/47).

- **Tick the new events on the GitHub hook.** A hook made before them may lack Pull request review comments, Pull request review threads, Workflow jobs, Check suites and Statuses. Tick them, or their families get no events, and nothing tells you so (see [events.md](events.md#the-github-webhook)).
- **New actions widen old subscriptions.** A family subscription without `actions` picks up every new action at its next renewal, and a `ci.runs` or `ci.checks` one without `actions` now matches runs and checks that have not finished. Pass `actions: ["completed"]` to keep to finished ones. The five exact types match what they did.
- **A rolling deploy drops some events.** Until every instance runs the new build, an old instance answers 202 to a delivery of an action that it does not store. GitHub counts that as delivered, so [redelivery](redelivery.md) never asks for it again, and the event is never stored. An old instance also answers `InvalidParams` to a field filter, and its `/cron/deliver` can send a filtered subscription events that its filters drop.
- **Migration `000009_subscription_event_types`.** A subscription now stores the exact types that its name matched. The migration fills each row with the row's event name, the one type that a name of an earlier build matches, so a subscription keeps its events and its key, and a trigger does the same for rows that an old instance inserts. The old build does not know families. Until a deploy has replaced every old instance, and again after a rollback to that build:
  - it answers `NotFound` to a family name;
  - its `/cron/deliver` and `/cron/purge` read a family subscription as one that matches no event, so its delivery run leaves the subscription's events to the runs of the new build;
  - when a purge has overtaken a family subscription, its delivery run moves the subscription to the head, past events it never sent, and records the gap, so the subscriber gets a gap envelope;
  - its purge can move a family subscription past events that the same purge deletes unread, and then no gap envelope goes out;
  - it sends a family subscription's event under its exact type, with no `event` and no `action` in `data`.

  Subscriptions to the five exact types are not affected.

## To the redelivery position (migration `000008_redelivery_clear`)

- **Old instances fail their runs.** Until a deploy has replaced every instance of the build before the migration, their `/cron/redeliver` runs fail with `column "top_at" does not exist` and write no position, and so does a run that was in flight during the migration. Their other routes keep working, and the runs of the new build read the list in their place.
- **The first run after the migration is a first run.** It reads its lookback of the list again and logs one more `before tracking began` gap. On a hook near the [capacity](redelivery.md#capacity), the sweep cannot read that stretch again before GitHub deletes it, and the unread part ends as `expired unread` gaps. A delivery that a run tracked before keeps its row and its ask count. A position that an old build took from a `Date` far ahead of GitHub's list carries the first risk in [known limits](redelivery.md#known-limits).
- **A `redelivery.Store` of your own** must move the position it holds into `Clear` once, as the migration does. Until then every run fails with `the store returned a top without a clear` and asks for nothing. `storetest.RunRedelivery` checks it.

## To a stricter `CRON_SECRET`

The server now stops at start, and names the variable, when `CRON_SECRET` holds a space, a control character such as a newline, a byte outside printable ASCII, or more bytes than the bearer limit in the [settings table](../README.md#configuration). Before, it started and answered 401 to every cron call. A value from `openssl rand -hex 32` passes. A secret that you read from a file can end in a newline that you must remove.
