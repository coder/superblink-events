# Webhook sources

An operator adds a sender other than GitHub by name, and Superblink Events stores what it signs as Standard Webhooks says.

## Sub-features

- `faucet sources add <name>` prints the URL and takes the secret on standard input. Neither its output nor the database shows the secret.
- A webhook that the official `standardwebhooks` package signed is stored once, with its payload as it was sent. The same `webhook-id` again is `duplicate`.
- After `rotate`, both secrets work. After `rotate -now`, only the new one does.
- An unknown name, a source without a secret and a wrong signature all get 401 `invalid signature`.
- `remove` deletes the events, and the URL answers 401.
- Without `FAUCET_WEBHOOK_KEY`, every name answers 503.

## How to get to it (user POV)

The operator runs the command against the production database and pastes the printed URL into the sender's settings.

## Driving it with e2e

`tests/webhook-sources.e2e.ts` runs on the main Superblink Events server, which has webhook mode on. Each test adds a source of its own with a random name.

## Proof

The row in `faucet_events` has the source's `source_id`, the key `source:<source ID>:<webhook-id>` as `delivery_id`, and no repository.

## Gotchas

- No MCP endpoint serves these events yet, so the tests read Postgres.
- `data` is a `jsonb`: compare values, not text.
