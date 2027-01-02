-- faucet_repos holds the names that the latest delivery gave a repository.
-- This table holds the full names, in lower case, that the repository had
-- before, so that a name from before a rename still finds it while no other
-- repository holds the name.
CREATE TABLE faucet_repo_former_names (
  repo_id bigint NOT NULL CHECK (repo_id > 0),
  full_name text NOT NULL CHECK (full_name LIKE '_%/_%' AND full_name = lower(full_name)),
  left_at timestamptz NOT NULL,
  PRIMARY KEY (repo_id, full_name)
);

CREATE INDEX faucet_repo_former_names_name ON faucet_repo_former_names (full_name, left_at DESC);

-- The accounts that owned a repository before the one that faucet_repos holds.
-- An org grant covers a repository by its owner. A delivery that names one of
-- these is from before a transfer, or the repository came back, and nothing
-- tells the two apart, so it sets faucet_repos.quarantined_at: no org grant
-- covers the repository until an operator settles its owner.
CREATE TABLE faucet_repo_former_owners (
  repo_id bigint NOT NULL CHECK (repo_id > 0),
  owner_id bigint NOT NULL CHECK (owner_id > 0),
  left_at timestamptz NOT NULL,
  PRIMARY KEY (repo_id, owner_id)
);

-- Both tables start with what the log holds. Until now only a Repositories
-- delivery changed a stored name, so a row can hold a name that later
-- deliveries did not use, and the log has those names. The owner of the newest
-- event is no former owner, because a row can lag a transfer that its next
-- delivery gives it.
--
-- The server applies this while it starts, and a platform can stop a server
-- that takes long to listen. So the log is read once, into one row for each
-- owner and name of a repository, and never once for each event.
WITH seen AS MATERIALIZED (
  SELECT repo_id, owner_id, lower(repo_name) AS full_name, max(id) AS last_id, max(received_at) AS last_at
  FROM faucet_events
  WHERE repo_id > 0
  GROUP BY repo_id, owner_id, lower(repo_name)
), newest AS (
  SELECT DISTINCT ON (repo_id) repo_id, owner_id
  FROM seen
  WHERE owner_id > 0
  ORDER BY repo_id, last_id DESC
), names AS (
  INSERT INTO faucet_repo_former_names (repo_id, full_name, left_at)
  SELECT s.repo_id, s.full_name, max(s.last_at)
  FROM seen s
  JOIN faucet_repos r ON r.repo_id = s.repo_id
  WHERE s.full_name LIKE '_%/_%' AND s.full_name <> lower(r.full_name)
  GROUP BY s.repo_id, s.full_name
)
INSERT INTO faucet_repo_former_owners (repo_id, owner_id, left_at)
SELECT s.repo_id, s.owner_id, max(s.last_at)
FROM seen s
JOIN faucet_repos r ON r.repo_id = s.repo_id
JOIN newest n ON n.repo_id = s.repo_id
WHERE s.owner_id > 0 AND s.owner_id <> r.owner_id AND s.owner_id <> n.owner_id
GROUP BY s.repo_id, s.owner_id;

-- The repositories that the names in a subscription's arguments meant when it
-- was made. A renewal reads the ID here and not the name, so the subscription
-- follows a rename. The rows outlive an expired subscription, so that one that
-- lapsed comes back for the same repositories, and /cron/purge deletes those
-- that no subscribe used for long.
CREATE TABLE faucet_subscription_repos (
  key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
  name text NOT NULL CHECK (name <> '' AND name = lower(name)),
  principal text NOT NULL CHECK (principal <> ''),
  repo_id bigint NOT NULL CHECK (repo_id > 0),
  used_at timestamptz NOT NULL,
  PRIMARY KEY (key_hash, name)
);

CREATE INDEX faucet_subscription_repos_principal ON faucet_subscription_repos (principal);
CREATE INDEX faucet_subscription_repos_used ON faucet_subscription_repos (used_at);

INSERT INTO faucet_subscription_repos (key_hash, name, principal, repo_id, used_at)
SELECT key_hash, lower(arguments ->> 'repo'), principal, repo_id, updated_at
FROM faucet_subscriptions
WHERE target_kind = 'repo' AND arguments ->> 'repo' <> '';

-- faucet_repo_renames has no reader from here on. It stays until no instance of
-- an earlier build can run. A row that an earlier build quarantined stays so,
-- and its names find it again.
