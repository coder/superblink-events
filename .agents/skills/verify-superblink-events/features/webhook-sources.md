# Webhook sources

An operator adds a sender other than GitHub by name. Superblink Events stores what it signs as Standard Webhooks says, and agents read it at the MCP endpoint of the source, `/<name>/mcp`, or at the one of all their sources, `/webhooks/mcp`.

## Sub-features

- `faucet sources add <name>` prints the URL and takes the secret on standard input. Neither its output nor the database shows the secret.
- A webhook that the official `standardwebhooks` package signed is stored once, with its payload as it was sent. The same `webhook-id` again is `duplicate`.
- After `rotate`, both secrets work. After `rotate -now`, only the new one does.
- An unknown name, a source without a secret and a wrong signature all get 401 `invalid signature`.
- `remove` deletes the events, and the URL answers 401.
- Without `FAUCET_WEBHOOK_KEY`, every name answers 503.
- `faucet clients create -grant source:<name>` makes a client for `/<name>/mcp`. Its service gets the payloads from `wait_for_events`, and no token for another source.
- A person logs in for `/<name>/mcp` through the browser. Every call is refused until `faucet sources allow`, works on the next call after it, and is refused again after `faucet sources deny`, which also ends the person's subscriptions. The token stays the same.
- `events/list` names one event, the source's name. `events/poll` and `events/subscribe` take it with no arguments, and a subscriber gets the payload as `data`.
- A client with several `source:` grants, and a person, read each of their sources at `/webhooks/mcp` with one login. `list_sources` and `events/list` name those sources and no others.
- Without a token, `/<name>/mcp` and its metadata answer the same for a source and for a name that no source has.

## How to get to it (user POV)

The operator runs the command against the production database and pastes the printed `url` into the sender's settings. An agent's MCP client points at the printed `mcp_url`.

## Driving it with e2e

`tests/webhook-sources.e2e.ts` runs on the main Superblink Events server, which has webhook mode on. Each test adds a source of its own with a random name. The test of a person starts a server with the browser login, and the GitHub stub knows the login `verify-person`.

## Proof

The row in `faucet_events` has the source's `source_id`, the key `source:<source ID>:<webhook-id>` as `delivery_id`, and no repository.

## Gotchas

- A login for a source that the person may not read succeeds. The refusal comes with each call, so check a call and not the login.
- `data` is a `jsonb`: compare values, not text.
