-- Membership filters in canonical subscription arguments hold the pinned
-- account ID, not a login. Lock the client through the subscription write:
-- a concurrent revocation must either see the subscription or prevent it.
CREATE FUNCTION faucet_check_member_grant() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  org_id text := coalesce(NEW.arguments->'author_member_of'->>0, NEW.arguments->'sender_member_of'->>0);
BEGIN
  PERFORM 1 FROM faucet_service_clients
  WHERE client_id = substr(NEW.principal, 5) AND NEW.principal LIKE 'svc:%'
    AND disabled_at IS NULL AND 'events:subscribe' = ANY(scopes)
    AND 'members:' || org_id = ANY(grants)
    AND (NOT NEW.arguments ? 'author_member_of' OR NEW.arguments->'author_member_of' = jsonb_build_array(org_id))
    AND (NOT NEW.arguments ? 'sender_member_of' OR NEW.arguments->'sender_member_of' = jsonb_build_array(org_id))
  FOR SHARE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no membership filter grant for subscription'
      USING ERRCODE = '42501', CONSTRAINT = 'faucet_check_member_grant';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER faucet_check_member_grant
  BEFORE INSERT ON faucet_subscriptions FOR EACH ROW
  WHEN (NEW.arguments ?| ARRAY['author_member_of', 'sender_member_of'])
  EXECUTE FUNCTION faucet_check_member_grant();

-- A membership match reveals private information even with an unchanged
-- body. End the subscription and its queue if either permission shrinks.
CREATE FUNCTION faucet_end_member_subscriptions() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM faucet_subscriptions
  WHERE principal = 'svc:' || NEW.client_id
    AND arguments ?| ARRAY['author_member_of', 'sender_member_of'];
  RETURN NEW;
END;
$$;

CREATE TRIGGER faucet_end_member_subscriptions
  AFTER UPDATE OF disabled_at, grants, scopes ON faucet_service_clients FOR EACH ROW
  WHEN (NEW.disabled_at IS NOT NULL OR NOT OLD.grants <@ NEW.grants OR NOT 'events:subscribe' = ANY(NEW.scopes))
  EXECUTE FUNCTION faucet_end_member_subscriptions();
