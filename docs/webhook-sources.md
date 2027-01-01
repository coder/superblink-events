# Webhook sources

A webhook source is a sender other than GitHub that signs its webhooks as [Standard Webhooks](https://www.standardwebhooks.com) says. An operator adds each one by name with `faucet sources`, with no redeploy and no code for the sender. `faucet sources` with no command prints the usage.

Each source has two URLs, where `{source}` is its name: the sender posts to `https://<your host>/webhook/{source}`, and agents read at the MCP endpoint `https://<your host>/{source}/mcp`. A source has an endpoint of its own so that you can allow it to some agents and not to others. An agent that reads several sources can use `https://<your host>/webhooks/mcp` instead, which serves [all that its user may read](#read-several-sources).

## Before the first source

Set `FAUCET_WEBHOOK_KEY` on the server (see [webhooks.md](webhooks.md)) and start it once. The server then publishes the public half of a key pair that it derives from that key, and the command encrypts each signing secret to it. So the command needs `DATABASE_URL`, and never the key.

## Add a source

1. Run `faucet sources add <name>`. It prints both URLs and waits for the secret.
2. Register `url` at the sender, and paste the signing secret that the sender shows. If you need more time, press Enter and run `faucet sources rotate <name>` later.
3. Let someone read it. Nobody can read a new source, whatever GitHub access they have.
   - **A person:** `faucet sources allow <name> -user <GitHub login>`. The command keeps the user's numeric GitHub ID, so a renamed user keeps the access and a later holder of the login doesn't get it.
   - **A service:** `faucet clients create -grant source:<name> <client-id>` makes a client for this source's endpoint, and with a `-grant` for each of several sources one for `/webhooks/mcp` (see [Grants](service-accounts.md#grants)). No other grant covers a source, not even `all`.

## Read a source

Point an MCP client at `https://<your host>/{source}/mcp`. It logs in as it does at `/github/mcp`: a coding agent through the [browser login](browser-login.md), and a service as [its client](service-accounts.md). A token works at the one endpoint that it was issued for, so an agent that reads two sources at their own endpoints has two MCP servers and logs in to each.

- **Wait:** the `wait_for_events` tool returns as soon as there is an event, or after `timeout_s` with none. Pass the `cursor` of each answer to the next call.
- **Poll and subscribe:** `events/poll`, `events/subscribe` and `events/unsubscribe` work as they do for GitHub's events. The source has one event name, which is its own name, and it takes no arguments, so there is no filter.

`data` is the payload as the server stored it, with nothing added. What kind of event it is, if the sender says so, is in there. A page holds at most 25 events and ends early after the one that takes its payloads to 1 MiB, and the cursor goes on from there. A subscriber gets no event whose [delivery](webhooks.md) would be over 256 KiB with the payload in it, so a payload just under the limit reaches only a wait or a poll.

Before you let someone read a source, a login for it works and every call answers that the source is not accessible. The answer is the same for a name that no source has. Once you allow the user, their next call works, with no new login.

### Read several sources

`https://<your host>/webhooks/mcp` serves every source that the caller may read, with one login. The `list_sources` tool and `events/list` name them, and each call names one:

- `wait_for_events` takes the name as `source`. To wait for several sources, an agent makes one call for each at the same time. One login can hold 10 waits open at once [per process](security.md), over all its agents, and the next one fails at once. Use `events/subscribe` for more sources than that.
- `events/poll`, `events/subscribe` and `events/unsubscribe` take it as the event name.

The event names, the cursors and the subscriptions are the same as at the endpoint of the source, so an agent can move from one to the other and go on where it was. A person who logs in there reads each source that you allow them later, too. If an agent should read one source and no other, whatever its user may read, point it at the endpoint of that source: its token works only there.

## What the server takes

A sender posts to `POST /webhook/{source}`, where `{source}` is the name. Any sender works that signs with a `whsec_` secret as Standard Webhooks says and posts a JSON object. Asymmetric signatures (`v1a`) are not supported.

| Answer | When | What the sender should do |
| --- | --- | --- |
| 200 `stored` or `duplicate` | The event is kept. A `webhook-id` counts once per source, for as long as its event is kept. | Nothing |
| 400 | A `webhook-*` header is missing or malformed, `webhook-timestamp` is more than 5 minutes from the server's clock, or the payload is not a JSON object or holds a number that takes more than 1,000 digits to write out | Fix the request |
| 401 `invalid signature` | No secret of the source made the signature, the source has no secret, or there is no such source. The answer doesn't say which, so that nobody can find out which sources exist. The server's log does. | Check the name and the secret |
| 413 | The payload is over 256 KiB | Send less |
| 500 | The store failed | Send it again, with the same `webhook-id` |
| 503 | The server has no `FAUCET_WEBHOOK_KEY`, so it can't check any source | Send it again later |

An answer can take a while: before it answers a new event, the server sends webhooks that are due to subscribers, for up to 8 seconds after the request arrived. The event is stored before that, so a sender that gives up earlier and tries again gets `duplicate`, and nothing is lost. `FAUCET_WEBHOOK_SEND_ON_INGEST=false` turns this off, for GitHub's webhooks too.

The server keeps every value of the payload and reads nothing from it, not even an event type, because senders disagree on where that is. It changes only what Postgres can't store: NUL characters and broken Unicode become U+FFFD. It doesn't keep the exact text: whitespace, the order of keys and all but the last of a repeated key are lost, so nobody can check the sender's signature again on a stored payload.

**A payload is untrusted text.** The signature proves which product sent it, and not who wrote the words in it: a meeting note or a ticket can hold instructions that someone planted for an agent.

If webhooks of a source get 401 and the log says that a secret does not open, `FAUCET_WEBHOOK_KEY` changed: see [deploy.md](deploy.md#rotating-faucet_webhook_key).

## Change a secret

`faucet sources rotate <name>` sets a new secret, and the one before it works for another 24 hours, so you can change the sender after the source. If a secret leaked, use `-now`, which ends every older secret at once.

## Remove a source

`faucet sources remove <name>` deletes the source with its events, secrets and subscriptions, and can't be undone. If the delete of the events fails, the source is gone already and its name finds nothing: run the command again with the `-id` that the error names. A new source of the same name starts with no reader, secret or event of the old one.

`faucet sources deny <name> -user <GitHub login>` takes one reader off and ends that user's subscriptions of the source at once. Their next request is refused. If the user was renamed, name them as `faucet sources list` shows them.

To end a service's access to every source, use `faucet clients disable <client-id>`, which is for good. To take away one source of several, run `faucet clients update <client-id>` with a `-grant` for each source that stays. The service's next request for the other source is refused, and a subscription to it can still deliver until it expires, 10 minutes at most.
