-- The build before reads no source, so their subscriptions and grants go. A
-- grant that stayed could name a source of a later up, whose IDs start anew.
-- The locks are in the order in which a subscribe and an update of a client
-- take them.
LOCK TABLE faucet_service_clients, faucet_subscriptions IN ACCESS EXCLUSIVE MODE;
UPDATE faucet_service_clients
SET grants = ARRAY(SELECT g.name FROM unnest(grants) WITH ORDINALITY AS g(name, n) WHERE g.name NOT LIKE 'source:%' ORDER BY g.n)
WHERE EXISTS (SELECT 1 FROM unnest(grants) AS g(name) WHERE g.name LIKE 'source:%');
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
DROP TABLE faucet_source_readers;
DROP TABLE faucet_sources;
