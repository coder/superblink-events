# Webhook sources

A webhook source is a sender other than GitHub that signs its webhooks as [Standard Webhooks](https://www.standardwebhooks.com) says. An operator adds each one by name with `faucet sources`, with no redeploy and no code for the sender. `faucet sources` with no command prints the usage.

**This release receives and stores the webhooks of sources.** No agent can read them yet. What a sender posts from now on is kept for the normal retention, so you can register a sender already.

## Before the first source

Set `FAUCET_WEBHOOK_KEY` on the server (see [webhooks.md](webhooks.md)) and start it once. The server then publishes the public half of a key pair that it derives from that key, and the command encrypts each signing secret to it. So the command needs `DATABASE_URL`, and never the key.

## Add a source

1. Run `faucet sources add <name>`. It prints the URL of the source and waits for the secret.
2. Register the URL at the sender, and paste the signing secret that the sender shows. If you need more time, press Enter and run `faucet sources rotate <name>` later.
3. Let people read it: `faucet sources allow <name> -user <GitHub login>`. Nobody can read a new source, whatever GitHub access they have. The command keeps the user's numeric GitHub ID, so a renamed user keeps the access and a later holder of the login doesn't get it.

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

`faucet sources deny <name> -user <GitHub login>` takes one reader off and ends that user's subscriptions of the source. If the user was renamed, name them as `faucet sources list` shows them.
