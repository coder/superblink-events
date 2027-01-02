CREATE OR REPLACE FUNCTION faucet_grant_identities(grants text[]) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT AS $$
  SELECT ARRAY(
    SELECT CASE
      WHEN g LIKE 'repo:%' THEN lower(g COLLATE "C")
      WHEN g LIKE 'org:%#%' THEN 'org:#' || split_part(g, '#', 2)
      ELSE g
    END FROM unnest(grants) AS g
  )
$$;

-- An earlier build reads no repo grant with an ID.
UPDATE faucet_service_clients
SET grants = ARRAY(
  SELECT CASE WHEN g LIKE 'repo:%#%' THEN split_part(g, '#', 1) ELSE g END
  FROM unnest(grants) WITH ORDINALITY AS u(g, n) ORDER BY n
)
WHERE EXISTS (SELECT 1 FROM unnest(grants) AS g WHERE g LIKE 'repo:%#%');
