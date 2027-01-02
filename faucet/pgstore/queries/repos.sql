-- name: GetRepository :one
SELECT repo_id, owner_id, owner_login, full_name, seen_at, (quarantined_at IS NOT NULL)::boolean AS owner_in_doubt
FROM faucet_repos
WHERE repo_id = @repo_id;

-- name: LockRepository :one
-- current_name is the name under the login that the owner holds now.
SELECT r.owner_id, r.seen_at, (r.quarantined_at IS NOT NULL)::boolean AS owner_in_doubt, r.full_name, COALESCE(o.login || '/' || split_part(r.full_name, '/', 2), r.full_name)::text AS current_name
FROM faucet_repos r
LEFT JOIN faucet_owners o ON o.owner_id = r.owner_id
WHERE r.repo_id = @repo_id
FOR UPDATE OF r;

-- name: RecordRepository :exec
-- A delivery that came before the one that wrote the row changes nothing, and
-- neither does one that is known to be late (faucet.RepositorySeenLate). A
-- deleted repository that takes another name was restored.
INSERT INTO faucet_repos (repo_id, owner_id, owner_login, full_name, seen_at)
VALUES (@repo_id, @owner_id, @owner_login, @full_name, @seen_at)
ON CONFLICT (repo_id) DO UPDATE
SET owner_id = excluded.owner_id, owner_login = excluded.owner_login,
    full_name = excluded.full_name, seen_at = excluded.seen_at,
    deleted_at = CASE WHEN lower(faucet_repos.full_name) = lower(excluded.full_name) THEN faucet_repos.deleted_at END
WHERE faucet_repos.seen_at <= excluded.seen_at AND excluded.seen_at > to_timestamp(0);

-- name: RecordRepositoryDeleted :exec
UPDATE faucet_repos SET deleted_at = COALESCE(deleted_at, @at::timestamptz) WHERE repo_id = @repo_id;

-- name: DeletedRepositories :many
SELECT repo_id FROM faucet_repos WHERE repo_id = ANY(@repo_ids::bigint[]) AND deleted_at IS NOT NULL;

-- name: IsFormerOwner :one
SELECT EXISTS (
  SELECT 1 FROM faucet_repo_former_owners WHERE repo_id = @repo_id AND owner_id = @owner_id
)::boolean AS former;

-- name: RecordFormerOwner :exec
INSERT INTO faucet_repo_former_owners (repo_id, owner_id, left_at)
VALUES (@repo_id, @owner_id, @left_at)
ON CONFLICT (repo_id, owner_id) DO UPDATE SET left_at = excluded.left_at;

-- name: DoubtOwner :exec
UPDATE faucet_repos SET quarantined_at = COALESCE(quarantined_at, @at::timestamptz) WHERE repo_id = @repo_id;

-- name: RecordFormerNames :exec
-- Records each of names, in any case, but the one that the repository takes.
INSERT INTO faucet_repo_former_names (repo_id, full_name, left_at)
SELECT DISTINCT @repo_id::bigint, lower(n.name), @left_at::timestamptz
FROM unnest(@names::text[]) AS n(name)
WHERE lower(n.name) <> lower(@taken::text)
ON CONFLICT (repo_id, full_name) DO UPDATE SET left_at = excluded.left_at;

-- name: GetRepositoriesByName :many
-- For each name, in lower case, the repository that holds it now, and without
-- one the repository that held it last. The owner part of a name that a
-- repository holds now is the login that its owner holds now, which its row
-- lacks when GitHub renamed the owner and no delivery named the repository
-- since. Of two rows with one name, as when a repository was deleted and
-- another took its name, one that is not known to be deleted holds it, and of
-- those the one that a delivery named latest. When
-- the owner of the one found is quarantined, the name finds none, and not an
-- older one.
SELECT n.name::text AS name, found.repo_id, found.owner_id, found.owner_login, found.full_name, found.owner_in_doubt
FROM unnest(@names::text[]) AS n(name)
CROSS JOIN LATERAL (
  SELECT c.repo_id, c.owner_id, o.login AS owner_login, (o.login || '/' || split_part(c.full_name, '/', 2))::text AS full_name,
    o.quarantined_at, c.owner_in_doubt
  FROM (
    SELECT r.repo_id, r.owner_id, r.full_name, (r.quarantined_at IS NOT NULL)::boolean AS owner_in_doubt, 0 AS past, r.deleted_at IS NOT NULL AS deleted, r.seen_at AS at
    FROM faucet_owners h
    JOIN faucet_repos r ON r.owner_id = h.owner_id
    WHERE lower(h.login) = split_part(n.name, '/', 1) AND h.quarantined_at IS NULL
      AND lower(split_part(r.full_name, '/', 2)) = split_part(n.name, '/', 2)
    UNION ALL
    SELECT r.repo_id, r.owner_id, r.full_name, r.quarantined_at IS NOT NULL, 1, r.deleted_at IS NOT NULL, r.seen_at
    FROM faucet_repos r
    WHERE lower(r.full_name) = n.name
    UNION ALL
    SELECT r.repo_id, r.owner_id, r.full_name, r.quarantined_at IS NOT NULL, 1, r.deleted_at IS NOT NULL, f.left_at
    FROM faucet_repo_former_names f
    JOIN faucet_repos r ON r.repo_id = f.repo_id
    WHERE f.full_name = n.name
  ) c
  JOIN faucet_owners o ON o.owner_id = c.owner_id
  ORDER BY c.past, (c.past = 0 AND c.deleted), c.at DESC, c.repo_id DESC
  LIMIT 1
) found
WHERE found.quarantined_at IS NULL;

-- name: RecordSubscriptionRepos :exec
INSERT INTO faucet_subscription_repos (key_hash, name, principal, repo_id, used_at)
SELECT @key_hash::bytea, n.name, @principal::text, i.repo_id, @used_at::timestamptz
FROM unnest(@names::text[]) WITH ORDINALITY AS n(name, at)
JOIN unnest(@repo_ids::bigint[]) WITH ORDINALITY AS i(repo_id, at) USING (at)
WHERE i.repo_id > 0
ON CONFLICT (key_hash, name) DO UPDATE SET repo_id = excluded.repo_id, used_at = excluded.used_at;

-- name: SubscriptionRepos :many
SELECT name, repo_id FROM faucet_subscription_repos WHERE key_hash = @key_hash;

-- name: DeleteSubscriptionRepos :exec
DELETE FROM faucet_subscription_repos WHERE key_hash = @key_hash AND principal = @principal;

-- name: DeleteSubscriptionReposOf :exec
DELETE FROM faucet_subscription_repos WHERE principal = @principal;

-- name: DeleteUnusedSubscriptionRepos :execrows
DELETE FROM faucet_subscription_repos WHERE used_at < @before;

-- name: LockName :exec
-- Holds a lock of the account that key names until the transaction ends, so
-- that GitHub's answers for one are written in the order in which they were
-- asked.
SELECT pg_advisory_xact_lock(hashtextextended(@key::text, 0));

-- name: ReleaseOwnerLogin :exec
-- Another account that holds the login gives it up, because one login names
-- one account. It keeps its row, quarantined, so that its next delivery asks
-- GitHub for its login.
UPDATE faucet_owners SET quarantined_at = now()
WHERE lower(login) = lower(@login::text) AND owner_id <> @owner_id AND quarantined_at IS NULL;

-- name: RecordOwner :exec
INSERT INTO faucet_owners (owner_id, login)
VALUES (@owner_id, @login)
ON CONFLICT (owner_id) DO UPDATE SET login = excluded.login, quarantined_at = NULL;

-- name: AddOwner :execrows
-- An account that holds a row, or a login that a row holds or held before
-- its quarantine, makes it write nothing.
INSERT INTO faucet_owners (owner_id, login)
SELECT @owner_id::bigint, @login::text
WHERE NOT EXISTS (SELECT 1 FROM faucet_owners WHERE lower(login) = lower(@login::text))
ON CONFLICT DO NOTHING;

-- name: QuarantineOwner :exec
-- The account and the account that holds the login, if any, hold no login.
UPDATE faucet_owners SET quarantined_at = COALESCE(quarantined_at, now())
WHERE owner_id = @owner_id OR (lower(login) = lower(@login::text) AND quarantined_at IS NULL);

-- name: GetOwnerByID :one
SELECT owner_id, login, (quarantined_at IS NOT NULL)::boolean AS quarantined
FROM faucet_owners
WHERE owner_id = @owner_id;

-- name: GetOwnerByLogin :one
SELECT owner_id, login
FROM faucet_owners
WHERE lower(login) = lower(@login::text) AND quarantined_at IS NULL;
