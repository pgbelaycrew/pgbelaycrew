// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errNoEntry = errors.New("no idempotency entry")

// maxCachedResponseBody caps how large a 2xx response body we are willing to
// memoize (E9). Beyond this the row is skipped entirely: the live response has
// already been streamed to the client by the time saveEntry runs, so a retry
// simply re-executes the (idempotent) request instead of replaying a cached
// copy. This keeps idempotency_keys (in-memory buffer + on-disk BYTEA) from
// being bloated by large export/list payloads. 64 KiB comfortably covers the
// command/ack JSON responses that idempotency actually targets.
const maxCachedResponseBody = 64 * 1024

// lookupEntry hits the idempotency_keys table scoped to (actor_id, key)
// (E5). `nil, errNoEntry` means this actor never used the key; `nil,
// otherErr` means the lookup itself failed.
//
// Scoping by actor closes the cross-actor key-squatting DoS: a different
// actor reusing the same key no longer matches another actor's cached row,
// so they execute their request normally instead of getting a permanent
// 409 for the TTL window. `IS NOT DISTINCT FROM` makes a NULL actor_id
// (unauthenticated / pre-actor request) match the empty-string case.
//
// TODO(migration): the unique constraint is currently PRIMARY KEY (key)
// alone (migrations/0001_init.sql). A migration must replace it with a
// composite UNIQUE (actor_id, key) so two distinct actors can each persist
// the same key concurrently; until then saveEntry's ON CONFLICT (key) means
// the second actor's response is not memoized (it still executes correctly,
// just isn't replay-cached). The app-layer scoping below is the security
// fix; the migration is the completeness fix.
func lookupEntry(ctx context.Context, pool *pgxpool.Pool, key, actorID string) (*IdempotencyEntry, error) {
	const q = `
		SELECT key, actor_id::text, request_hash, response_status, response_body, created_at, expires_at
		FROM idempotency_keys
		WHERE key = $1
		  AND actor_id IS NOT DISTINCT FROM NULLIF($2, '')::uuid
		  AND expires_at > now()
	`
	var e IdempotencyEntry
	var actor *string
	err := pool.QueryRow(ctx, q, key, actorID).Scan(
		&e.Key, &actor, &e.RequestHash,
		&e.ResponseStatus, &e.ResponseBody,
		&e.CreatedAt, &e.ExpiresAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNoEntry
		}
		return nil, err
	}
	if actor != nil {
		e.ActorID = *actor
	}
	return &e, nil
}

func saveEntry(ctx context.Context, pool *pgxpool.Pool, e IdempotencyEntry) error {
	// E9: skip caching oversized bodies. The live response was already sent;
	// not memoizing only means a retry re-executes rather than replays. This
	// is the safe failure mode and keeps the table bounded.
	if len(e.ResponseBody) > maxCachedResponseBody {
		return nil
	}
	// ON CONFLICT (key) until the composite-unique migration lands (see the
	// TODO on lookupEntry).
	const q = `
		INSERT INTO idempotency_keys
			(key, actor_id, request_hash, response_status, response_body, created_at, expires_at)
		VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7)
		ON CONFLICT (key) DO NOTHING
	`
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	_, err := pool.Exec(ctx, q,
		e.Key, e.ActorID, e.RequestHash,
		e.ResponseStatus, e.ResponseBody,
		e.CreatedAt, e.ExpiresAt,
	)
	return err
}
