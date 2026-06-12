// SPDX-License-Identifier: AGPL-3.0-or-later
// Package migrate brings the console's state DB up to schema from inside the
// console binary at startup. It runs the two migrators the old one-shot
// `console-migrate` container used to run out of band:
//
//   - goose, for the application schema (the embedded migrations/*.sql), and
//   - River's built-in migrator, for the job-queue schema.
//
// Both are idempotent, and the whole sequence is serialized across console
// replicas by a blocking PostgreSQL advisory lock: on a simultaneous cold
// start, one replica migrates while the others wait, then acquire the lock,
// find nothing to apply, and release it. This replaces the separate migrate
// image entirely — see docs/docker-compose.prod.yml.
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/pgbelaycrew/console/migrations"
)

// advisoryLockKey serializes migration across replicas. It lives in the same
// private 0x70676263 ("pgbc") namespace as leaderlock's keys but is distinct
// from all of them, and unlike leaderlock this is a *blocking* lock
// (pg_advisory_lock, not pg_try_advisory_lock) — losers wait, they do not skip.
const advisoryLockKey int64 = 0x7067_6263_0000_0010

// Run applies the goose schema migrations and the River queue migrations,
// holding a blocking advisory lock for the duration so concurrent replicas
// migrate exactly once. dsn is used to open the database/sql handle goose
// needs; pool is reused for the lock and for River's migrator.
func Run(ctx context.Context, dsn string, pool *pgxpool.Pool, logger *slog.Logger) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migrate conn: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", advisoryLockKey); err != nil {
		return fmt.Errorf("acquire migrate lock: %w", err)
	}
	defer func() {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", advisoryLockKey); err != nil {
			logger.Warn("migrate: failed to release advisory lock", "err", err)
		}
	}()

	if err := runGoose(ctx, dsn, logger); err != nil {
		return fmt.Errorf("schema (goose): %w", err)
	}
	if err := runRiver(ctx, pool, logger); err != nil {
		return fmt.Errorf("queue (river): %w", err)
	}
	return nil
}

// runGoose applies the embedded application-schema migrations. goose speaks
// database/sql, so it gets its own short-lived *sql.DB over the pgx stdlib
// driver rather than borrowing the pgx pool.
func runGoose(ctx context.Context, dsn string, logger *slog.Logger) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open sql db: %w", err)
	}
	defer func() { _ = db.Close() }()

	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(gooseLogger{logger})
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set dialect: %w", err)
	}
	// "." is the root of migrations.FS (the embedded *.sql live at the top
	// level of the migrations package).
	if err := goose.UpContext(ctx, db, "."); err != nil {
		return fmt.Errorf("up: %w", err)
	}
	return nil
}

// runRiver applies River's queue-schema migrations using the same pool the
// River client will run on, guaranteeing the migrator version matches the
// linked River library (no separate CLI to keep in lockstep).
func runRiver(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return fmt.Errorf("new migrator: %w", err)
	}
	res, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	if err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	if len(res.Versions) > 0 {
		logger.Info("river queue schema migrated", "versions", len(res.Versions))
	}
	return nil
}

// gooseLogger adapts slog to goose's logger interface so migration output
// lands in the console's structured log stream instead of stdout.
type gooseLogger struct{ l *slog.Logger }

func (g gooseLogger) Printf(format string, v ...any) { g.l.Info(fmt.Sprintf(format, v...)) }
func (g gooseLogger) Fatalf(format string, v ...any) { g.l.Error(fmt.Sprintf(format, v...)) }
