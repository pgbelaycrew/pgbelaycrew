// SPDX-License-Identifier: AGPL-3.0-or-later
// Package store wraps the database connection pool and provides helpers
// shared across all data-access code. sqlc-generated code lives alongside.
package store

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PoolConfig captures the tunable knobs the operator can override via
// PGBC_DB_* env vars. Zero values fall back to a sensible default sized
// for ~50 clusters: 50 conns is enough headroom over the steady-state
// ~35 River workers (backup:5 + verify:3 + restore:3 + webhook:20 +
// compliance:4 + default:10 = 45 ceiling, typical concurrent ~10) plus
// HTTP handlers and the three 30s-tickers.
type PoolConfig struct {
	MaxConns        int
	MinConns        int
	MaxConnLifetime time.Duration
	MaxConnIdleTime time.Duration
}

// DefaultPoolConfig returns the sizing the project ships with. Bumped
// from the original (25 / 2) after a perf review showed pool exhaustion
// under bursty backup + webhook load.
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		MaxConns:        50,
		MinConns:        5,
		MaxConnLifetime: 30 * time.Minute,
		MaxConnIdleTime: 5 * time.Minute,
	}
}

// NewPool creates a configured pgx pool sized by DefaultPoolConfig.
// Use NewPoolWithConfig for explicit sizing in tests / env-driven prod.
func NewPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return NewPoolWithConfig(ctx, dsn, DefaultPoolConfig())
}

// NewPoolWithConfig creates a configured pgx pool with the supplied
// sizing. Any zero field falls back to DefaultPoolConfig so partial
// overrides are safe.
func NewPoolWithConfig(ctx context.Context, dsn string, pc PoolConfig) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	def := DefaultPoolConfig()
	if pc.MaxConns <= 0 {
		pc.MaxConns = def.MaxConns
	}
	if pc.MinConns <= 0 {
		pc.MinConns = def.MinConns
	}
	if pc.MaxConnLifetime <= 0 {
		pc.MaxConnLifetime = def.MaxConnLifetime
	}
	if pc.MaxConnIdleTime <= 0 {
		pc.MaxConnIdleTime = def.MaxConnIdleTime
	}
	if pc.MaxConns > math.MaxInt32 || pc.MinConns > math.MaxInt32 {
		return nil, fmt.Errorf("pool size out of int32 range: max=%d min=%d", pc.MaxConns, pc.MinConns)
	}
	cfg.MaxConns = int32(pc.MaxConns) //nolint:gosec // range-checked just above
	cfg.MinConns = int32(pc.MinConns) //nolint:gosec // range-checked just above
	cfg.MaxConnLifetime = pc.MaxConnLifetime
	cfg.MaxConnIdleTime = pc.MaxConnIdleTime
	cfg.HealthCheckPeriod = 30 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}
	return pool, nil
}
