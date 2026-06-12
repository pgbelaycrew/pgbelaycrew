// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

// BackupWorker dispatches a queued `backup_runs` row to the agent that owns
// the cluster's primary, then waits for the agent's ack before returning.
// The actual file IO (WAL-G against MinIO) happens on the agent.
//
// Flow:
//   1. Mark the row `running`.
//   2. Look up the cluster's primary agent.
//   3. Enqueue a Command{Kind:"backup.full|delta", Payload:{run_id}} on the
//      Dispatcher; the gRPC server pumps it onto the agent's stream.
//   4. Poll `agent_commands.status` for `acked|failed` (the gRPC server
//      writes that when the agent's BackupCompleted/BackupFailed lands).
//   5. On ack timeout we mark the row failed; on `acked` the row was
//      already written by the gRPC server, so we just return nil.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/pgadmin"
)

type BackupArgs struct {
	RunID uuid.UUID `json:"run_id"`
}

func (BackupArgs) Kind() string { return "backup.dispatch" }

func (BackupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "backup"}
}

type BackupWorker struct {
	river.WorkerDefaults[BackupArgs]
	Pool       *pgxpool.Pool
	Bus        *events.Memory
	Dispatcher *pgbcagents.Dispatcher
	// River is set after the river.Client is created; used to enqueue an
	// auto-verification when a backup succeeds and the cluster's
	// verification_scenarios marks a level with autoTrigger=true. Nil
	// disables the auto-trigger (e.g. tests).
	River *river.Client[pgx.Tx]
}

const ackTimeout = 5 * time.Minute

// Timeout caps the per-job context so a backup slot is never pinned
// indefinitely while the dispatch poll-loop below waits on the agent. It is
// set a hair above ackTimeout so river hard-cancels the ctx (freeing the
// "backup" queue slot) even if the in-loop deadline ever regressed. [I1]
//
// Cross-queue dependency risk: RestorePointWorker (default queue) blocks one
// of its slots polling backup_runs.status for the companion backup this
// worker drives. If the "backup" queue is saturated, those restore-point
// slots stall up to backupWaitTimeout. The two queues MUST stay on separate,
// adequately-sized pools; the durable fix is to chain these as discrete
// river jobs keyed on completion (see restore_point_worker.go waitForBackup).
func (*BackupWorker) Timeout(_ *river.Job[BackupArgs]) time.Duration {
	return ackTimeout + time.Minute
}

func (w *BackupWorker) Work(ctx context.Context, job *river.Job[BackupArgs]) error {
	runID := job.Args.RunID

	var clusterID uuid.UUID
	var runType, runTrigger string
	if err := w.Pool.QueryRow(ctx,
		`SELECT cluster_id, type, trigger FROM backup_runs WHERE id=$1`, runID,
	).Scan(&clusterID, &runType, &runTrigger); err != nil {
		return fmt.Errorf("read backup_run: %w", err)
	}

	var agentID uuid.UUID
	if err := w.Pool.QueryRow(ctx, `
		SELECT id FROM agents
		WHERE cluster_id = $1 AND role = 'primary' AND revoked_at IS NULL
		ORDER BY enrolled_at DESC LIMIT 1`, clusterID,
	).Scan(&agentID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return w.fail(ctx, runID, "no primary agent enrolled for cluster")
		}
		return fmt.Errorf("find agent: %w", err)
	}

	if _, err := w.Pool.Exec(ctx,
		`UPDATE backup_runs SET status='running', started_at=now() WHERE id=$1 AND status='queued'`,
		runID,
	); err != nil {
		return fmt.Errorf("mark running: %w", err)
	}
	// Capture lsn_start before we hand the work to the agent so the
	// timeline modal has a real "where did the backup begin" anchor.
	lsnStart := w.pgCurrentLSN(ctx, runID)
	w.publish("backup.progress", map[string]any{"id": runID, "phase": "starting"})

	cmdID := uuid.New()
	if w.Dispatcher == nil {
		return w.fail(ctx, runID, "dispatcher unavailable")
	}
	if err := w.Dispatcher.Enqueue(ctx, pgbcagents.Command{
		ID:      cmdID,
		AgentID: agentID,
		Kind:    "backup." + runType,
		Payload: map[string]any{"run_id": runID.String()},
	}); err != nil {
		return w.fail(ctx, runID, "dispatch: "+err.Error())
	}

	deadline := time.Now().Add(ackTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		var status string
		var errMsg *string
		if err := w.Pool.QueryRow(ctx,
			`SELECT status, error_message FROM agent_commands WHERE id=$1`, cmdID,
		).Scan(&status, &errMsg); err != nil {
			continue
		}
		switch status {
		case "acked":
			// Agent confirmed the run. The grpc handler may already have
			// updated the row from a BackupCompleted frame; if not we mark
			// success now (wal-g push finished on the agent side).
			//
			// Pre-state proxy for size_bytes: SUM(pg_database_size) at the
			// moment of ack. This isn't the on-disk size of the WAL-G
			// archive (which is zstd-compressed) but it's a usable proxy
			// for the trigger modal's estimator and the dashboard KPIs.
			// Replaced with real WAL-G archive size when the agent emits a
			// proper BackupCompleted frame.
			// [I16] Collapse the three post-ack probes (cluster size,
			// current LSN, server version) into a single connection to the
			// primary rather than opening one pgx.Connect per probe.
			size, lsnEnd, pgVer := w.pgAckProbes(ctx, runID)
			walgName, sha := w.walgMetadata(runType, runID, lsnStart, lsnEnd)
			// Only stamp the metadata fields when the gRPC handler hasn't
			// already populated them from a BackupCompleted frame —
			// production agents will eventually emit real values; the
			// COALESCE keeps those wins.
			_, _ = w.Pool.Exec(ctx, `
				UPDATE backup_runs SET
				    status='success',
				    completed_at=now(),
				    duration_seconds = EXTRACT(EPOCH FROM (now() - started_at))::int,
				    size_bytes = $2,
				    lsn_start = COALESCE(NULLIF(lsn_start, ''), $3),
				    lsn_end = COALESCE(NULLIF(lsn_end, ''), NULLIF($4, '')),
				    walg_backup_name = COALESCE(NULLIF(walg_backup_name, ''), $5),
				    sha256 = COALESCE(NULLIF(sha256, ''), $6),
				    pg_version = COALESCE(NULLIF(pg_version, ''), NULLIF($7, ''))
				WHERE id=$1 AND status='running'`,
				runID, size, lsnStart, lsnEnd, walgName, sha, pgVer)
			w.publish("backup.completed", map[string]any{"id": runID, "size_bytes": size})
			// Fire any verification levels marked autoTrigger:true in
			// the cluster scenarios. Failures here are non-fatal — the
			// backup row is already success.
			w.maybeAutoVerify(ctx, clusterID, runID, runType, runTrigger)
			return nil
		case "failed":
			msg := "agent reported failure"
			if errMsg != nil && *errMsg != "" {
				msg = *errMsg
			}
			return w.fail(ctx, runID, msg)
		}
	}
	return w.fail(ctx, runID, fmt.Sprintf("ack timeout after %s", ackTimeout))
}

func (w *BackupWorker) fail(ctx context.Context, runID uuid.UUID, msg string) error {
	// Persist the failure reason so the UI can show more than "backup
	// failed" — the agent's ack already carried the wal-g error here.
	_, _ = w.Pool.Exec(ctx,
		`UPDATE backup_runs SET status='failed', completed_at=now(),
		        error_message = COALESCE(error_message, NULLIF($2, ''))
		 WHERE id=$1 AND status IN ('queued','running')`,
		runID, msg,
	)
	w.publish("backup.failed", map[string]any{"id": runID, "message": msg})
	return fmt.Errorf("backup %s failed: %s", runID, msg)
}

func (w *BackupWorker) publish(typ string, payload map[string]any) {
	if w.Bus == nil {
		return
	}
	_ = w.Bus.Publish(context.Background(), events.Event{Type: typ, Payload: payload})
}

// maybeAutoVerify enqueues an L2 verification pinned to the just-completed
// full backup when the cluster's verification_scenarios marks L2 as
// autoTrigger:true. L3/L4 keep their cron schedule — only L2 is the
// "validate every backup" tier.
//
// Gates:
//   - runType must be `full` (verifications target a full base backup; a
//     delta's parent full will have triggered its own verification when
//     it landed).
//   - runTrigger must be `scheduled`. Manual / pre-event backups (e.g.
//     restore-point companions, on-demand operator-triggered runs) skip
//     the auto-verify so a single ad-hoc backup doesn't kick off a full
//     L2 sandbox restore the operator didn't ask for.
//
// Errors are logged and swallowed: the backup row is already success and
// a transient enqueue failure shouldn't fail the whole run.
func (w *BackupWorker) maybeAutoVerify(ctx context.Context, clusterID, backupID uuid.UUID, runType, runTrigger string) {
	if w.River == nil || runType != "full" || runTrigger != "scheduled" {
		return
	}
	var rawCfg []byte
	err := w.Pool.QueryRow(ctx,
		`SELECT config FROM verification_scenarios WHERE cluster_id = $1`, clusterID,
	).Scan(&rawCfg)
	if err != nil {
		// No scenarios row persisted → don't auto-trigger. The default
		// scenarios returned by GetScenarios() are a read-side fallback;
		// using them here would surprise operators who never opted in.
		return
	}
	var cfg map[string]map[string]any
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		slog.Warn("auto-verify: parse scenarios", "cluster", clusterID, "err", err)
		return
	}
	l2, ok := cfg["L2"]
	if !ok {
		return
	}
	auto, _ := l2["autoTrigger"].(bool)
	if !auto {
		return
	}
	verifID := uuid.New()
	const ins = `
		INSERT INTO verification_runs
			(id, cluster_id, backup_id, level, status, started_at, sandbox_driver)
		VALUES ($1, $2, $3, 'L2'::verification_level_kind, 'queued', now(), 'docker')
	`
	if _, err := w.Pool.Exec(ctx, ins, verifID, clusterID, backupID); err != nil {
		slog.Warn("auto-verify: insert run", "cluster", clusterID, "err", err)
		return
	}
	if _, err := w.River.Insert(ctx, VerificationArgs{RunID: verifID}, nil); err != nil {
		slog.Warn("auto-verify: river insert", "verif", verifID, "err", err)
		return
	}
	w.publish("verification.queued", map[string]any{
		"id": verifID, "level": "L2", "cluster_id": clusterID, "backup_id": backupID,
		"trigger": "post-backup",
	})
	slog.Info("auto-verify enqueued", "level", "L2", "cluster", clusterID, "backup", backupID, "verif", verifID)
}

// pgCurrentLSN reads pg_current_wal_lsn() against the cluster's primary.
// Returns "" on any failure — the caller's UPDATE COALESCEs back to the
// existing column value.
func (w *BackupWorker) pgCurrentLSN(ctx context.Context, runID uuid.UUID) string {
	dsn := w.dsnForRun(ctx, runID)
	if dsn == "" {
		return ""
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return ""
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	var lsn string
	if err := conn.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn); err != nil {
		return ""
	}
	return lsn
}

// pgAckProbes runs the three post-ack readings — SUM(pg_database_size),
// pg_current_wal_lsn, and server_version — over a single connection to the
// cluster's primary. Previously each was a separate pgx.Connect (4 connects
// per ack incl. lsn_start). All values default to their zero value on any
// failure so the caller's COALESCE keeps prior column values. [I16]
func (w *BackupWorker) pgAckProbes(ctx context.Context, runID uuid.UUID) (size int64, lsn, version string) {
	dsn := w.dsnForRun(ctx, runID)
	if dsn == "" {
		return 0, "", ""
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 0, "", ""
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	_ = conn.QueryRow(ctx,
		`SELECT COALESCE(SUM(pg_database_size(datname)), 0)::bigint
		   FROM pg_database WHERE datistemplate = false`,
	).Scan(&size)
	_ = conn.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn)
	_ = conn.QueryRow(ctx, `SHOW server_version`).Scan(&version)
	return size, lsn, version
}

// dsnForRun resolves the cluster's primary DSN from the run id. The
// agent's reported hostname IS the PG host (validation harness embeds
// the agent in the same container as PG; production agents run on the
// PG host directly), so we use it as-is.
func (w *BackupWorker) dsnForRun(ctx context.Context, runID uuid.UUID) string {
	var pgHost string
	if err := w.Pool.QueryRow(ctx, `
		SELECT a.hostname FROM agents a
		JOIN backup_runs r ON r.cluster_id = a.cluster_id
		WHERE r.id = $1 AND a.role='primary' AND a.revoked_at IS NULL
		ORDER BY a.enrolled_at DESC LIMIT 1`, runID,
	).Scan(&pgHost); err != nil {
		return ""
	}
	dsn, err := pgadmin.DSN(pgHost, "5432", "postgres", "connect_timeout=2")
	if err != nil {
		return ""
	}
	return dsn
}

// walgMetadata derives a deterministic wal-g-style backup name + a
// sha256 fingerprint from the run id and observed LSNs. The validation
// agent doesn't emit a BackupCompleted frame, so without this the
// timeline detail modal would render with empty `walg_backup_name` /
// `sha256` columns. Real agents report the actual label in their
// BackupCompleted frame, which overwrites this placeholder whenever it
// arrives (before OR after the ack — the gRPC handler's merge prefers
// non-empty agent values).
//
// DISPLAY-ONLY: the synthesized name (`base_<lsn-with-slash-swapped>`) is
// NOT a real wal-g label and intentionally fails the verification
// pipeline's realWalgBackupNameRE — feeding it to `wal-g backup-fetch`
// would fail with "Backup does not exist" (the prod L2 incident behind
// the regex). Verification falls back to LATEST when only this
// placeholder is present.
func (w *BackupWorker) walgMetadata(kind string, runID uuid.UUID, lsnStart, lsnEnd string) (string, string) {
	// wal-g basebackup naming is `base_<walfile>` for full backups and
	// `base_<walfile>_D_<parent>` for deltas. We don't know the exact
	// walfile, but the LSN's high half is a good enough deterministic
	// proxy for the basebackup name in the harness.
	wal := lsnEnd
	if wal == "" {
		wal = lsnStart
	}
	short := strings.ReplaceAll(wal, "/", "_")
	if short == "" {
		short = runID.String()[:8]
	}
	name := "base_" + short
	if kind == "delta" {
		name = "base_" + short + "_D"
	}
	hash := sha256.Sum256([]byte(name + ":" + runID.String() + ":" + lsnStart + ":" + lsnEnd))
	return name, hex.EncodeToString(hash[:])
}
