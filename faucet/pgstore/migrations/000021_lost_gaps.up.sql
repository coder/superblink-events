-- lost_through is the highest event ID of a delivery that ended without its
-- subscriber getting the event, whose gap envelope the subscription is owed and
-- has not been sent, or 0. lost_after is one below the lowest event ID that the
-- subscription still had to send when such a delivery ended, the lost one
-- included, and the lowest of those while the gap is owed: the envelope's
-- cursor is the position of the target's line there. gap_lease_until holds a
-- lost gap too, because one envelope carries both kinds.
ALTER TABLE faucet_subscriptions
  ADD COLUMN lost_through bigint NOT NULL DEFAULT 0 CHECK (lost_through >= 0),
  ADD COLUMN lost_after   bigint NOT NULL DEFAULT 0 CHECK (lost_after >= 0);

CREATE INDEX faucet_subscriptions_lost_gap ON faucet_subscriptions (lost_through, key_hash) WHERE lost_through > 0;
