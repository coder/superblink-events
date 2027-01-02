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

-- Until now only a Repositories delivery changed a stored name, so a row can
-- hold a name that later deliveries did not use. The log has those names.
INSERT INTO faucet_repo_former_names (repo_id, full_name, left_at)
SELECT e.repo_id, lower(e.repo_name), max(e.received_at)
FROM faucet_events e
JOIN faucet_repos r ON r.repo_id = e.repo_id
WHERE e.repo_name LIKE '_%/_%' AND lower(e.repo_name) <> lower(r.full_name)
GROUP BY e.repo_id, lower(e.repo_name);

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

-- faucet_repos.quarantined_at and faucet_repo_renames have no reader from here
-- on. They stay until no instance of an earlier build can run.
