-- gap_attempts and attempts count the sends of the gap that a subscription is
-- owed, as faucet_deliveries.attempts counts the attempts of a delivery: a
-- claim raises it, and the end of the gap, or the start of a new one, sets it
-- back to 0. While the gap is owed after a failed send, gap_lease_until and
-- lease_until hold the time that the next send is due.
ALTER TABLE faucet_subscriptions
  ADD COLUMN gap_attempts integer NOT NULL DEFAULT 0 CHECK (gap_attempts >= 0);

ALTER TABLE faucet_raw_gaps
  ADD COLUMN attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0);
