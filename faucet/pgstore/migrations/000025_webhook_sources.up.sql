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

-- An event of a source has its source_id, names no repository and no owner,
-- and lies on the line of its source, which source_seq numbers. Its
-- delivery_id is source:<source_id>:<webhook-id>, so that no sender can take
-- the ID of another's event or of a GitHub delivery.
--
-- The line of the all target counts the GitHub events only. all_offset is
-- how many event IDs went to sources before a GitHub event, and the event's
-- position on that line is id - all_offset. It is 0 for every event stored
-- before the first source event, so their positions, and the cursors that
-- callers hold, stay the event IDs that they were. Each new column has a
-- constant default and the check is NOT VALID, so adding them reads and
-- rewrites no row.
ALTER TABLE faucet_events
  ADD COLUMN source_id bigint NOT NULL DEFAULT 0,
  ADD COLUMN source_seq bigint,
  ADD COLUMN all_offset bigint NOT NULL DEFAULT 0,
  ALTER COLUMN repo_seq DROP NOT NULL,
  ADD CONSTRAINT faucet_events_source_check CHECK (
    (source_id = 0 AND repo_seq IS NOT NULL AND source_seq IS NULL)
    OR (source_id > 0 AND repo_id = 0 AND owner_id = 0 AND repo_seq IS NULL AND source_seq IS NOT NULL)
  ) NOT VALID;
CREATE INDEX faucet_events_source ON faucet_events (source_id, id) WHERE source_id > 0;
CREATE UNIQUE INDEX faucet_events_source_line ON faucet_events (source_id, source_seq) WHERE source_id > 0;
CREATE UNIQUE INDEX faucet_events_all_line ON faucet_events ((id - all_offset)) WHERE source_id = 0;

-- hidden is how many event IDs went to sources so far.
CREATE TABLE faucet_all_line (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  hidden    bigint NOT NULL DEFAULT 0 CHECK (hidden >= 0)
);
INSERT INTO faucet_all_line DEFAULT VALUES;

-- The all target gets a purge mark of its own, with target_id 0. The one of
-- faucet_purge_mark is an event ID, which a purge of a source's events
-- raises too.
ALTER TABLE faucet_event_lines
  DROP CONSTRAINT faucet_event_lines_kind_check,
  DROP CONSTRAINT faucet_event_lines_target_id_check,
  ADD CONSTRAINT faucet_event_lines_kind_check CHECK (kind IN ('repo', 'owner', 'source', 'all')),
  ADD CONSTRAINT faucet_event_lines_target_id_check CHECK (CASE kind WHEN 'all' THEN target_id = 0 ELSE target_id > 0 END);
INSERT INTO faucet_event_lines (kind, target_id, purged_through)
SELECT 'all', 0, purged_through FROM faucet_purge_mark WHERE purged_through > 0;

-- The functions of the lines take a source too. An instance of the build
-- before this migration calls the ones without it during a rolling deploy.
CREATE FUNCTION faucet_line_purged_through(kind text, repo_id bigint, owner_id bigint, source_id bigint) RETURNS bigint
LANGUAGE sql STABLE AS $$
  SELECT COALESCE((
    SELECT l.purged_through FROM faucet_event_lines l
    WHERE l.kind = $1 AND l.target_id = CASE $1 WHEN 'repo' THEN $2 WHEN 'owner' THEN $3 WHEN 'source' THEN $4 ELSE 0 END
  ), 0)
$$;
CREATE OR REPLACE FUNCTION faucet_line_purged_through(kind text, repo_id bigint, owner_id bigint) RETURNS bigint
LANGUAGE sql STABLE AS $$
  SELECT faucet_line_purged_through($1, $2, $3, 0::bigint)
$$;

CREATE FUNCTION faucet_line_position(kind text, repo_id bigint, owner_id bigint, source_id bigint, through bigint) RETURNS bigint
LANGUAGE sql STABLE AS $$
  SELECT GREATEST(
    CASE $1
      WHEN 'repo' THEN (SELECT max(e.repo_seq) FROM faucet_events e WHERE e.repo_id = $2 AND e.id <= $5)
      WHEN 'owner' THEN (SELECT max(e.owner_seq) FROM faucet_events e WHERE e.owner_id = $3 AND e.owner_id > 0 AND e.id <= $5)
      WHEN 'source' THEN (SELECT max(e.source_seq) FROM faucet_events e WHERE e.source_id = $4 AND e.source_id > 0 AND e.id <= $5)
      ELSE (SELECT e.id - e.all_offset FROM faucet_events e WHERE e.source_id = 0 AND e.id <= $5 ORDER BY e.id DESC LIMIT 1)
    END,
    CASE WHEN $5 >= (SELECT m.purged_through FROM faucet_purge_mark m) THEN faucet_line_purged_through($1, $2, $3, $4) END,
    0
  )
$$;
CREATE OR REPLACE FUNCTION faucet_line_position(kind text, repo_id bigint, owner_id bigint, through bigint) RETURNS bigint
LANGUAGE sql STABLE AS $$
  SELECT faucet_line_position($1, $2, $3, 0::bigint, $4)
$$;

-- A source event counts itself in hidden here, before the insert finds
-- whether its delivery is a duplicate: a duplicate takes an event ID as well,
-- so the count and the IDs never part. Every insert holds the lock of
-- pgstore's eventsLockKey, so a GitHub event reads the count of exactly the
-- source events with lower IDs.
CREATE OR REPLACE FUNCTION faucet_events_number() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  newest bigint;
BEGIN
  IF NEW.source_id > 0 THEN
    UPDATE faucet_all_line SET hidden = hidden + 1;
    EXECUTE 'SELECT max(source_seq) FROM faucet_events WHERE source_id = $1 AND source_id > 0' INTO newest USING NEW.source_id;
    NEW.source_seq := GREATEST(newest, faucet_line_purged_through('source', 0, 0, NEW.source_id), 0) + 1;
    NEW.repo_seq := NULL;
    NEW.owner_seq := NULL;
    NEW.all_offset := 0;
    RETURN NEW;
  END IF;
  NEW.source_seq := NULL;
  NEW.all_offset := (SELECT hidden FROM faucet_all_line);
  EXECUTE 'SELECT max(repo_seq) FROM faucet_events WHERE repo_id = $1' INTO newest USING NEW.repo_id;
  NEW.repo_seq := GREATEST(newest, faucet_line_purged_through('repo', NEW.repo_id, 0, 0), 0) + 1;
  NEW.owner_seq := NULL;
  IF NEW.owner_id > 0 THEN
    EXECUTE 'SELECT max(owner_seq) FROM faucet_events WHERE owner_id = $1 AND owner_id > 0' INTO newest USING NEW.owner_id;
    NEW.owner_seq := GREATEST(newest, faucet_line_purged_through('owner', 0, NEW.owner_id, 0), 0) + 1;
  END IF;
  RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION faucet_events_mark_purged() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO faucet_event_lines (kind, target_id, purged_through)
  SELECT 'repo', p.repo_id, max(p.repo_seq) FROM purged p WHERE p.repo_id > 0 GROUP BY p.repo_id
  UNION ALL
  SELECT 'owner', p.owner_id, max(p.owner_seq) FROM purged p WHERE p.owner_id > 0 GROUP BY p.owner_id
  UNION ALL
  SELECT 'source', p.source_id, max(p.source_seq) FROM purged p WHERE p.source_id > 0 GROUP BY p.source_id
  UNION ALL
  SELECT 'all', 0, max(p.id - p.all_offset) FROM purged p WHERE p.source_id = 0 HAVING count(*) > 0
  ON CONFLICT (kind, target_id) DO UPDATE
    SET purged_through = GREATEST(faucet_event_lines.purged_through, EXCLUDED.purged_through);
  RETURN NULL;
END
$$;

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
