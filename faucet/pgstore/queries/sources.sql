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

-- name: ListSourcesOfReader :many
SELECT s.* FROM faucet_sources s
JOIN faucet_source_readers r ON r.source_id = s.id
WHERE r.user_id = sqlc.arg(user_id) ORDER BY s.name COLLATE "C";

-- name: SubscriberReadsSource :one
-- arguments are those of a subscription, which name the connection of its
-- user. The login does not identify the user: GitHub can give it to another.
SELECT EXISTS (
  SELECT 1 FROM faucet_source_readers r
  JOIN faucet_connections c ON c.provider = 'github' AND c.upstream_user_id = r.user_id
  WHERE r.source_id = sqlc.arg(source_id) AND c.id = sqlc.arg(arguments)::text::jsonb ->> 'connection_id'
);

-- name: DeleteSubscriptionsWithoutReader :execrows
DELETE FROM faucet_subscriptions s
WHERE s.source_id = sqlc.arg(source_id)::bigint AND s.source_id > 0
  AND NOT starts_with(s.principal, sqlc.arg(service_prefix)::text)
  AND NOT EXISTS (
    SELECT 1 FROM faucet_source_readers r
    JOIN faucet_connections c ON c.provider = 'github' AND c.upstream_user_id = r.user_id
    WHERE r.source_id = s.source_id AND c.id = s.arguments ->> 'connection_id'
  );

-- name: PublishSourceKey :exec
INSERT INTO faucet_source_keys (public_key, published_at)
VALUES (sqlc.arg(public_key), sqlc.arg(published_at))
ON CONFLICT (public_key) DO NOTHING;

-- name: ListSourceKeys :many
SELECT public_key, published_at FROM faucet_source_keys ORDER BY id DESC;

-- name: UseSourceKey :execrows
UPDATE faucet_source_keys SET id = DEFAULT WHERE public_key = sqlc.arg(public_key);

-- name: EndSourceSecret :exec
UPDATE faucet_source_secrets SET expires_at = sqlc.arg(expires_at)::timestamptz
WHERE source_id = sqlc.arg(source_id) AND expires_at IS NULL;

-- name: DeleteEndedSourceSecrets :exec
DELETE FROM faucet_source_secrets
WHERE source_id = sqlc.arg(source_id) AND expires_at <= sqlc.arg(now)::timestamptz;

-- name: PurgeSourceSecrets :execrows
DELETE FROM faucet_source_secrets WHERE expires_at <= sqlc.arg(now)::timestamptz;

-- name: DeleteSourceSecrets :exec
DELETE FROM faucet_source_secrets WHERE source_id = sqlc.arg(source_id);

-- name: InsertSourceSecret :exec
INSERT INTO faucet_source_secrets (source_id, public_key, sealed, added_at)
VALUES (sqlc.arg(source_id), sqlc.arg(public_key), sqlc.arg(sealed), sqlc.arg(added_at));

-- name: ListSourceSecrets :many
SELECT * FROM faucet_source_secrets
WHERE source_id = sqlc.arg(source_id) AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
ORDER BY id DESC;
