-- A webhook source is a sender of Standard Webhooks that an operator added
-- by name. No ID is ever given to a second source, so a grant or a
-- subscription of a source that was removed never reads one that took its
-- name.
CREATE TABLE faucet_sources (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name       text NOT NULL UNIQUE CHECK (name <> ''),
  created_at timestamptz NOT NULL
);

-- The GitHub users who may read a source through a browser login, by the
-- numeric ID that a rename keeps. login is the one that the operator named,
-- which only says whom they meant.
CREATE TABLE faucet_source_readers (
  source_id bigint NOT NULL REFERENCES faucet_sources (id) ON DELETE CASCADE,
  user_id   bigint NOT NULL CHECK (user_id > 0),
  login     text NOT NULL CHECK (login <> ''),
  added_at  timestamptz NOT NULL,
  PRIMARY KEY (source_id, user_id)
);

-- A subscription can read one source.
ALTER TABLE faucet_subscriptions
  ADD COLUMN source_id bigint NOT NULL DEFAULT 0,
  DROP CONSTRAINT faucet_subscriptions_target_check,
  ADD CONSTRAINT faucet_subscriptions_target_check CHECK (
    (target_kind = 'repo' AND repo_id > 0 AND owner_id = 0 AND source_id = 0)
    OR (target_kind = 'owner' AND repo_id = 0 AND owner_id > 0 AND source_id = 0)
    OR (target_kind = 'source' AND repo_id = 0 AND owner_id = 0 AND source_id > 0)
    OR (target_kind = 'all' AND repo_id = 0 AND owner_id = 0 AND source_id = 0)
  );
CREATE INDEX faucet_subscriptions_source ON faucet_subscriptions (source_id) WHERE source_id > 0;
