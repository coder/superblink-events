-- The public halves of the key pairs that servers derived from their
-- FAUCET_WEBHOOK_KEY. The operator's commands seal the secrets of sources to
-- the one with the highest ID, so they need no key that opens one. The keys
-- before it stay, so that an old deployment that starts again cannot bring
-- its key back, and an operator can, by giving it a new ID.
CREATE TABLE faucet_source_keys (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  public_key   bytea NOT NULL UNIQUE CHECK (octet_length(public_key) > 0),
  published_at timestamptz NOT NULL
);

-- The secrets that a source signs with: the current one, which has no end,
-- and those that a rotation replaced, which count until expires_at.
-- public_key is the key that sealed is sealed to, which tells a secret that
-- the server cannot open any more.
CREATE TABLE faucet_source_secrets (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  source_id  bigint NOT NULL REFERENCES faucet_sources (id) ON DELETE CASCADE,
  public_key bytea NOT NULL CHECK (octet_length(public_key) > 0),
  sealed     bytea NOT NULL CHECK (octet_length(sealed) > 0),
  added_at   timestamptz NOT NULL,
  expires_at timestamptz
);
CREATE INDEX faucet_source_secrets_source ON faucet_source_secrets (source_id);
CREATE UNIQUE INDEX faucet_source_secrets_current ON faucet_source_secrets (source_id) WHERE expires_at IS NULL;
