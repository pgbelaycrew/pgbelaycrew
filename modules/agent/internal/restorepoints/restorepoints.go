// SPDX-License-Identifier: AGPL-3.0-or-later
// Package restorepoints owns the restore-point creation pipeline (light /
// safe / paranoid), the WAL coherence verification, and the live state
// snapshot used by the diff endpoint.
package restorepoints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/restore"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/secretscrub"
)

// Manager owns the restore-point handlers.
type Manager struct {
	deps    *runtime.Deps
	restore *restore.Manager

	// poolMu guards the lazily-created, long-lived connection pool reused
	// across commands (see pool()). [B15]
	poolMu sync.Mutex
	pool   *pgxpool.Pool
}

// New constructs a Manager.
func New(d *runtime.Deps, r *restore.Manager) *Manager {
	return &Manager{deps: d, restore: r}
}

// nameRegex enforces the same shape as the backend (alphanumeric plus
// `-_./`). Anything else is rejected before any SQL is fired.
var nameRegex = regexp.MustCompile(`^[a-zA-Z0-9_\-./]{1,63}$`)

// HandleCreate is the entry point for `CreateRestorePointCommand`.
func (m *Manager) HandleCreate(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		RpID              string `json:"rp_id"`
		Name              string `json:"name"`
		Mode              string `json:"mode"`
		CaptureTableCount bool   `json:"capture_table_counts"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	if !nameRegex.MatchString(body.Name) {
		return fmt.Errorf("invalid restore-point name %q", body.Name)
	}
	pool, err := m.getPool(ctx)
	if err != nil {
		return err
	}

	// Refuse on replica.
	var inRecovery bool
	if err := pool.QueryRow(ctx, `SELECT pg_is_in_recovery()`).Scan(&inRecovery); err != nil {
		return err
	}
	if inRecovery {
		return errors.New("cannot create restore point on a replica")
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadWrite})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	snap, err := capturePreState(ctx, tx, body.CaptureTableCount)
	if err != nil {
		return err
	}
	var lsnText string
	if err := tx.QueryRow(ctx, `SELECT pg_create_restore_point($1)::text`, body.Name).Scan(&lsnText); err != nil {
		return err
	}
	var timeline int
	_ = tx.QueryRow(ctx, `SELECT timeline_id FROM pg_control_checkpoint()`).Scan(&timeline)
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	body2, _ := json.Marshal(snap)
	_, _ = m.deps.Store.DB().ExecContext(ctx,
		`INSERT INTO restore_points_local (rp_id, name, mode, lsn, timeline, pre_state_snapshot, created_at, status)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'creating')
		 ON CONFLICT(rp_id) DO UPDATE SET lsn = excluded.lsn`,
		body.RpID, body.Name, body.Mode, lsnText, timeline, string(body2),
		time.Now().UTC().Format(time.RFC3339),
	)
	m.deps.Metrics.RestorePointTotal.WithLabelValues("success").Inc()
	return nil
}

// HandleVerifyWAL runs `wal-g wal-verify timeline`.
//
// B9: wal-verify *timeline* only proves the WAL segment history on the
// current timeline is continuous (no gaps in the archived WAL stream). It
// does NOT prove that the specific restore point's [base_backup, rp_lsn]
// range is replayable — wal-g has no per-RP coherence mode to pass the
// BaseBackupID/LSN into. The previous code decoded those two fields, ignored
// them, ran the generic timeline check, and then stamped the RP `valid` —
// a false per-RP WAL-coherence assurance.
//
// We now report an HONEST status instead of claiming per-RP validity:
//   - timeline check fails  → 'incomplete' (a genuine archive gap; the RP is
//     definitely not restorable).
//   - timeline check passes → 'wal-timeline-ok' (the WAL timeline is intact,
//     but per-RP coherence was NOT independently verified). We deliberately
//     do not write 'valid', because nothing here checked this RP's range.
//
// B9 NOTE: a true per-RP verification would require restoring to the RP's LSN
// in a sandbox (the L2/L4 pipeline) or a wal-g range-verify mode that does
// not exist today; promoting to 'valid' should only happen on that path.
func (m *Manager) HandleVerifyWAL(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		RpID         string `json:"rp_id"`
		BaseBackupID string `json:"base_backup_id"`
		LSN          string `json:"lsn"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	bin := m.deps.Config.Get().WalG.BinaryPath
	// #nosec G204 -- BinaryPath comes from agent's own config file, not user input.
	out, err := exec.CommandContext(ctx, bin, "wal-verify", "timeline").CombinedOutput()
	if err != nil {
		// B17: scrub wal-g output (may carry S3 URIs / prefixes) before it
		// is persisted to wal_missing or surfaced in the returned error.
		scrubbed := secretscrub.ScrubText(strings.TrimSpace(string(out)))
		_, _ = m.deps.Store.DB().ExecContext(ctx,
			`UPDATE restore_points_local SET status = 'incomplete', wal_missing = ? WHERE rp_id = ?`,
			scrubbed, body.RpID)
		return fmt.Errorf("wal-verify: %s: %w", scrubbed, err)
	}
	_, _ = m.deps.Store.DB().ExecContext(ctx,
		`UPDATE restore_points_local SET status = 'wal-timeline-ok', wal_verified_at = ? WHERE rp_id = ?`,
		time.Now().UTC().Format(time.RFC3339), body.RpID)
	return nil
}

// HandleDescribeState returns a live state snapshot the console will diff
// against the restore point's pre_state_snapshot.
func (m *Manager) HandleDescribeState(ctx context.Context, _ controlplane.Command) error {
	pool, err := m.getPool(ctx)
	if err != nil {
		return err
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	snap, err := capturePreState(ctx, tx, false)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(snap)
	_ = m.deps.Store.SetState(ctx, "last_state_snapshot", string(body))
	return nil
}

// capturePreState gathers the metadata the spec asks for. table_counts via
// reltuples for speed; opt-in `count_exact=true` is left for AG-09.
func capturePreState(ctx context.Context, tx pgx.Tx, exactCounts bool) (map[string]any, error) {
	out := map[string]any{}
	var pgVersion string
	if err := tx.QueryRow(ctx, `SHOW server_version`).Scan(&pgVersion); err != nil {
		return nil, err
	}
	out["pg_version"] = pgVersion

	rows, err := tx.Query(ctx, `SELECT extname, extversion FROM pg_extension`)
	if err != nil {
		return nil, err
	}
	exts := []map[string]string{}
	for rows.Next() {
		var name, version string
		if err := rows.Scan(&name, &version); err != nil {
			rows.Close()
			return nil, err
		}
		exts = append(exts, map[string]string{"name": name, "version": version})
	}
	rows.Close()
	out["extensions"] = exts

	var dbSize int64
	if err := tx.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&dbSize); err != nil {
		return nil, err
	}
	out["database_size_bytes"] = dbSize

	tableCounts := map[string]int64{}
	rows, err = tx.Query(ctx, `
		SELECT schemaname || '.' || relname, reltuples::bigint
		FROM pg_class JOIN pg_namespace ON pg_namespace.oid = pg_class.relnamespace
		JOIN pg_stat_user_tables ON pg_stat_user_tables.relid = pg_class.oid
		ORDER BY pg_table_size(pg_class.oid) DESC LIMIT 10`,
	)
	if err == nil {
		for rows.Next() {
			var name string
			var tuples int64
			if err := rows.Scan(&name, &tuples); err == nil {
				tableCounts[name] = tuples
			}
		}
		rows.Close()
	}
	if exactCounts {
		// EPIC-AG-09: replace reltuples with COUNT(*) when the operator opts in.
		out["count_mode"] = "exact"
	} else {
		out["count_mode"] = "reltuples"
	}
	out["table_counts"] = tableCounts

	hash, err := captureSchemaHash(ctx, tx)
	if err != nil {
		return nil, err
	}
	out["schema_hash"] = hash
	out["captured_at"] = time.Now().UTC().Format(time.RFC3339)
	return out, nil
}

// captureSchemaHash collects DDL fingerprints (table+column types) and
// hashes the canonical form. EPIC-AG-09 swaps in `pg_dump --schema-only`.
func captureSchemaHash(ctx context.Context, tx pgx.Tx) (string, error) {
	rows, err := tx.Query(ctx, `
		SELECT schemaname || '.' || tablename || '/' || column_name || ':' || data_type
		FROM information_schema.tables
		JOIN information_schema.columns USING (table_schema, table_name)
		WHERE table_schema NOT IN ('pg_catalog', 'information_schema')
		ORDER BY table_schema, table_name, ordinal_position
	`)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return "", err
		}
		h.Write([]byte(line))
		h.Write([]byte{0})
	}
	rows.Close()
	return hex.EncodeToString(h.Sum(nil)), nil
}

// getPool returns the Manager's long-lived connection pool, creating it on
// first use. [B15] Previously every command opened (and closed) a fresh pool
// — a full TCP+auth handshake per restore-point command. pgxpool is
// concurrency-safe, so a single cached pool is reused across commands; idle
// connections are released by the pool's own MaxConnIdleTime.
func (m *Manager) getPool(ctx context.Context) (*pgxpool.Pool, error) {
	m.poolMu.Lock()
	defer m.poolMu.Unlock()
	if m.pool != nil {
		return m.pool, nil
	}
	cfg := m.deps.Config.Get().Postgres
	dsn := cfg.DSN
	if dsn == "" {
		dsn = fmt.Sprintf("host=%s user=%s sslmode=disable", cfg.SocketDir, cfg.ObserverRole)
	}
	pcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	pcfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, err
	}
	m.pool = pool
	return pool, nil
}

// Close releases the cached connection pool. Safe to call multiple times.
func (m *Manager) Close() {
	m.poolMu.Lock()
	defer m.poolMu.Unlock()
	if m.pool != nil {
		m.pool.Close()
		m.pool = nil
	}
}
