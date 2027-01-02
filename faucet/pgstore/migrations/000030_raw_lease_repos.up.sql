-- The ID of the repository that the name at the same place in repos means, and
-- 0 for a name that no delivery had named. A lease from before this column has
-- none, and its names are compared with the name that each delivery carries.
ALTER TABLE faucet_raw_leases ADD COLUMN repo_ids bigint[] NOT NULL DEFAULT '{}';
