DROP INDEX faucet_subscriptions_lost_gap;

ALTER TABLE faucet_subscriptions
  DROP COLUMN lost_after,
  DROP COLUMN lost_through;
