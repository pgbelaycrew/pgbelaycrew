-- name: GetActiveIdempotencyKey :one
SELECT key, actor_id, request_hash, response_status, response_body, created_at, expires_at
FROM idempotency_keys
WHERE key = $1 AND expires_at > now();

-- name: SaveIdempotencyKey :exec
INSERT INTO idempotency_keys
    (key, actor_id, request_hash, response_status, response_body, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (key) DO NOTHING;

-- J10: PurgeExpiredIdempotencyKeys (an unbatched `DELETE ... WHERE expires_at
-- < now()`) was removed. It was never used by any Go code and diverged from
-- the real purge in internal/retention/retention.go, which deletes in bounded
-- batches via a `WHERE key IN (SELECT ... LIMIT n)` loop to avoid locking the
-- whole table. Use the retention worker's batched purge instead.
