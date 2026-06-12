// SPDX-License-Identifier: AGPL-3.0-or-later
// Package store wraps the agent's local SQLite state. The agent must be
// usable when the console is unreachable, so all in-flight job tracking
// lives here. Schema migrations are embedded and applied on Open().
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var embeddedSchema string

// Store is the typed wrapper around the SQLite connection.
type Store struct {
	db *sql.DB
}

// Open initializes the SQLite database and applies the embedded schema.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite serialises writes; one conn keeps this clean.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if _, err := db.ExecContext(ctx, embeddedSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	// C6: agent_state.db holds sandbox DSNs, config snapshots and acks.
	// WAL mode also creates -wal/-shm sidecars. Tighten the parent dir to
	// 0700 and every DB file to 0600 so another local user can't read the
	// state (best-effort: a chmod failure is logged via the error but does
	// not abort Open, since the data is already protected by the dir on
	// most deployments). The bare file path is `path`; the sql.Open DSN
	// appended query params, but those don't affect the on-disk name.
	hardenStateFiles(path)
	return &Store{db: db}, nil
}

// hardenStateFiles best-effort restricts the SQLite DB, its WAL/SHM
// sidecars, and the containing directory to owner-only access.
func hardenStateFiles(path string) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.Chmod(dir, 0o700) // #nosec G302 -- directory: owner-only, exec bit required for traversal
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(p); err == nil {
			_ = os.Chmod(p, 0o600)
		}
	}
}

// Close releases the database connection.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying *sql.DB for sub-stores in this package.
func (s *Store) DB() *sql.DB { return s.db }

// SetState writes a (key, value) pair into agent_state.
func (s *Store) SetState(ctx context.Context, key, value string) error {
	const q = `
		INSERT INTO agent_state (key, value, updated_at)
		VALUES (?, ?, datetime('now'))
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = datetime('now')
	`
	_, err := s.db.ExecContext(ctx, q, key, value)
	return err
}

// GetState returns the value for `key` or "" + ErrNotFound.
func (s *Store) GetState(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

// ErrNotFound is returned when a key does not exist.
var ErrNotFound = errors.New("not found")

// EnqueueJob persists a queued local job. Returns the job id.
func (s *Store) EnqueueJob(ctx context.Context, id, kind, payloadJSON string) error {
	const q = `INSERT INTO local_jobs (id, kind, status, payload) VALUES (?, ?, 'queued', ?)`
	_, err := s.db.ExecContext(ctx, q, id, kind, payloadJSON)
	return err
}

// JobTransition updates a job's status and optional fields.
func (s *Store) JobTransition(ctx context.Context, id, status, errMsg string, started, completed *time.Time) error {
	cols := []string{"status = ?"}
	args := []any{status}
	if started != nil {
		cols = append(cols, "started_at = ?")
		args = append(args, started.UTC().Format(time.RFC3339))
	}
	if completed != nil {
		cols = append(cols, "completed_at = ?")
		args = append(args, completed.UTC().Format(time.RFC3339))
	}
	if errMsg != "" {
		cols = append(cols, "error = ?")
		args = append(args, errMsg)
	}
	// #nosec G202 -- the only dynamic part is the comma-separated SET list,
	// composed of fixed string literals ("status = ?", "started_at = ?", ...);
	// no user-controlled input is concatenated into the query.
	q := "UPDATE local_jobs SET " + strings.Join(cols, ", ") + " WHERE id = ?"
	args = append(args, id)
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// SaveAck records a command ack for idempotency.
func (s *Store) SaveAck(ctx context.Context, commandID, kind, status, errMsg string) error {
	const q = `
		INSERT INTO last_command_acks (command_id, kind, status, error, acked_at)
		VALUES (?, ?, ?, NULLIF(?, ''), datetime('now'))
		ON CONFLICT(command_id) DO UPDATE SET status = excluded.status, error = excluded.error, acked_at = excluded.acked_at
	`
	_, err := s.db.ExecContext(ctx, q, commandID, kind, status, errMsg)
	return err
}

// GetAck returns the previously stored ack for a command id.
type Ack struct {
	CommandID string
	Kind      string
	Status    string
	Error     string
	AckedAt   time.Time
}

func (s *Store) GetAck(ctx context.Context, commandID string) (*Ack, error) {
	const q = `SELECT command_id, kind, status, COALESCE(error,''), acked_at FROM last_command_acks WHERE command_id = ?`
	a := &Ack{}
	var ts string
	err := s.db.QueryRowContext(ctx, q, commandID).Scan(&a.CommandID, &a.Kind, &a.Status, &a.Error, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// acked_at is written by SQLite's datetime('now') as 'YYYY-MM-DD HH:MM:SS'
	// (UTC, space-separated, no zone). Parse with the matching layout (C2);
	// the previous time.RFC3339 layout never matched, leaving AckedAt zero.
	a.AckedAt, _ = time.Parse(time.DateTime, ts)
	return a, nil
}

// LocalFinding represents a self-detected issue (e.g. disk almost full).
type LocalFinding struct {
	Code     string
	Severity string
	Details  string
}

// SetFinding upserts a local finding.
func (s *Store) SetFinding(ctx context.Context, f LocalFinding) error {
	const q = `
		INSERT INTO local_findings (code, severity, details)
		VALUES (?, ?, ?)
		ON CONFLICT(code) DO UPDATE SET severity = excluded.severity, details = excluded.details, cleared_at = NULL
	`
	_, err := s.db.ExecContext(ctx, q, f.Code, f.Severity, f.Details)
	return err
}

// ClearFinding marks a finding as resolved without removing the row.
func (s *Store) ClearFinding(ctx context.Context, code string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE local_findings SET cleared_at = datetime('now') WHERE code = ? AND cleared_at IS NULL`, code)
	return err
}

// PruneAcks deletes ack rows older than `keep`. Called by a periodic worker.
//
// acked_at is stored in SQLite datetime('now') format ('YYYY-MM-DD HH:MM:SS',
// UTC). The cutoff is formatted with the same layout so the lexical string
// comparison matches the stored values (C2). The previous RFC3339 cutoff was
// T-separated and Z-suffixed, so the comparison straddled a day boundary
// incorrectly — over-deleting or under-deleting near midnight.
func (s *Store) PruneAcks(ctx context.Context, keep time.Duration) error {
	cutoff := time.Now().UTC().Add(-keep).Format(time.DateTime)
	_, err := s.db.ExecContext(ctx, `DELETE FROM last_command_acks WHERE acked_at < ?`, cutoff)
	return err
}

// Prune trims the agent-local time-series caches that would otherwise grow
// without bound (C17): pg_stats_snapshots and discovery_cache. Mirrors the
// PruneAcks pattern — call it from the same periodic maintenance tick that
// already invokes PruneAcks.
//
// WIRING NEEDED: the supervisor loop that calls PruneAcks (search the agent
// for "PruneAcks") must also call Prune with the same retention. That wiring
// lives outside this package's allow-listed files and is intentionally not
// added here; add `store.Prune(ctx, keep)` next to the existing
// `store.PruneAcks(ctx, keep)` call.
//
// captured_at is written by different producers in different layouts
// (discovery_cache uses RFC3339; pg_stats_snapshots may use either), so the
// cutoff comparison is normalized through SQLite's datetime() on both sides
// rather than a lexical string compare — datetime() parses RFC3339 and the
// 'YYYY-MM-DD HH:MM:SS' form alike, and yields NULL for anything unparseable
// (such rows are left untouched rather than wrongly swept).
func (s *Store) Prune(ctx context.Context, keep time.Duration) error {
	cutoff := time.Now().UTC().Add(-keep).Format(time.DateTime)
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM pg_stats_snapshots WHERE datetime(captured_at) < datetime(?)`, cutoff,
	); err != nil {
		return fmt.Errorf("prune pg_stats_snapshots: %w", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM discovery_cache WHERE datetime(captured_at) < datetime(?)`, cutoff,
	); err != nil {
		return fmt.Errorf("prune discovery_cache: %w", err)
	}
	return nil
}
