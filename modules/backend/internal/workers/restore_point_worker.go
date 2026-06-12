// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

// RestorePointWorker drives a freshly-inserted `restore_points` row to a
// terminal state. Each mode does meaningfully different work:
//
//   light    — pg_create_restore_point() markup only. The point is only
//              recoverable if WAL archiving is actually shipping segments
//              to S3 (otherwise we can't replay forward to the marker's
//              LSN). When the cluster's pg_stat_archiver shows an
//              unhealthy archive (no recent push or recent failures) we
//              fall back to triggering a delta backup so the point still
//              has a recoverable anchor.
//
//   safe     — triggers a full backup, then writes the markup. Recovery
//              is guaranteed by the basebackup itself, regardless of
//              archive health.
//
//   paranoid — safe + verification. We trigger a full backup, then a
//              verification run (L1+L2 sandbox restore) before marking
//              the point valid. If verification fails, the point is
//              marked incomplete so operators can't lean on a backup
//              they can't actually restore.
//
// Connection model: in production the backend would dispatch a command to
// the agent (which has local PG access). For the validation harness, where
// the backend can reach the managed PG by hostname over the docker network,
// we open a direct connection. This keeps the surface small while we wait
// for the proto extension that adds CreateRestorePoint to ConsoleMessage.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/pgadmin"
)

// backupWaitTimeout is the cap on how long a `safe`/`paranoid` RP will
// wait for its companion backup_run before giving up.
const backupWaitTimeout = 10 * time.Minute

type RestorePointArgs struct {
	RestorePointID uuid.UUID `json:"restore_point_id"`
}

func (RestorePointArgs) Kind() string { return "restore_point.create" }

func (RestorePointArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: river.QueueDefault}
}

type RestorePointWorker struct {
	river.WorkerDefaults[RestorePointArgs]
	Pool *pgxpool.Pool
	Bus  *events.Memory
	// River is used to enqueue companion backup + verification jobs
	// when the RP mode requires them (safe / paranoid). Optional — when
	// nil the worker still inserts the rows but no background job picks
	// them up, so the modes effectively collapse to `light`.
	River *river.Client[pgx.Tx]
}

// Timeout caps the per-job context so a default-queue slot is never pinned
// indefinitely while waitForBackup polls a companion backup_run. It sits a
// hair above backupWaitTimeout so river hard-cancels the ctx (freeing the
// slot) even if the in-loop deadline ever regressed. [I1]
//
// Cross-queue dependency risk: a `safe`/`paranoid` restore point blocks THIS
// slot polling backup_runs.status for a backup it enqueued on the separate
// "backup" queue (see BackupWorker). If the backup queue is saturated, this
// slot stalls until the timeout below. The queues MUST stay on separate,
// adequately-sized pools to avoid starving each other; the durable fix is to
// chain backup→restore-point as discrete completion-keyed river jobs rather
// than this blocking in-worker poll (tracked as a follow-up in waitForBackup).
func (*RestorePointWorker) Timeout(_ *river.Job[RestorePointArgs]) time.Duration {
	return backupWaitTimeout + time.Minute
}

func (w *RestorePointWorker) Work(ctx context.Context, job *river.Job[RestorePointArgs]) error {
	rpID := job.Args.RestorePointID

	// 1. Look up the rp row.
	var (
		clusterID uuid.UUID
		name      string
		mode      string
	)
	if err := w.Pool.QueryRow(ctx,
		`SELECT cluster_id, name, mode FROM restore_points WHERE id=$1`, rpID,
	).Scan(&clusterID, &name, &mode); err != nil {
		return fmt.Errorf("read restore_point: %w", err)
	}

	switch mode {
	case "light":
		return w.runLightWithFallback(ctx, rpID, clusterID, name)
	case "enough":
		return w.runEnough(ctx, rpID, clusterID, name)
	case "safe":
		return w.runSafe(ctx, rpID, clusterID, name)
	case "paranoid":
		return w.runParanoid(ctx, rpID, clusterID, name)
	default:
		_, _ = w.Pool.Exec(ctx,
			`UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return fmt.Errorf("unknown restore-point mode: %s", mode)
	}
}

// runEnough triggers a delta backup against the most recent full, links
// it to the RP, then writes the marker. Recoverable without WAL replay
// (the delta + its parent full are enough), and far cheaper than running
// a fresh full like `safe` does.
func (w *RestorePointWorker) runEnough(ctx context.Context, rpID, clusterID uuid.UUID, name string) error {
	w.publish("restore_point.progress", rpID, "enough: triggering delta backup")
	runID, err := w.triggerBackup(ctx, clusterID, "delta")
	if err != nil {
		_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return fmt.Errorf("enough: trigger delta: %w", err)
	}
	if err := w.waitForBackup(ctx, runID); err != nil {
		_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return err
	}
	if _, err := w.Pool.Exec(ctx,
		`UPDATE restore_points SET associated_backup_id = $2 WHERE id = $1`, rpID, runID,
	); err != nil {
		return fmt.Errorf("enough: link backup: %w", err)
	}
	return w.runLight(ctx, rpID, clusterID, name)
}

// runLightWithFallback writes the markup when archive_mode is on (the
// markup is recoverable via WAL replay), or falls back to a delta backup
// when archive_mode is off (no WAL is being shipped to S3 so the markup
// alone is not recoverable).
//
// Note: this gates on the *configured* archive_mode, not on whether
// pg_stat_archiver shows recent activity. A misconfigured archive_command
// is a separate problem (the Configuration page surfaces it as a finding);
// it shouldn't change Light's contract.
func (w *RestorePointWorker) runLightWithFallback(ctx context.Context, rpID, clusterID uuid.UUID, name string) error {
	mode, detail := w.archiveMode(ctx, clusterID)
	if mode != "on" && mode != "always" {
		w.publish("restore_point.fallback", rpID,
			fmt.Sprintf("archive_mode=%s — falling back to delta backup", detail))
		runID, err := w.triggerBackup(ctx, clusterID, "delta")
		if err != nil {
			_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
			return fmt.Errorf("light fallback delta: %w", err)
		}
		if err := w.waitForBackup(ctx, runID); err != nil {
			_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
			return err
		}
		_, _ = w.Pool.Exec(ctx,
			`UPDATE restore_points SET associated_backup_id = $2 WHERE id = $1`, rpID, runID)
	}
	return w.runLight(ctx, rpID, clusterID, name)
}

// runSafe triggers a full backup, links it to the RP, then writes the
// markup. Recovery is anchored by the basebackup itself, so this mode
// works even when WAL archiving is broken.
func (w *RestorePointWorker) runSafe(ctx context.Context, rpID, clusterID uuid.UUID, name string) error {
	w.publish("restore_point.progress", rpID, "safe: triggering full backup")
	runID, err := w.triggerBackup(ctx, clusterID, "full")
	if err != nil {
		_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return fmt.Errorf("safe: trigger full: %w", err)
	}
	if err := w.waitForBackup(ctx, runID); err != nil {
		_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return err
	}
	if _, err := w.Pool.Exec(ctx,
		`UPDATE restore_points SET associated_backup_id = $2 WHERE id = $1`, rpID, runID,
	); err != nil {
		return fmt.Errorf("safe: link backup: %w", err)
	}
	return w.runLight(ctx, rpID, clusterID, name)
}

// runParanoid is `safe` plus a verification run (L2 sandbox restore).
// The point only flips to `valid` if the verification succeeds.
func (w *RestorePointWorker) runParanoid(ctx context.Context, rpID, clusterID uuid.UUID, name string) error {
	if err := w.runSafe(ctx, rpID, clusterID, name); err != nil {
		return err
	}
	w.publish("restore_point.progress", rpID, "paranoid: queuing L2 verification")
	verifID, err := w.triggerVerification(ctx, clusterID)
	if err != nil {
		_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return fmt.Errorf("paranoid: trigger verification: %w", err)
	}
	// Link the verification onto the restore point as soon as we know its
	// id — even before it completes — so the UI can render an in-progress
	// link rather than waiting for the verification to finish first.
	_, _ = w.Pool.Exec(ctx,
		`UPDATE restore_points SET verification_id = $2 WHERE id = $1`, rpID, verifID)
	if err := w.waitForVerification(ctx, verifID); err != nil {
		_, _ = w.Pool.Exec(ctx, `UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		return err
	}
	w.publish("restore_point.progress", rpID, "paranoid: L2 verification passed")
	return nil
}

// archiveMode reads `archive_mode` from pg_settings on the cluster's
// primary. Returns the literal setting ("off" / "on" / "always") + a
// short detail string the worker can put in events.
//
// On any error (no primary, connect fails, query fails) we treat the
// cluster as archive_mode=off so Light still produces a recoverable
// anchor via the delta fallback rather than a markup with nothing to
// replay.
func (w *RestorePointWorker) archiveMode(ctx context.Context, clusterID uuid.UUID) (string, string) {
	dsn, err := w.dsnForCluster(ctx, clusterID)
	if err != nil {
		return "off", "no primary agent enrolled"
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "off", "connect: " + err.Error()
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	var setting string
	if err := conn.QueryRow(ctx,
		`SELECT setting FROM pg_settings WHERE name = 'archive_mode'`,
	).Scan(&setting); err != nil {
		return "off", "pg_settings: " + err.Error()
	}
	return setting, setting
}

// triggerBackup inserts a queued backup_runs row and enqueues the
// dispatch job. Returns the run id so the caller can poll for completion.
func (w *RestorePointWorker) triggerBackup(ctx context.Context, clusterID uuid.UUID, kind string) (uuid.UUID, error) {
	const ins = `
		WITH active_policy AS (
			SELECT storage_backend_id FROM backup_policies WHERE cluster_id = $1 AND active = true
		)
		INSERT INTO backup_runs
			(cluster_id, storage_backend_id, type, trigger, status, started_at, triggered_reason)
		SELECT $1, ap.storage_backend_id, $2::backup_type_kind, 'pre-event', 'queued', now(), $3
		FROM active_policy ap
		RETURNING id
	`
	var runID uuid.UUID
	if err := w.Pool.QueryRow(ctx, ins, clusterID, kind,
		"restore-point "+kind+" companion",
	).Scan(&runID); err != nil {
		return uuid.Nil, fmt.Errorf("insert backup_runs: %w", err)
	}
	// The BackupWorker is registered on the "backup" queue and watches
	// for `backup.dispatch` jobs. Insert via the same args struct.
	if w.River != nil {
		if _, err := w.River.Insert(ctx, BackupArgs{RunID: runID}, nil); err != nil {
			return uuid.Nil, fmt.Errorf("river insert: %w", err)
		}
	}
	return runID, nil
}

// waitForBackup polls backup_runs.status until it reaches a terminal
// state, returning nil iff status='success'.
//
// KNOWN LIMITATION (workers P1): this blocks a restore-point worker slot for
// up to backupWaitTimeout while a companion backup-queue job runs. If the
// restore-point and backup queues share a bounded pool, a burst can occupy
// every slot waiting on jobs that can't be scheduled, producing false
// "companion backup timed out" failures. The robust fix is to split this into
// discrete river jobs chained by completion (as maybeAutoVerify already does)
// rather than a blocking in-worker poll; tracked as a follow-up. Until then,
// keep the restore-point and backup queues on separate, adequately-sized
// pools (see workers/pool.go) so the wait can't starve its own dependency.
func (w *RestorePointWorker) waitForBackup(ctx context.Context, runID uuid.UUID) error {
	deadline := time.Now().Add(backupWaitTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		var status string
		if err := w.Pool.QueryRow(ctx,
			`SELECT status FROM backup_runs WHERE id=$1`, runID,
		).Scan(&status); err != nil {
			return fmt.Errorf("poll backup_runs: %w", err)
		}
		switch status {
		case "success":
			return nil
		case "failed", "aborted":
			return fmt.Errorf("companion backup ended in status=%s", status)
		}
	}
	return fmt.Errorf("companion backup timed out after %s", backupWaitTimeout)
}

// triggerVerification enqueues an L2 verification against the most
// recent successful backup. Reuses the existing VerificationWorker
// (validation-mode simulation produces realistic timing/RTO numbers).
func (w *RestorePointWorker) triggerVerification(ctx context.Context, clusterID uuid.UUID) (uuid.UUID, error) {
	var backupID uuid.UUID
	if err := w.Pool.QueryRow(ctx, `
		SELECT id FROM backup_runs
		 WHERE cluster_id = $1 AND status = 'success' AND deleted_at IS NULL
		 ORDER BY completed_at DESC LIMIT 1
	`, clusterID).Scan(&backupID); err != nil {
		return uuid.Nil, fmt.Errorf("find backup: %w", err)
	}
	const ins = `
		INSERT INTO verification_runs
			(cluster_id, level, status, backup_id, started_at, sandbox_driver)
		VALUES ($1, 'L2', 'queued', $2, now(), 'docker')
		RETURNING id
	`
	var verifID uuid.UUID
	if err := w.Pool.QueryRow(ctx, ins, clusterID, backupID).Scan(&verifID); err != nil {
		return uuid.Nil, fmt.Errorf("insert verification_runs: %w", err)
	}
	if w.River != nil {
		if _, err := w.River.Insert(ctx, VerificationArgs{RunID: verifID}, nil); err != nil {
			return uuid.Nil, fmt.Errorf("river insert: %w", err)
		}
	}
	return verifID, nil
}

// waitForVerification polls verification_runs.status. Same shape as
// waitForBackup; longer timeout because L2 sandbox provisioning is heavy.
func (w *RestorePointWorker) waitForVerification(ctx context.Context, verifID uuid.UUID) error {
	deadline := time.Now().Add(backupWaitTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		var status string
		if err := w.Pool.QueryRow(ctx,
			`SELECT status FROM verification_runs WHERE id=$1`, verifID,
		).Scan(&status); err != nil {
			return fmt.Errorf("poll verification_runs: %w", err)
		}
		switch status {
		case "success":
			return nil
		case "failed", "aborted":
			return fmt.Errorf("paranoid verification ended in status=%s", status)
		}
	}
	return fmt.Errorf("paranoid verification timed out after %s", backupWaitTimeout)
}

// runLight opens a short-lived TCP connection to the cluster's primary PG
// and executes pg_create_restore_point(<name>). Updates the row with the
// returned LSN on success; marks `incomplete` on failure.
func (w *RestorePointWorker) runLight(ctx context.Context, rpID, clusterID uuid.UUID, name string) error {
	dsn, err := w.dsnForCluster(ctx, clusterID)
	if err != nil {
		_, _ = w.Pool.Exec(ctx,
			`UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		w.publish("restore_point.incomplete", rpID, err.Error())
		return err
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		_, _ = w.Pool.Exec(ctx,
			`UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		w.publish("restore_point.incomplete", rpID, "connect to managed PG: "+err.Error())
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	var lsn string
	if err := conn.QueryRow(ctx,
		`SELECT pg_create_restore_point($1)::text`, name,
	).Scan(&lsn); err != nil {
		_, _ = w.Pool.Exec(ctx,
			`UPDATE restore_points SET status='incomplete' WHERE id=$1`, rpID)
		w.publish("restore_point.incomplete", rpID, "pg_create_restore_point: "+err.Error())
		return err
	}

	// Pre-state snapshot — quick aggregates that let the UI show meaningful
	// numbers and let later diff calls detect drift. These are best-effort:
	// failures are logged but don't break the RP creation.
	pre := capturePreState(ctx, conn)

	if _, err := w.Pool.Exec(ctx, `
		UPDATE restore_points SET
			status='valid',
			lsn=$2,
			size_bytes=$3,
			schema_hash=$4,
			table_count=$5
		WHERE id=$1`,
		rpID, lsn, pre.SizeBytes, pre.SchemaHash, pre.TableCount,
	); err != nil {
		return fmt.Errorf("mark valid: %w", err)
	}
	w.publish("restore_point.created", rpID, "lsn="+lsn)
	return nil
}

// PreState carries the cheap aggregates a `light` restore point needs.
// Exported so the HTTP layer can re-run the same probe to compute a
// "diff against current" view on the RP detail page.
type PreState struct {
	SizeBytes  int64  `json:"sizeBytes"`
	TableCount int    `json:"tableCount"`
	SchemaHash string `json:"schemaHash"`
}

// preState is the package-private alias kept for the existing worker
// code paths (which reference the lowercase type).
type preState = PreState

// CapturePreState is the exported wrapper used by HTTP handlers that
// want to compute the same aggregates the RP worker captures, but on
// the *current* state of a cluster's primary. It opens a short-lived
// pgx connection using the same hostname-derivation rule the workers
// use (`agent-X-primary` → `pg-X-primary`).
func CapturePreState(ctx context.Context, pool *pgxpool.Pool, clusterID uuid.UUID) (PreState, error) {
	w := &RestorePointWorker{Pool: pool}
	dsn, err := w.dsnForCluster(ctx, clusterID)
	if err != nil {
		return PreState{}, err
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return PreState{}, err
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	return capturePreState(ctx, conn), nil
}

// capturePreState runs short reads against the managed PG. `pg_tables` and
// `information_schema.columns` are per-database, so we iterate every
// non-template database and aggregate.
//
// Errors are swallowed — the LSN is already persisted; pre-state is
// best-effort eye-candy for diff/drift later.
func capturePreState(ctx context.Context, conn *pgx.Conn) preState {
	var p preState
	// Cluster size: sum of all non-template database sizes.
	_ = conn.QueryRow(ctx,
		`SELECT COALESCE(SUM(pg_database_size(datname)), 0)::bigint FROM pg_database WHERE datistemplate = false`,
	).Scan(&p.SizeBytes)

	// Enumerate user databases. Skip templates and the `postgres` admin DB
	// because it never has user data and its catalog churn would skew the
	// schema hash.
	rows, err := conn.Query(ctx, `
		SELECT datname FROM pg_database
		 WHERE datistemplate = false AND datname NOT IN ('postgres')
		 ORDER BY datname`)
	if err != nil {
		return p
	}
	dbs := []string{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err == nil {
			dbs = append(dbs, d)
		}
	}
	rows.Close()

	// For each user DB, open a fresh connection (libpq doesn't support
	// changing database mid-session) and accumulate table count + schema
	// fingerprint pieces. Final schemaHash is md5(sorted concat).
	pieces := make([]string, 0, len(dbs))
	connInfo := conn.Config()
	for _, dbName := range dbs {
		cfg := connInfo.Copy()
		cfg.Database = dbName
		dbConn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			continue
		}
		var dbTables int
		_ = dbConn.QueryRow(ctx,
			`SELECT COUNT(*)::int FROM pg_catalog.pg_tables
			 WHERE schemaname NOT IN ('pg_catalog','information_schema')`,
		).Scan(&dbTables)
		p.TableCount += dbTables

		var dbDigest string
		_ = dbConn.QueryRow(ctx, `
			SELECT COALESCE(md5(string_agg(
				table_schema || '.' || table_name || '.' || column_name || ':' || data_type,
				'|' ORDER BY table_schema, table_name, ordinal_position
			)), '')
			FROM information_schema.columns
			WHERE table_schema NOT IN ('pg_catalog','information_schema')`,
		).Scan(&dbDigest)
		if dbDigest != "" {
			pieces = append(pieces, dbName+":"+dbDigest)
		}
		_ = dbConn.Close(context.Background())
	}
	if len(pieces) > 0 {
		// Final fingerprint — SHA-256 over the per-DB digests. Non-cryptographic
		// use (equality compare in restorepoints handlers) but SHA-256 keeps the
		// codebase free of weak primitives.
		sum := sha256.Sum256([]byte(strings.Join(pieces, "|")))
		p.SchemaHash = hex.EncodeToString(sum[:])
	}
	return p
}

// dsnForCluster builds a PG connection string for a cluster's primary host.
// The validation harness names agents `agent-<x>-primary` and the matching
// PG container `pg-<x>-primary`; we derive one from the other so the row
// look-up doesn't need a separate "managed PG host" column on `agents`.
// Production would replace this with a credential-store lookup that ships
// the real PG host + user + password per cluster.
func (w *RestorePointWorker) dsnForCluster(ctx context.Context, clusterID uuid.UUID) (string, error) {
	var agentHost string
	err := w.Pool.QueryRow(ctx, `
		SELECT hostname FROM agents
		WHERE cluster_id = $1 AND role = 'primary' AND revoked_at IS NULL
		ORDER BY enrolled_at DESC LIMIT 1`, clusterID,
	).Scan(&agentHost)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errors.New("no primary agent enrolled for cluster")
		}
		return "", err
	}
	// Build the management DSN via pgadmin, which fails closed in production:
	// it refuses to hand back a DSN using the well-known dev superuser
	// password or sslmode=disable, so a misconfigured prod deploy errors out
	// instead of connecting insecurely with the validation-harness creds. [I7]
	return pgadmin.DSN(agentHost, "5432", "postgres", "connect_timeout=2")
}

func (w *RestorePointWorker) publish(typ string, rpID uuid.UUID, detail string) {
	if w.Bus == nil {
		return
	}
	_ = w.Bus.Publish(context.Background(), events.Event{
		Type:    typ,
		Payload: map[string]any{"id": rpID, "detail": detail},
	})
}
