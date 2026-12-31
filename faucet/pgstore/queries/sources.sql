-- name: AddSource :one
INSERT INTO faucet_sources (name, created_at)
VALUES (sqlc.arg(name), sqlc.arg(created_at))
ON CONFLICT (name) DO NOTHING
RETURNING *;

-- name: SourceByName :one
SELECT * FROM faucet_sources WHERE name = sqlc.arg(name);

-- name: ListSources :many
SELECT * FROM faucet_sources ORDER BY name COLLATE "C";

-- name: ShareSource :one
-- Holds off LockSource, and so a removal of the source and of its readers,
-- until the transaction ends. What the transaction then checks takes a
-- statement of its own, whose snapshot is taken with the lock held.
SELECT id FROM faucet_sources WHERE id = sqlc.arg(id) FOR SHARE;

-- name: LockSource :one
SELECT id FROM faucet_sources WHERE id = sqlc.arg(id) FOR UPDATE;

-- name: DeleteSource :exec
DELETE FROM faucet_sources WHERE id = sqlc.arg(id);

-- name: DeleteSourceSubscriptions :execrows
DELETE FROM faucet_subscriptions WHERE source_id = sqlc.arg(source_id)::bigint AND source_id > 0;

-- name: DeleteSourceEvents :execrows
DELETE FROM faucet_events WHERE source_id = sqlc.arg(source_id)::bigint AND source_id > 0;

-- name: DeleteSourceLine :exec
DELETE FROM faucet_event_lines WHERE kind = 'source' AND target_id = sqlc.arg(source_id);

-- name: UpsertSourceReader :exec
INSERT INTO faucet_source_readers (source_id, user_id, login, added_at)
VALUES (sqlc.arg(source_id), sqlc.arg(user_id), sqlc.arg(login), sqlc.arg(added_at))
ON CONFLICT (source_id, user_id) DO UPDATE SET login = EXCLUDED.login;

-- name: DeleteSourceReader :execrows
DELETE FROM faucet_source_readers WHERE source_id = sqlc.arg(source_id) AND user_id = sqlc.arg(user_id);

-- name: ListSourceReaders :many
SELECT * FROM faucet_source_readers WHERE source_id = sqlc.arg(source_id) ORDER BY user_id;

-- name: ReadsSource :one
SELECT EXISTS (
  SELECT 1 FROM faucet_source_readers WHERE source_id = sqlc.arg(source_id) AND user_id = sqlc.arg(user_id)
);

-- name: PrincipalReadsSource :one
-- A browser login's principal is the login of its connection.
SELECT EXISTS (
  SELECT 1 FROM faucet_source_readers r
  JOIN faucet_connections c ON c.provider = 'github' AND c.upstream_user_id = r.user_id
  WHERE r.source_id = sqlc.arg(source_id) AND c.login = sqlc.arg(principal)
);

-- name: DeleteSubscriptionsWithoutReader :execrows
DELETE FROM faucet_subscriptions s
WHERE s.source_id = sqlc.arg(source_id)::bigint AND s.source_id > 0
  AND NOT starts_with(s.principal, sqlc.arg(service_prefix)::text)
  AND NOT EXISTS (
    SELECT 1 FROM faucet_source_readers r
    JOIN faucet_connections c ON c.provider = 'github' AND c.upstream_user_id = r.user_id
    WHERE r.source_id = s.source_id AND c.login = s.principal
  );
