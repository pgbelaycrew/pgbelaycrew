// SPDX-License-Identifier: AGPL-3.0-or-later
// Package leaderlock serializes periodic background jobs across console
// replicas using PostgreSQL session-scoped advisory locks. Without it, every
// replica's ticker fires the same sweep concurrently — double-triggering
// scheduled backups and racing the retention prune.
package leaderlock

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Distinct advisory-lock keys, one per periodic job. Arbitrary but stable
// 64-bit constants in a private namespace so they don't collide with any
// other advisory-lock users.
const (
	KeyScheduler   int64 = 0x7067_6263_0000_0001
	KeyWalRollup   int64 = 0x7067_6263_0000_0003
	KeySizeCollect int64 = 0x7067_6263_0000_0004
	KeyWatchdog    int64 = 0x7067_6263_0000_0005
	KeySandboxGC   int64 = 0x7067_6263_0000_0006
	KeyExpire      int64 = 0x7067_6263_0000_0007
	KeyWebhook     int64 = 0x7067_6263_0000_0008
)

// Guard runs fn only if it can acquire the advisory lock for key on a pooled
// connection. If another replica holds the lock, it returns ran=false and
// skips fn (no error) so this tick is a no-op on the non-leader. The lock is
// session-scoped and released before the connection returns to the pool, so a
// crashed holder's lock is freed when its backend connection drops.
func Guard(ctx context.Context, pool *pgxpool.Pool, key int64, fn func(context.Context) error) (ran bool, err error) {
	if pool == nil {
		// No pool (tests) — run unguarded.
		return true, safeRun(ctx, key, fn)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, nil
	}
	defer func() { _, _ = conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", key) }()
	return true, safeRun(ctx, key, fn)
}

// safeRun invokes fn with a recover() so a panic in a periodic job's body
// does not propagate up through the caller's ticker goroutine and kill the
// loop permanently (I11). The recovered panic is logged with its stack and
// converted into an error so the caller's existing "log on err" branch fires.
func safeRun(ctx context.Context, key int64, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("leaderlock: recovered panic in guarded job",
				"key", fmt.Sprintf("%#x", key), "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("leaderlock: guarded job panicked: %v", r)
		}
	}()
	return fn(ctx)
}
