-- A repo grant that names its repository's ID follows the ID, as an org grant
-- follows its account's, so a change of the name in it revokes no access.
CREATE OR REPLACE FUNCTION faucet_grant_identities(grants text[]) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT AS $$
  SELECT ARRAY(
    SELECT CASE
      WHEN g LIKE 'repo:%#%' THEN 'repo:#' || split_part(g, '#', 2)
      WHEN g LIKE 'repo:%' THEN lower(g COLLATE "C")
      WHEN g LIKE 'org:%#%' THEN 'org:#' || split_part(g, '#', 2)
      ELSE g
    END FROM unnest(grants) AS g
  )
$$;
