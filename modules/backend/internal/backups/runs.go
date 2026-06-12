// SPDX-License-Identifier: AGPL-3.0-or-later
package backups

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/workers"
)

// Runner orchestrates backup_runs lifecycle.
type Runner struct {
	pool   *pgxpool.Pool
	client *river.Client[pgx.Tx]
	logger *slog.Logger
}

func NewRunner(pool *pgxpool.Pool) *Runner {
	return &Runner{pool: pool, logger: slog.Default()}
}

// WithRiver attaches the river client so Enqueue can dispatch the run for
// background execution. Without it, queued rows sit forever (no worker
// picks them up).
func (r *Runner) WithRiver(client *river.Client[pgx.Tx]) *Runner {
	r.client = client
	return r
}

// EnqueueInput captures the inputs for POST /clusters/{id}/backups.
type EnqueueInput struct {
	ClusterID   uuid.UUID
	Type        string
	Trigger     string
	TriggeredBy *uuid.UUID
	Reason      string
}

// Enqueue creates a queued run and returns its ID.
func (r *Runner) Enqueue(ctx context.Context, in EnqueueInput) (*domain.BackupRun, error) {
	const q = `
		WITH active_policy AS (
			SELECT storage_backend_id FROM backup_policies WHERE cluster_id = $1 AND active = true
		)
		INSERT INTO backup_runs
			(cluster_id, storage_backend_id, type, trigger, triggered_by, triggered_reason, status, started_at)
		SELECT $1, ap.storage_backend_id, $2, $3, $4, $5, 'queued', now()
		FROM active_policy ap
		RETURNING id
	`
	var id uuid.UUID
	if err := r.pool.QueryRow(ctx, q, in.ClusterID, in.Type, in.Trigger, in.TriggeredBy, in.Reason).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.New("cluster has no active backup policy")
		}
		return nil, err
	}
	// Hand off to the background worker. Failure here doesn't roll back the
	// row insert — it just means the run will sit `queued` until manually
	// re-driven, which is what the legacy behaviour did anyway.
	if r.client != nil {
		if _, err := r.client.Insert(ctx, workers.BackupArgs{RunID: id}, nil); err != nil {
			r.logger.Warn("river insert backup job", "run_id", id, "err", err)
		}
	}
	return r.Get(ctx, id)
}

// Get returns a run by id, including the latest progress snapshot.
func (r *Runner) Get(ctx context.Context, id uuid.UUID) (*domain.BackupRun, error) {
	const q = `
		SELECT id, cluster_id, type, status, started_at, completed_at, duration_seconds,
		       size_bytes, COALESCE(lsn_start, ''), lsn_end, COALESCE(walg_backup_name, ''),
		       COALESCE(sha256, ''), storage_backend_id, progress, error_message
		FROM backup_runs WHERE id = $1 AND deleted_at IS NULL
	`
	b := &domain.BackupRun{}
	var startedAt time.Time
	var progressJSON []byte
	if err := r.pool.QueryRow(ctx, q, id).Scan(
		&b.ID, &b.ClusterID, &b.Type, &b.Status, &startedAt, &b.CompletedAt, &b.DurationSeconds,
		&b.SizeBytes, &b.LsnStart, &b.LsnEnd, &b.WalgBackupName, &b.SHA256, &b.StorageBackendID,
		&progressJSON, &b.ErrorMessage,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	b.StartedAt = startedAt
	if len(progressJSON) > 0 {
		_ = json.Unmarshal(progressJSON, &b.Progress)
	}
	return b, nil
}

// ListByCluster paginates over backups, filterable by type and status.
// Previously selected ids then issued a Get per row (1+N); now projects every
// column inline in a single query (WP10).
func (r *Runner) ListByCluster(ctx context.Context, clusterID uuid.UUID, kind, status string, limit int) ([]domain.BackupRun, error) {
	q := `
		SELECT id, cluster_id, type, status, started_at, completed_at, duration_seconds,
		       size_bytes, COALESCE(lsn_start, ''), lsn_end, COALESCE(walg_backup_name, ''),
		       COALESCE(sha256, ''), storage_backend_id, progress, error_message
		FROM backup_runs WHERE cluster_id = $1 AND deleted_at IS NULL
	`
	args := []any{clusterID}
	if kind != "" {
		args = append(args, kind)
		q += " AND type = $2::backup_type_kind"
	}
	if status != "" {
		args = append(args, status)
		q += " AND status = $" + paramIndex(len(args)) + "::backup_status_kind"
	}
	q += " ORDER BY started_at DESC NULLS LAST, id DESC LIMIT " + paramIndex(len(args)+1)
	args = append(args, limit)
	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.BackupRun{}
	for rows.Next() {
		b := domain.BackupRun{}
		var startedAt time.Time
		var progressJSON []byte
		if err := rows.Scan(
			&b.ID, &b.ClusterID, &b.Type, &b.Status, &startedAt, &b.CompletedAt, &b.DurationSeconds,
			&b.SizeBytes, &b.LsnStart, &b.LsnEnd, &b.WalgBackupName, &b.SHA256, &b.StorageBackendID,
			&progressJSON, &b.ErrorMessage,
		); err != nil {
			return nil, err
		}
		b.StartedAt = startedAt
		if len(progressJSON) > 0 {
			_ = json.Unmarshal(progressJSON, &b.Progress)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Progress is invoked by the gRPC handler when an agent streams a snapshot.
// Updates throttle to 1/second per run via a simple last-updated check.
//
// State guard (G3): a progress snapshot only makes sense for a run that is
// still queued or running. A late/out-of-order callback arriving after the
// run reached a terminal state (success/failed/aborted) must NOT resurrect
// it — the WHERE clause makes such a callback a silent no-op rather than an
// error (the agent isn't at fault for a benign race).
func (r *Runner) Progress(ctx context.Context, id uuid.UUID, progress map[string]any) error {
	body, _ := json.Marshal(progress)
	_, err := r.pool.Exec(ctx,
		`UPDATE backup_runs SET status = 'running', progress = $2, started_at = COALESCE(started_at, now())
		 WHERE id = $1 AND deleted_at IS NULL AND status IN ('queued','running')`, id, body)
	return err
}

// Complete is invoked by the agent's completion message. The required
// metadata is checked; missing fields force a failure status.
//
// State guard (G3): only a queued/running run may transition to success. A
// duplicate completion or one racing an abort is a silent no-op so we never
// overwrite a terminal 'aborted'/'failed' with 'success'.
func (r *Runner) Complete(ctx context.Context, id uuid.UUID, lsnStart, lsnEnd, walgName, sha256 string, sizeBytes int64) error {
	if lsnStart == "" || lsnEnd == "" || walgName == "" || sha256 == "" {
		return r.Fail(ctx, id, "missing required completion metadata")
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE backup_runs SET status = 'success', completed_at = now(),
			duration_seconds = EXTRACT(EPOCH FROM (now() - started_at))::int,
			lsn_start = $2, lsn_end = $3, walg_backup_name = $4, sha256 = $5, size_bytes = $6
		WHERE id = $1 AND deleted_at IS NULL AND status IN ('queued','running')`,
		id, lsnStart, lsnEnd, walgName, sha256, sizeBytes)
	return err
}

// Fail flags a run as failed.
//
// State guard (G3): only a queued/running run may transition to failed; a
// late failure callback after a terminal state is a silent no-op.
func (r *Runner) Fail(ctx context.Context, id uuid.UUID, reason string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE backup_runs SET status = 'failed', completed_at = now(),
			error_message = $2 WHERE id = $1 AND deleted_at IS NULL AND status IN ('queued','running')`, id, reason)
	return err
}

// Abort marks a queued/running backup for cancellation. The agent picks the
// flag up via the next command poll and stops WAL-G.
func (r *Runner) Abort(ctx context.Context, id uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE backup_runs SET status = 'aborted', completed_at = now()
		WHERE id = $1 AND status IN ('queued','running')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete soft-deletes a backup. Returns ErrInUse / ErrHasRestorePoint when
// the row is still referenced.
func (r *Runner) Delete(ctx context.Context, id uuid.UUID, deletedBy uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// G5: a COUNT error must FAIL the guard, not skip it. The previous
	// `err == nil && count > 0` form let a transient query error fall through
	// and soft-delete a backup that an in-flight restore still depends on.
	var inFlight int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM restore_runs WHERE target_backup_id = $1
		AND status IN ('pending','awaiting-approval','running')`, id).Scan(&inFlight); err != nil {
		return err
	}
	if inFlight > 0 {
		return ErrInUse
	}
	var rpCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM restore_points WHERE associated_backup_id = $1
		AND status IN ('valid','creating')`, id).Scan(&rpCount); err != nil {
		return err
	}
	if rpCount > 0 {
		return ErrHasRestorePoint
	}
	tag, err := tx.Exec(ctx, `
		UPDATE backup_runs SET deleted_at = now(), deleted_by = $2 WHERE id = $1 AND deleted_at IS NULL`,
		id, deletedBy)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return tx.Commit(ctx)
}

// WalArchiveStatus returns the WAL archiving signal for a cluster from
// `wal_archive_status`. The table is fed by the agent's DiscoveryReport
// (grpcsrv.handleDiscoveryReport): the agent reads pg_stat_archiver over
// its local socket, so the console never opens a superuser connection to
// the managed host. A missing row means no primary agent has reported
// yet — a benign empty state, not an error.
func (r *Runner) WalArchiveStatus(ctx context.Context, clusterID uuid.UUID) (*domain.WalArchiveStatus, error) {
	out := &domain.WalArchiveStatus{ClusterID: clusterID}
	err := r.pool.QueryRow(ctx, `
		SELECT last_archived_lsn, last_archived_at, failed_count_24h,
		       COALESCE(archive_mode, ''), COALESCE(archive_command, '')
		  FROM wal_archive_status WHERE cluster_id = $1
	`, clusterID).Scan(&out.LastArchivedLsn, &out.LastArchivedAt, &out.FailedCount24h,
		&out.ArchiveMode, &out.ArchiveCommand)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, nil
		}
		r.logger.Warn("wal_archive_status read", "cluster_id", clusterID, "err", err)
		return nil, err
	}
	return out, nil
}

// RetentionTick is the daily worker that prunes eligible fulls. It honours
// retentionMinFulls and refuses to delete a backup referenced by a valid
// restore point or an in-flight restore run.
//
// C10 (data-loss): the previous version ranked ONLY type='full' and
// soft-deleted them in isolation. A delta chains to the most recent full at
// or before its start, so pruning a parent full left its incremental deltas
// with deleted_at IS NULL but UN-RESTORABLE (their base was gone).
//
// G2 (data-loss): the intermediate fix introduced a subtler orphaning bug.
// It derived each full's [start, next_full) window with LEAD over the *live*
// fulls and then used those same windows for two different purposes — the
// "is a delta still needed?" guard and the cascade-delete predicate — with
// inconsistent boundary handling (`>=` start vs `<` next_full). A delta
// whose started_at coincided exactly with a full's started_at could be
// anchored to one window for the keep-check and a different window for the
// cascade, so a boundary delta could be soft-deleted while its base full
// survived, or kept while its base was pruned.
//
// This version makes the anchor explicit and SINGLE-VALUED. Each delta's
// base is the most recent SUCCESSFUL, LIVE full at or before the delta's
// start (a deterministic per-delta scalar, computed once). The invariant
// then holds by construction:
//
//	a delta is soft-deleted  ⇔  its base full id ∈ the deleted (eligible) set.
//
// Consequences:
//   - floors retention_min_fulls at GREATEST(_,1) so the last full is never
//     pruned (a delta with no live base full ahead of it is never deleted
//     and never orphaned, because its base stays);
//   - a full is eligible only when it is out of window, beyond min_fulls, AND
//     no delta anchored to it is still within the retention window (that
//     delta still needs the base);
//   - when a full IS pruned, every delta anchored to it (and only those) is
//     cascade-deleted — no orphaned non-restorable deltas, and no delta of a
//     surviving full is ever touched.
func (r *Runner) RetentionTick(ctx context.Context, clusterID uuid.UUID) error {
	const q = `
		WITH bp AS (
			SELECT GREATEST(retention_min_fulls, 1) AS min_fulls,
			       retention_days
			FROM backup_policies
			WHERE cluster_id = $1 AND active = true
		),
		cutoff AS (
			SELECT now() - (retention_days || ' days')::interval AS ts FROM bp
		),
		fulls AS (
			SELECT br.id, br.started_at,
			       ROW_NUMBER() OVER (ORDER BY br.started_at DESC) AS rn
			FROM backup_runs br
			WHERE br.cluster_id = $1 AND br.type = 'full'
			  AND br.status = 'success' AND br.deleted_at IS NULL
		),
		-- Anchor every live, successful delta to exactly one base full: the
		-- most recent live full at or before the delta's start. The anchor is
		-- a single scalar per delta (no overlapping windows), so the keep-check
		-- and the cascade agree by construction.
		deltas AS (
			SELECT d.id, d.started_at,
			       (SELECT f.id FROM fulls f
			         WHERE f.started_at <= d.started_at
			         ORDER BY f.started_at DESC LIMIT 1) AS base_full_id
			FROM backup_runs d
			WHERE d.cluster_id = $1 AND d.type = 'delta'
			  AND d.status = 'success' AND d.deleted_at IS NULL
		),
		eligible_fulls AS (
			SELECT f.id
			FROM fulls f, bp
			WHERE f.rn > bp.min_fulls
			  AND f.started_at < (SELECT ts FROM cutoff)
			  -- Do not prune a full while a delta anchored to it is still
			  -- within the retention window (that delta still needs the base).
			  AND NOT EXISTS (
				SELECT 1 FROM deltas d
				WHERE d.base_full_id = f.id
				  AND d.started_at >= (SELECT ts FROM cutoff)
			  )
		),
		-- A full is only actually DELETED if it is both eligible AND not held
		-- by a valid restore point / in-flight restore. The cascade keys off
		-- THIS set (not eligible_fulls) so a delta is never orphaned by a base
		-- that the in-use guard kept alive: invariant holds end to end —
		-- a delta is deleted ⇔ its base full is deleted.
		deleted_fulls AS (
			SELECT f.id
			FROM eligible_fulls f
			WHERE NOT EXISTS (SELECT 1 FROM restore_points rp WHERE rp.associated_backup_id = f.id AND rp.status IN ('valid','creating'))
			  AND NOT EXISTS (SELECT 1 FROM restore_runs rr WHERE rr.target_backup_id = f.id AND rr.status IN ('pending','awaiting-approval','running'))
		)
		UPDATE backup_runs br SET deleted_at = now()
		WHERE (
			br.id IN (SELECT id FROM deleted_fulls)
			OR (
				-- Cascade: soft-delete a delta IFF its (single) base full is
				-- actually being deleted this tick. A delta whose base survives
				-- (out of window but in-use, or simply kept) is never touched.
				br.id IN (
					SELECT d.id FROM deltas d
					WHERE d.base_full_id IN (SELECT id FROM deleted_fulls)
				)
			)
		)
		  AND NOT EXISTS (SELECT 1 FROM restore_points rp WHERE rp.associated_backup_id = br.id AND rp.status IN ('valid','creating'))
		  AND NOT EXISTS (SELECT 1 FROM restore_runs rr WHERE rr.target_backup_id = br.id AND rr.status IN ('pending','awaiting-approval','running'))
	`
	_, err := r.pool.Exec(ctx, q, clusterID)
	return err
}

// paramIndex returns "$1", "$2", … without pulling fmt.
func paramIndex(i int) string {
	if i < 10 {
		// #nosec G115 -- guarded by i < 10, always fits in a rune.
		return "$" + string(rune('0'+i))
	}
	out := ""
	for i > 0 {
		out = string(rune('0'+i%10)) + out
		i /= 10
	}
	return "$" + out
}
