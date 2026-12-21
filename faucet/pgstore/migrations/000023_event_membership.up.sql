-- A refresh replaces one whole roster. The keys are decimal GitHub IDs.
CREATE TABLE faucet_org_members (
  org_id     bigint PRIMARY KEY CHECK (org_id > 0),
  checked_at timestamptz NOT NULL,
  ids        jsonb NOT NULL CHECK (jsonb_typeof(ids) = 'object')
);

-- Keep the result separate from the public event and independent of later
-- refreshes. NULL means the delivery named no usable account for that role.
CREATE TABLE faucet_event_membership (
  event_id      bigint PRIMARY KEY REFERENCES faucet_events (id) ON DELETE CASCADE,
  org_id        bigint NOT NULL CHECK (org_id > 0),
  checked_at    timestamptz NOT NULL,
  author_member boolean,
  sender_member boolean
);

-- AFTER INSERT runs only for new deliveries. A duplicate must not fill in
-- or change a decision, even after the roster changes.
CREATE FUNCTION faucet_record_event_membership() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  -- Keep the JSON quotes on a string so only numeric IDs pass.
  author_id text := (NEW.data -> 'author_id')::text;
  sender_id text := (NEW.data -> 'sender_id')::text;
BEGIN
  INSERT INTO faucet_event_membership (event_id, org_id, checked_at, author_member, sender_member)
  SELECT NEW.id, org_id, checked_at,
    CASE WHEN author_id ~ '^[1-9][0-9]*$' THEN ids ? author_id END,
    CASE WHEN sender_id ~ '^[1-9][0-9]*$' THEN ids ? sender_id END
  FROM faucet_org_members
  WHERE org_id = NEW.owner_id
    AND checked_at BETWEEN NEW.received_at - interval '15 minutes' AND NEW.received_at;
  RETURN NULL;
END
$$;

CREATE TRIGGER faucet_record_event_membership
  AFTER INSERT ON faucet_events
  FOR EACH ROW WHEN (NEW.type LIKE 'pr.%')
  EXECUTE FUNCTION faucet_record_event_membership();

-- Polling and subscription delivery use the same private observation.
CREATE FUNCTION faucet_matches_membership(eid bigint, org bigint, by_author boolean, by_sender boolean)
RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT EXISTS (
    SELECT 1 FROM faucet_event_membership m
    WHERE m.event_id = eid AND m.org_id = org
      AND (NOT by_author OR m.author_member)
      AND (NOT by_sender OR m.sender_member)
  )
$$;
