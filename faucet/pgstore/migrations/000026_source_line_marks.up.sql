-- A source's line has a purge mark as the lines of a repository and an owner
-- do, and the line of the all target gets one of its own, with target_id 0.
--
-- This is a migration of its own because a running server locks this table,
-- faucet_events and faucet_subscriptions in more than one order. One that
-- locked two of them could deadlock with it and leave the schema dirty.
ALTER TABLE faucet_event_lines
  DROP CONSTRAINT faucet_event_lines_kind_check,
  DROP CONSTRAINT faucet_event_lines_target_id_check,
  ADD CONSTRAINT faucet_event_lines_kind_check CHECK (kind IN ('repo', 'owner', 'source', 'all')),
  ADD CONSTRAINT faucet_event_lines_target_id_check CHECK (CASE kind WHEN 'all' THEN target_id = 0 ELSE target_id > 0 END);
