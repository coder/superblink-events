-- name: ScanTargets :many
-- One EXISTS per kind of target, each on its own index, as in PollEvents.
WITH head AS (
  SELECT GREATEST(COALESCE(MAX(id), 0), (SELECT purged_through FROM faucet_purge_mark))::bigint AS max_id
  FROM faucet_events
)
SELECT
  s.key_hash, s.principal, s.event_types, s.arguments, s.target_kind, s.repo_id, s.owner_id, s.source_id, s.scanned_through,
  (SELECT COUNT(*) FROM faucet_deliveries d WHERE d.key_hash = s.key_hash)::int AS pending,
  COALESCE((SELECT jsonb_object_agg(b.name, b.repo_id) FROM faucet_subscription_repos b WHERE b.key_hash = s.key_hash), '{}')::jsonb AS repos
FROM faucet_subscriptions s, head
WHERE s.expires_at > sqlc.arg(now)
  AND s.scanned_through < head.max_id
  AND NOT s.principal = ANY(sqlc.arg(skip_principals)::text[])
  AND (
    s.scanned_through < (SELECT purged_through FROM faucet_purge_mark)
    OR (s.target_kind = 'repo' AND EXISTS (
      SELECT 1 FROM faucet_events e
      WHERE e.repo_id = s.repo_id AND e.type = ANY(s.event_types) AND e.id > s.scanned_through
    ))
    OR (s.target_kind = 'owner' AND EXISTS (
      SELECT 1 FROM faucet_events e
      WHERE e.owner_id = s.owner_id AND e.owner_id > 0 AND e.type = ANY(s.event_types) AND e.id > s.scanned_through
    ))
    OR (s.target_kind = 'source' AND EXISTS (
      SELECT 1 FROM faucet_events e
      WHERE e.source_id = s.source_id AND e.source_id > 0 AND e.type = ANY(s.event_types) AND e.id > s.scanned_through
    ))
    OR (s.target_kind = 'all' AND EXISTS (
      SELECT 1 FROM faucet_events e
      WHERE e.source_id = 0 AND e.type = ANY(s.event_types) AND e.id > s.scanned_through
    ))
  )
  AND (SELECT COUNT(*) FROM faucet_deliveries d WHERE d.key_hash = s.key_hash) < sqlc.arg(max_pending)::int
ORDER BY s.scanned_through, s.key_hash
LIMIT sqlc.arg(row_limit);

-- name: AdvanceScan :execrows
-- Every SET reads the row as it was, so a purge gap that starts while no gap is
-- owed starts its count of sends at 0.
UPDATE faucet_subscriptions
SET scanned_through = sqlc.arg(new_scanned_through),
    gap_through = GREATEST(gap_through, sqlc.arg(gap_through)::bigint),
    gap_attempts = CASE WHEN gap_through = 0 AND lost_through = 0 THEN 0 ELSE gap_attempts END
WHERE key_hash = sqlc.arg(key_hash)
  AND scanned_through = sqlc.arg(expected_scanned_through)
  AND expires_at > sqlc.arg(now);

-- name: InsertDeliveries :exec
INSERT INTO faucet_deliveries (key_hash, event_id, message_id, enqueued_at, next_attempt_at)
SELECT sqlc.arg(key_hash)::bytea, e.event_id, m.message_id, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM unnest(sqlc.arg(event_ids)::bigint[]) WITH ORDINALITY AS e(event_id, n)
JOIN unnest(sqlc.arg(message_ids)::text[]) WITH ORDINALITY AS m(message_id, n) USING (n);

-- name: ClaimDelivery :one
-- The origin expression below is faucet.CallbackOrigin written in SQL: the scheme
-- and host with the user info dropped, in lower case. ClaimGap has the same one.
WITH due AS (
  SELECT d.key_hash, d.event_id
  FROM faucet_deliveries d
  JOIN faucet_subscriptions s ON s.key_hash = d.key_hash
  WHERE s.expires_at > sqlc.arg(now)
    AND d.next_attempt_at <= sqlc.arg(now)
    AND (d.lease_until IS NULL OR d.lease_until <= sqlc.arg(now))
    AND lower(COALESCE(regexp_replace(substring(s.callback_url from '^[A-Za-z][A-Za-z0-9+.-]*://[^/?#]*'), '^([^/]*//).*@', '\1'), '')) <> ALL(sqlc.arg(skip_origins)::text[])
  ORDER BY d.next_attempt_at, d.event_id
  LIMIT 1
  FOR UPDATE OF d SKIP LOCKED
), claimed AS (
  UPDATE faucet_deliveries d
  SET attempts = d.attempts + 1, lease_until = sqlc.arg(lease_until)
  FROM due
  WHERE d.key_hash = due.key_hash AND d.event_id = due.event_id
  RETURNING d.key_hash, d.event_id, d.message_id, d.attempts, d.enqueued_at
)
SELECT
  c.key_hash, c.event_id, c.message_id, c.attempts, c.enqueued_at,
  s.created_at AS incarnation, s.event_type, s.callback_url, s.secret_enc, s.previous_secret_enc, s.previous_secret_until, s.target_kind, s.repo_id, s.owner_id, s.source_id,
  -- The watermark is below the lowest unsent event of the subscription's
  -- target now: a renewal may have moved it to another repository or owner,
  -- whose line the old target's events are not on. A delivery whose event a
  -- purge deleted may have been of the target, so it counts, as the line's
  -- purge mark.
  -- While a gap is owed, the watermark is at most the gap's hold, so that no
  -- body moves the subscriber past a loss that it was not told of: below the
  -- line's purge mark for a purge gap, so that a resume from it reports the
  -- purge, and the cursor of a lost gap, the expression that ClaimGap gives
  -- it. LEAST passes over the NULL of a gap that is not owed.
  LEAST(
    COALESCE(
      (SELECT CASE s.target_kind WHEN 'repo' THEN w.repo_seq WHEN 'owner' THEN w.owner_seq WHEN 'source' THEN w.source_seq ELSE w.id - w.all_offset END
        FROM faucet_deliveries p
        LEFT JOIN faucet_events w ON w.id = p.event_id
        WHERE p.key_hash = c.key_hash
          AND (w.id IS NULL OR CASE s.target_kind
            WHEN 'repo' THEN w.repo_id = s.repo_id
            WHEN 'owner' THEN w.owner_id = s.owner_id AND w.owner_id > 0
            WHEN 'source' THEN w.source_id = s.source_id AND w.source_id > 0
            ELSE w.source_id = 0
          END)
        ORDER BY p.event_id
        LIMIT 1),
      faucet_line_purged_through(s.target_kind, s.repo_id, s.owner_id, s.source_id)
    ) - 1,
    CASE WHEN s.gap_through > 0 THEN faucet_line_purged_through(s.target_kind, s.repo_id, s.owner_id, s.source_id) - 1 END,
    CASE WHEN s.lost_through > 0 THEN faucet_line_position(s.target_kind, s.repo_id, s.owner_id, s.source_id, GREATEST(s.lost_after, (SELECT m.purged_through FROM faucet_purge_mark m))) END
  )::bigint AS watermark,
  e.id AS stored_event_id, e.source, e.delivery_id, e.type, e.repo_id AS event_repo_id, e.owner_id AS event_owner_id, e.repo_name, e.prs, e.head_sha, COALESCE(e.data, 'null'::jsonb)::jsonb AS data, e.received_at, e.repo_seq, e.owner_seq, e.source_id AS event_source_id, e.source_seq, e.all_offset
FROM claimed c
JOIN faucet_subscriptions s ON s.key_hash = c.key_hash
LEFT JOIN faucet_events e ON e.id = c.event_id;

-- name: RescheduleDelivery :execrows
UPDATE faucet_deliveries
SET next_attempt_at = sqlc.arg(next_attempt_at), lease_until = NULL
WHERE key_hash = sqlc.arg(key_hash) AND event_id = sqlc.arg(event_id) AND message_id = sqlc.arg(message_id) AND attempts = sqlc.arg(attempt);

-- name: EndDelivery :execrows
DELETE FROM faucet_deliveries
WHERE key_hash = sqlc.arg(key_hash) AND event_id = sqlc.arg(event_id) AND message_id = sqlc.arg(message_id) AND attempts = sqlc.arg(attempt);

-- name: RecordDeliverySuccess :exec
UPDATE faucet_subscriptions
SET last_delivery_at = sqlc.arg(now), last_error = NULL, failed_since = NULL
WHERE key_hash = sqlc.arg(key_hash);

-- name: RecordDeliveryFailure :exec
UPDATE faucet_subscriptions
SET last_error = sqlc.arg(last_error), failed_since = COALESCE(failed_since, sqlc.arg(now))
WHERE key_hash = sqlc.arg(key_hash);

-- name: CountDeliveries :one
SELECT COUNT(*)::bigint AS pending FROM faucet_deliveries WHERE key_hash = sqlc.arg(key_hash);

-- name: DeleteSubscriptionIfSealed :execrows
DELETE FROM faucet_subscriptions WHERE key_hash = sqlc.arg(key_hash) AND secret_enc = sqlc.arg(secret_enc);

-- name: ExpireDeliveries :execrows
DELETE FROM faucet_deliveries
WHERE (key_hash, event_id) IN (
  SELECT d.key_hash, d.event_id
  FROM faucet_deliveries d
  JOIN faucet_subscriptions s ON s.key_hash = d.key_hash
  WHERE s.expires_at <= sqlc.arg(now)
    AND (d.lease_until IS NULL OR d.lease_until <= sqlc.arg(now))
  FOR UPDATE OF d SKIP LOCKED
);

-- name: LockSubscription :one
SELECT created_at FROM faucet_subscriptions WHERE key_hash = sqlc.arg(key_hash) FOR NO KEY UPDATE;

-- name: ClaimGap :one
-- One envelope covers a purge gap and a lost gap. With a purge gap it carries
-- the line's purge mark. With only a lost gap it carries the line's position at
-- lost_after, read at the purge mark at least: faucet_line_position then counts
-- the line's purge mark, so the cursor is never below it. ClaimDelivery holds
-- the watermark at the same expression while the gap is owed. The claim counts
-- the send, as ClaimDelivery counts an attempt.
WITH due AS (
  SELECT s.key_hash
  FROM faucet_subscriptions s
  WHERE (s.gap_through > 0 OR s.lost_through > 0)
    AND s.expires_at > sqlc.arg(now)
    AND (s.gap_lease_until IS NULL OR s.gap_lease_until <= sqlc.arg(now))
    AND lower(COALESCE(regexp_replace(substring(s.callback_url from '^[A-Za-z][A-Za-z0-9+.-]*://[^/?#]*'), '^([^/]*//).*@', '\1'), '')) <> ALL(sqlc.arg(skip_origins)::text[])
  ORDER BY s.key_hash
  LIMIT 1
  FOR UPDATE SKIP LOCKED
)
UPDATE faucet_subscriptions s
SET gap_lease_until = sqlc.arg(lease_until),
    gap_attempts = s.gap_attempts + 1
FROM due
WHERE s.key_hash = due.key_hash
RETURNING s.key_hash, s.created_at AS incarnation, s.gap_through, s.lost_through, s.gap_attempts, s.callback_url, s.secret_enc, s.previous_secret_enc, s.previous_secret_until,
  (CASE
    WHEN s.gap_through > 0 THEN faucet_line_purged_through(s.target_kind, s.repo_id, s.owner_id, s.source_id)
    ELSE faucet_line_position(s.target_kind, s.repo_id, s.owner_id, s.source_id, GREATEST(s.lost_after, (SELECT m.purged_through FROM faucet_purge_mark m)))
  END)::bigint AS cursor_position;

-- name: FinishGap :exec
-- Every SET reads the row as it was, so lost_after is reset with the
-- lost_through that the envelope covered. The endpoint took the envelope, so
-- what stays owed of a gap that grew since the claim starts its count anew.
UPDATE faucet_subscriptions
SET gap_through = CASE WHEN gap_through <= sqlc.arg(through)::bigint THEN 0 ELSE gap_through END,
    lost_through = CASE WHEN lost_through <= sqlc.arg(lost_through)::bigint THEN 0 ELSE lost_through END,
    lost_after = CASE WHEN lost_through <= sqlc.arg(lost_through)::bigint THEN 0 ELSE lost_after END,
    gap_lease_until = NULL,
    gap_attempts = 0
WHERE key_hash = sqlc.arg(key_hash) AND created_at = sqlc.arg(incarnation);

-- name: RetryGap :execrows
-- A send of the gap that the endpoint did not take, and that was not its last:
-- the next one is due at retry_at. Only the claim of the current send counts.
UPDATE faucet_subscriptions
SET gap_lease_until = sqlc.arg(retry_at)
WHERE key_hash = sqlc.arg(key_hash) AND created_at = sqlc.arg(incarnation) AND gap_attempts = sqlc.arg(attempt);

-- name: LapseGap :execrows
-- The last send of the gap, which the endpoint did not take, ends the
-- subscription at now. Only the claim of the current send counts.
UPDATE faucet_subscriptions
SET expires_at = LEAST(expires_at, sqlc.arg(now))
WHERE key_hash = sqlc.arg(key_hash) AND created_at = sqlc.arg(incarnation) AND gap_attempts = sqlc.arg(attempt);

-- name: RaiseLostGap :exec
-- A delivery that ended without its subscriber getting the event owes a gap
-- through it. Run after the delivery's row is deleted, in the transaction that
-- holds the subscription's lock: the lowest delivery left, or the lost event if
-- it is lower, is the lowest event that the subscription still had to send.
-- Every SET reads the row as it was, so the first raise sets lost_after and a
-- later one lowers it, and a raise while no gap is owed starts the count of
-- sends at 0.
UPDATE faucet_subscriptions s
SET lost_after = CASE WHEN s.lost_through = 0 THEN low.after ELSE LEAST(s.lost_after, low.after) END,
    lost_through = GREATEST(s.lost_through, sqlc.arg(event_id)::bigint),
    gap_attempts = CASE WHEN s.gap_through = 0 AND s.lost_through = 0 THEN 0 ELSE s.gap_attempts END
FROM (
  SELECT LEAST(sqlc.arg(event_id)::bigint, MIN(d.event_id)) - 1 AS after
  FROM faucet_deliveries d
  WHERE d.key_hash = sqlc.arg(key_hash)
) low
WHERE s.key_hash = sqlc.arg(key_hash);
