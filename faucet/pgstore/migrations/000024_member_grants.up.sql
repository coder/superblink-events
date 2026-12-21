-- A repository name ignores case. An org grant follows the numeric ID
-- even when the bound login changes. Neither change revokes access.
CREATE FUNCTION faucet_grant_identities(grants text[]) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT AS $$
  SELECT ARRAY(
    SELECT CASE
      WHEN g LIKE 'repo:%' THEN lower(g COLLATE "C")
      WHEN g LIKE 'org:%#%' THEN 'org:#' || split_part(g, '#', 2)
      ELSE g
    END FROM unnest(grants) AS g
  )
$$;

-- A membership match reveals private information even with an unchanged
-- body. End the subscription and its queue if either permission shrinks.
CREATE FUNCTION faucet_end_member_subscriptions() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM faucet_subscriptions
  WHERE principal = 'svc:' || NEW.client_id AND arguments ? 'membership';
  RETURN NEW;
END;
$$;

CREATE TRIGGER faucet_end_member_subscriptions
  AFTER UPDATE OF disabled_at, grants, scopes ON faucet_service_clients FOR EACH ROW
  WHEN (NEW.disabled_at IS NOT NULL OR NOT 'events:subscribe' = ANY(NEW.scopes)
        OR NOT faucet_grant_identities(OLD.grants) <@ faucet_grant_identities(NEW.grants))
  EXECUTE FUNCTION faucet_end_member_subscriptions();
