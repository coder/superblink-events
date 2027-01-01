# Webhook sources

A webhook source is a sender other than GitHub that signs its webhooks as [Standard Webhooks](https://www.standardwebhooks.com) says. An operator adds each one by name with `faucet sources`, with no redeploy and no code for the sender. `faucet sources` with no command prints the usage.

**This release only manages sources.** The server doesn't receive their webhooks or serve their events yet, so don't register a URL at a sender before the release that does.

## Before the first source

Set `FAUCET_WEBHOOK_KEY` on the server (see [webhooks.md](webhooks.md)) and start it once. The server then publishes the public half of a key pair that it derives from that key, and the command encrypts each signing secret to it. So the command needs `DATABASE_URL`, and never the key.

## Add a source

1. Run `faucet sources add <name>`. It prints the URL of the source and waits for the secret.
2. Register the URL at the sender, and paste the signing secret that the sender shows. If you need more time, press Enter and run `faucet sources rotate <name>` later.
3. Let people read it: `faucet sources allow <name> -user <GitHub login>`. Nobody can read a new source, whatever GitHub access they have. The command keeps the user's numeric GitHub ID, so a renamed user keeps the access and a later holder of the login doesn't get it.

## Change a secret

`faucet sources rotate <name>` sets a new secret, and the one before it works for another 24 hours, so you can change the sender after the source. If a secret leaked, use `-now`, which ends every older secret at once.

## Remove a source

`faucet sources remove <name>` deletes the source with its events, secrets and subscriptions, and can't be undone. If the delete of the events fails, the source is gone already and its name finds nothing: run the command again with the `-id` that the error names. A new source of the same name starts with no reader, secret or event of the old one.

`faucet sources deny <name> -user <GitHub login>` takes one reader off and ends that user's subscriptions of the source. If the user was renamed, name them as `faucet sources list` shows them.
