-- The build before reads no source: their events, subscriptions and grants
-- go. A position on the line of the all target is the event ID again.
DELETE FROM faucet_subscriptions WHERE target_kind = 'source';
DROP INDEX faucet_subscriptions_source;
ALTER TABLE faucet_subscriptions
  DROP CONSTRAINT faucet_subscriptions_target_check,
  DROP COLUMN source_id,
  ADD CONSTRAINT faucet_subscriptions_target_check CHECK (
    (target_kind = 'repo' AND repo_id > 0 AND owner_id = 0)
    OR (target_kind = 'owner' AND repo_id = 0 AND owner_id > 0)
    OR (target_kind = 'all' AND repo_id = 0 AND owner_id = 0)
  );
UPDATE faucet_service_clients
SET grants = ARRAY(SELECT g.name FROM unnest(grants) WITH ORDINALITY AS g(name, n) WHERE g.name NOT LIKE 'source:%' ORDER BY g.n)
WHERE EXISTS (SELECT 1 FROM unnest(grants) AS g(name) WHERE g.name LIKE 'source:%');
DELETE FROM faucet_events WHERE source_id > 0;

CREATE OR REPLACE FUNCTION faucet_events_mark_purged() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO faucet_event_lines (kind, target_id, purged_through)
  SELECT 'repo', p.repo_id, max(p.repo_seq) FROM purged p WHERE p.repo_id > 0 GROUP BY p.repo_id
  UNION ALL
  SELECT 'owner', p.owner_id, max(p.owner_seq) FROM purged p WHERE p.owner_id > 0 GROUP BY p.owner_id
  ON CONFLICT (kind, target_id) DO UPDATE
    SET purged_through = GREATEST(faucet_event_lines.purged_through, EXCLUDED.purged_through);
  RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION faucet_events_number() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  newest bigint;
BEGIN
  EXECUTE 'SELECT max(repo_seq) FROM faucet_events WHERE repo_id = $1' INTO newest USING NEW.repo_id;
  NEW.repo_seq := GREATEST(newest, faucet_line_purged_through('repo', NEW.repo_id, 0), 0) + 1;
  NEW.owner_seq := NULL;
  IF NEW.owner_id > 0 THEN
    EXECUTE 'SELECT max(owner_seq) FROM faucet_events WHERE owner_id = $1 AND owner_id > 0' INTO newest USING NEW.owner_id;
    NEW.owner_seq := GREATEST(newest, faucet_line_purged_through('owner', 0, NEW.owner_id), 0) + 1;
  END IF;
  RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION faucet_line_position(kind text, repo_id bigint, owner_id bigint, through bigint) RETURNS bigint
LANGUAGE sql STABLE AS $$
  SELECT GREATEST(
    CASE $1
      WHEN 'repo' THEN (SELECT max(e.repo_seq) FROM faucet_events e WHERE e.repo_id = $2 AND e.id <= $4)
      WHEN 'owner' THEN (SELECT max(e.owner_seq) FROM faucet_events e WHERE e.owner_id = $3 AND e.owner_id > 0 AND e.id <= $4)
      ELSE $4
    END,
    CASE WHEN $4 >= (SELECT m.purged_through FROM faucet_purge_mark m) THEN faucet_line_purged_through($1, $2, $3) END,
    0
  )
$$;
DROP FUNCTION faucet_line_position(text, bigint, bigint, bigint, bigint);

CREATE OR REPLACE FUNCTION faucet_line_purged_through(kind text, repo_id bigint, owner_id bigint) RETURNS bigint
LANGUAGE sql STABLE AS $$
  SELECT CASE $1
    WHEN 'all' THEN (SELECT m.purged_through FROM faucet_purge_mark m)
    ELSE COALESCE((
      SELECT l.purged_through FROM faucet_event_lines l
      WHERE l.kind = $1 AND l.target_id = CASE $1 WHEN 'repo' THEN $2 ELSE $3 END
    ), 0)
  END
$$;
DROP FUNCTION faucet_line_purged_through(text, bigint, bigint, bigint);

DELETE FROM faucet_event_lines WHERE kind IN ('source', 'all');
ALTER TABLE faucet_event_lines
  DROP CONSTRAINT faucet_event_lines_kind_check,
  DROP CONSTRAINT faucet_event_lines_target_id_check,
  ADD CONSTRAINT faucet_event_lines_kind_check CHECK (kind IN ('repo', 'owner')),
  ADD CONSTRAINT faucet_event_lines_target_id_check CHECK (target_id > 0);
DROP TABLE faucet_all_line;

DROP INDEX faucet_events_all_line;
DROP INDEX faucet_events_source_line;
DROP INDEX faucet_events_source;
ALTER TABLE faucet_events
  DROP CONSTRAINT faucet_events_source_check,
  DROP COLUMN all_offset,
  DROP COLUMN source_seq,
  DROP COLUMN source_id,
  ALTER COLUMN repo_seq SET NOT NULL;

DROP TABLE faucet_source_readers;
DROP TABLE faucet_sources;
