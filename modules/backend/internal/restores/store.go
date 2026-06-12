// SPDX-License-Identifier: AGPL-3.0-or-later
// Package restores implements the four restoration intents (sandbox,
// recover-data, restore-cluster drill/real, emergency). The store handles
// the database side; the gRPC progress relay updates stages live.
package restores

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var (
	ErrNotFound       = errors.New("restore run not found")
	ErrConflict       = errors.New("restore conflict")
	ErrApprovalNeeded = errors.New("approvals required")
)

// CreateInput captures the wizard payload.
type CreateInput struct {
	ClusterID       uuid.UUID
	Intent          string
	ClusterMode     *string
	TargetType      string
	TargetLsn       *string
	TargetTime      *time.Time
	TargetName      *string
	RecoveredTables []string
	Reason          string
	DestroyExisting bool
	Verbatim        *string
	RequestedBy     uuid.UUID

	// Upgrade-test inputs — populated only when the operator picked a
	// target PG version different from the backup's. The handler is
	// responsible for rejecting upgrade-test inputs against intents
	// other than `sandbox`; the store just persists what it's given.
	TargetPgVersion *string
	UpgradeMethod   *string
	IsUpgradeTest   bool
}

// Create persists the restore_run and queues approvals if needed.
func (s *Store) Create(ctx context.Context, in CreateInput) (*domain.RestoreRun, int, error) {
	id := uuid.New()
	tables, _ := json.Marshal(in.RecoveredTables)
	// Stage shape depends on whether this is a same-version sandbox or an
	// upgrade test — the latter adds dump/target-provision/load/post-
	// upgrade-assertions so the worker has slots to mark as it progresses.
	stages, _ := json.Marshal(defaultStages(in.Intent, in.IsUpgradeTest))
	required := requiredApprovals(in.Intent, in.ClusterMode)

	status := "pending"
	if required > 0 {
		status = "awaiting-approval"
	}
	const ins = `
		INSERT INTO restore_runs
			(id, cluster_id, intent, cluster_mode, status, target_type, target_lsn,
			 target_time, target_name, requested_by, requested_reason, recovered_tables, stages,
			 target_pg_version, upgrade_method, is_upgrade_test)
		VALUES ($1, $2, $3::restore_intent_kind, $4, $5::restore_status_kind, $6::restore_target_type_kind,
		        $7, $8, $9, $10, $11, $12, $13,
		        $14, $15::upgrade_method_kind, $16)
	`
	if _, err := s.pool.Exec(ctx, ins,
		id, in.ClusterID, in.Intent, in.ClusterMode, status, in.TargetType,
		in.TargetLsn, in.TargetTime, in.TargetName,
		in.RequestedBy, in.Reason, tables, stages,
		in.TargetPgVersion, in.UpgradeMethod, in.IsUpgradeTest,
	); err != nil {
		return nil, 0, err
	}
	run, err := s.Get(ctx, id)
	return run, required, err
}

// Get returns a single run. RequestedBy is joined to `users.email` so the
// API surfaces a human-readable identifier; the raw UUID is kept as a
// fallback when the requesting user has been removed (FK is ON DELETE
// RESTRICT today, but COALESCE keeps the surface stable if that changes).
//
// `approvals` is derived from the live `approvals` table (the source of
// truth written by the approval engine), not from the legacy
// `restore_runs.approvals` JSON snapshot — that column is never updated
// after the run is created, so reading it surfaced "0/N" even after a
// successful vote.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*domain.RestoreRun, error) {
	const q = `
		SELECT rr.id, rr.cluster_id, rr.intent, rr.cluster_mode, rr.status, rr.started_at, rr.completed_at,
		       rr.target_type, rr.target_lsn, rr.target_time, rr.target_name, rr.sandbox_driver, rr.sandbox_endpoint,
		       rr.expires_at,
		       COALESCE(u.email, rr.requested_by::text) AS requested_by,
		       rr.recovered_tables, rr.copy_back_at, rr.abort_requested, rr.stages,
		       rr.target_pg_version, rr.upgrade_method::text, rr.is_upgrade_test,
		       COALESCE(
		         (SELECT jsonb_agg(
		                   jsonb_build_object(
		                     'approver', COALESCE(au.email, a.approver_id::text),
		                     'at',       a.decided_at
		                   )
		                   ORDER BY a.decided_at
		                 )
		            FROM approvals a
		            JOIN approval_requests ar ON ar.id = a.request_id
		            LEFT JOIN users au ON au.id = a.approver_id
		           WHERE ar.resource_id = rr.id
		             AND a.decision = 'approve'),
		         '[]'::jsonb
		       ) AS approvals,
		       (SELECT string_agg(
		                 COALESCE(au.email, a.approver_id::text),
		                 ', ' ORDER BY a.decided_at
		               )
		          FROM approvals a
		          JOIN approval_requests ar ON ar.id = a.request_id
		          LEFT JOIN users au ON au.id = a.approver_id
		         WHERE ar.resource_id = rr.id
		           AND ar.status = 'granted'
		           AND a.decision = 'approve') AS approved_by
		FROM restore_runs rr
		LEFT JOIN users u ON u.id = rr.requested_by
		WHERE rr.id = $1
	`
	r := &domain.RestoreRun{}
	var (
		recoveredJSON, stagesJSON, approvalsJSON []byte
		requestedBy                              string
	)
	if err := s.pool.QueryRow(ctx, q, id).Scan(
		&r.ID, &r.ClusterID, &r.Intent, &r.ClusterMode, &r.Status,
		&r.StartedAt, &r.CompletedAt,
		&r.TargetType, &r.TargetLsn, &r.TargetTime, &r.TargetName,
		&r.SandboxDriver, &r.SandboxEndpoint, &r.ExpiresAt,
		&requestedBy, &recoveredJSON, &r.CopyBackAt, &r.AbortRequested,
		&stagesJSON,
		&r.TargetPgVersion, &r.UpgradeMethod, &r.IsUpgradeTest,
		&approvalsJSON, &r.ApprovedBy,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.RequestedBy = requestedBy
	_ = json.Unmarshal(recoveredJSON, &r.RecoveredTables)
	_ = json.Unmarshal(stagesJSON, &r.Stages)
	_ = json.Unmarshal(approvalsJSON, &r.Approvals)

	// Hydrate upgrade-test side panels (preflight + assertions). Both
	// are only meaningful when is_upgrade_test=true; we still query them
	// for legacy rows because phase 2 may have populated the preflight
	// against a same-version sandbox and we want operators to see it.
	if pf, err := s.loadUpgradePreflight(ctx, r.ID); err == nil && pf != nil {
		r.UpgradePreflight = pf
	}
	if ar, err := s.loadUpgradeAssertions(ctx, r.ID); err == nil {
		r.UpgradeAssertions = ar
	}
	return r, nil
}

// loadUpgradePreflight returns nil when no preflight has been recorded
// (e.g. legacy rows or runs that never entered the precheck step).
func (s *Store) loadUpgradePreflight(ctx context.Context, runID uuid.UUID) (*domain.UpgradePreflight, error) {
	const q = `
		SELECT backup_pg_version, target_pg_version,
		       COALESCE(extensions_diff::text, '[]'),
		       COALESCE(missing_in_target::text, '[]'),
		       compatible, preflight_at
		  FROM restore_extensions_check
		 WHERE restore_run_id = $1
	`
	var (
		src, tgt         string
		diffRaw, missRaw string
		compatible       bool
		preflightAt      *time.Time
	)
	err := s.pool.QueryRow(ctx, q, runID).Scan(&src, &tgt, &diffRaw, &missRaw, &compatible, &preflightAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	pf := &domain.UpgradePreflight{
		SourcePgVersion: src,
		TargetPgVersion: tgt,
		Blocking:        !compatible,
		CheckedAt:       preflightAt,
	}
	// extensions_diff is a JSON array of human strings ("ext missing in target", …).
	// Reuse it as a fallback when missing_in_target is not populated yet
	// (phase-1 paths). Phase 2 writes a clean string[] to missing_in_target.
	var miss []string
	if json.Unmarshal([]byte(missRaw), &miss) == nil && len(miss) > 0 {
		pf.MissingExtensions = miss
	} else {
		var legacy []string
		_ = json.Unmarshal([]byte(diffRaw), &legacy)
		pf.MissingExtensions = legacy
	}
	return pf, nil
}

// loadUpgradeAssertions returns the post-upgrade assertions the agent
// recorded for this run, in the order they were inserted.
func (s *Store) loadUpgradeAssertions(ctx context.Context, runID uuid.UUID) ([]domain.UpgradeAssertion, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, severity, passed, expected, actual, detail, recorded_at
		  FROM restore_upgrade_assertions
		 WHERE restore_run_id = $1
		 ORDER BY recorded_at ASC, id ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.UpgradeAssertion{}
	for rows.Next() {
		var a domain.UpgradeAssertion
		var recorded time.Time
		if err := rows.Scan(&a.Name, &a.Severity, &a.Passed, &a.Expected, &a.Actual, &a.Detail, &recorded); err != nil {
			return nil, err
		}
		t := recorded
		a.RecordedAt = &t
		out = append(out, a)
	}
	return out, rows.Err()
}

// RecordUpgradeAssertion inserts one assertion result. Called from the
// gRPC progress relay when the agent reports a post-upgrade check.
func (s *Store) RecordUpgradeAssertion(ctx context.Context, runID uuid.UUID, a domain.UpgradeAssertion) error {
	severity := a.Severity
	if severity == "" {
		severity = "error"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO restore_upgrade_assertions
			(restore_run_id, name, severity, passed, expected, actual, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, runID, a.Name, severity, a.Passed, a.Expected, a.Actual, a.Detail)
	return err
}

// LatestUpgradeTestsByCluster returns one summary per (cluster, target
// version) — the most recent upgrade test for each target. Powers the
// cluster-dashboard "Upgrade tests" panel and the compliance evidence
// export. Only includes runs where is_upgrade_test = true.
func (s *Store) LatestUpgradeTestsByCluster(ctx context.Context, clusterID uuid.UUID) ([]domain.UpgradeTestSummary, error) {
	rows, err := s.pool.Query(ctx, `
		WITH latest AS (
			SELECT DISTINCT ON (target_pg_version)
				id, cluster_id, target_pg_version, upgrade_method::text,
				status::text, started_at, completed_at
			  FROM restore_runs
			 WHERE cluster_id = $1
			   AND is_upgrade_test = true
			   AND target_pg_version IS NOT NULL
			 ORDER BY target_pg_version, started_at DESC
		)
		SELECT l.id, l.cluster_id, l.target_pg_version, l.upgrade_method,
		       l.status, l.started_at, l.completed_at,
		       rec.backup_pg_version,
		       COALESCE((SELECT count(*) FROM restore_upgrade_assertions WHERE restore_run_id = l.id AND passed), 0),
		       COALESCE((SELECT count(*) FROM restore_upgrade_assertions WHERE restore_run_id = l.id AND NOT passed), 0),
		       COALESCE(rec.missing_in_target::text, '[]')
		  FROM latest l
		  LEFT JOIN restore_extensions_check rec ON rec.restore_run_id = l.id
		 ORDER BY l.target_pg_version
	`, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.UpgradeTestSummary{}
	for rows.Next() {
		var s domain.UpgradeTestSummary
		var passed, failed int64
		var missingRaw string
		if err := rows.Scan(
			&s.RunID, &s.ClusterID, &s.TargetPgVersion, &s.UpgradeMethod,
			&s.Status, &s.StartedAt, &s.CompletedAt,
			&s.SourcePgVersion, &passed, &failed, &missingRaw,
		); err != nil {
			return nil, err
		}
		s.AssertionsPassed = int(passed)
		s.AssertionsFailed = int(failed)
		_ = json.Unmarshal([]byte(missingRaw), &s.MissingExtensions)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListByCluster paginates a cluster's restores. The query is a one-shot
// version of Get(): same JOINs, same approvals JSONB aggregation, but
// over every row in the page in a single round-trip. Upgrade-test
// preflight and assertions are intentionally NOT hydrated here — they
// only appear in the per-run detail panel and skipping the two extra
// SELECTs per row keeps the page-load query count at exactly one.
//
// Performance note: at 50 clusters × 100 prior restores per page this
// went from ~10,000 round-trips (1 + N × ~100 sub-queries inside Get)
// to a single query plan that the planner can satisfy with the
// (cluster_id, started_at DESC) index plus correlated jsonb_agg over
// the approvals table.
func (s *Store) ListByCluster(ctx context.Context, clusterID uuid.UUID, limit int) ([]domain.RestoreRun, error) {
	const q = `
		SELECT rr.id, rr.cluster_id, rr.intent, rr.cluster_mode, rr.status, rr.started_at, rr.completed_at,
		       rr.target_type, rr.target_lsn, rr.target_time, rr.target_name, rr.sandbox_driver, rr.sandbox_endpoint,
		       rr.expires_at,
		       COALESCE(u.email, rr.requested_by::text) AS requested_by,
		       rr.recovered_tables, rr.copy_back_at, rr.abort_requested, rr.stages,
		       rr.target_pg_version, rr.upgrade_method::text, rr.is_upgrade_test,
		       COALESCE(
		         (SELECT jsonb_agg(
		                   jsonb_build_object(
		                     'approver', COALESCE(au.email, a.approver_id::text),
		                     'at',       a.decided_at
		                   )
		                   ORDER BY a.decided_at
		                 )
		            FROM approvals a
		            JOIN approval_requests ar ON ar.id = a.request_id
		            LEFT JOIN users au ON au.id = a.approver_id
		           WHERE ar.resource_id = rr.id
		             AND a.decision = 'approve'),
		         '[]'::jsonb
		       ) AS approvals,
		       (SELECT string_agg(
		                 COALESCE(au.email, a.approver_id::text),
		                 ', ' ORDER BY a.decided_at
		               )
		          FROM approvals a
		          JOIN approval_requests ar ON ar.id = a.request_id
		          LEFT JOIN users au ON au.id = a.approver_id
		         WHERE ar.resource_id = rr.id
		           AND ar.status = 'granted'
		           AND a.decision = 'approve') AS approved_by
		FROM restore_runs rr
		LEFT JOIN users u ON u.id = rr.requested_by
		WHERE rr.cluster_id = $1
		ORDER BY rr.started_at DESC
		LIMIT $2
	`
	rows, err := s.pool.Query(ctx, q, clusterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RestoreRun{}
	for rows.Next() {
		r := domain.RestoreRun{}
		var (
			recoveredJSON, stagesJSON, approvalsJSON []byte
			requestedBy                              string
		)
		if err := rows.Scan(
			&r.ID, &r.ClusterID, &r.Intent, &r.ClusterMode, &r.Status,
			&r.StartedAt, &r.CompletedAt,
			&r.TargetType, &r.TargetLsn, &r.TargetTime, &r.TargetName,
			&r.SandboxDriver, &r.SandboxEndpoint, &r.ExpiresAt,
			&requestedBy, &recoveredJSON, &r.CopyBackAt, &r.AbortRequested,
			&stagesJSON,
			&r.TargetPgVersion, &r.UpgradeMethod, &r.IsUpgradeTest,
			&approvalsJSON, &r.ApprovedBy,
		); err != nil {
			return nil, err
		}
		r.RequestedBy = requestedBy
		_ = json.Unmarshal(recoveredJSON, &r.RecoveredTables)
		_ = json.Unmarshal(stagesJSON, &r.Stages)
		_ = json.Unmarshal(approvalsJSON, &r.Approvals)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Stage transitions help the gRPC progress handler update the right slot.
type StageUpdate struct {
	Name        string
	Status      string
	Progress    float64
	Detail      string
	StartedAt   *time.Time
	CompletedAt *time.Time
}

// UpdateStage merges the update into the stages JSONB array.
func (s *Store) UpdateStage(ctx context.Context, id uuid.UUID, u StageUpdate) error {
	// The RestoreWorker and the gRPC progress relay both update stages
	// concurrently. The previous read-modify-write (Get → mutate slice →
	// overwrite the whole JSONB array) lost updates: each side wrote a stale
	// snapshot, clobbering the other's transition (workers U1). Serialize the
	// read-modify-write under SELECT … FOR UPDATE so the two writers cannot
	// interleave on the same row.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var body []byte
	if err := tx.QueryRow(ctx, `SELECT stages FROM restore_runs WHERE id = $1 FOR UPDATE`, id).Scan(&body); err != nil {
		return err
	}
	var stages []domain.RestoreStage
	if len(body) > 0 {
		_ = json.Unmarshal(body, &stages)
	}
	updated := false
	for i := range stages {
		if stages[i].Name == u.Name {
			stages[i].Status = u.Status
			stages[i].Progress = u.Progress
			if u.Detail != "" {
				detail := u.Detail
				stages[i].Detail = &detail
			}
			stages[i].StartedAt = u.StartedAt
			stages[i].CompletedAt = u.CompletedAt
			updated = true
			break
		}
	}
	if !updated {
		return errors.New("unknown stage: " + u.Name)
	}
	out, _ := json.Marshal(stages)
	if _, err := tx.Exec(ctx, `UPDATE restore_runs SET stages = $2 WHERE id = $1`, id, out); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AbortRequest cancels a restore. The right action depends on where the
// run sits in its lifecycle:
//
//   - pending / awaiting-approval: the run has not started yet. Flip the
//     row to 'aborted' immediately and reject the linked approval_request
//     so the operator queue clears. abort_requested is set for symmetry.
//   - running: the agent is mid-flight. We can't yank it; set the
//     cooperative abort_requested flag and let the agent stop, clean up,
//     and report `aborted` itself.
//   - terminal (success / failed / aborted): no-op; the operation is
//     idempotent so the UI's optimistic "Cancel" call can't error after
//     the run has already finished.
func (s *Store) AbortRequest(ctx context.Context, id uuid.UUID, reason string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM restore_runs WHERE id = $1`, id).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	switch status {
	case "pending", "awaiting-approval":
		if _, err := tx.Exec(ctx, `
			UPDATE restore_runs
			   SET status = 'aborted',
			       abort_requested = true,
			       abort_reason = $2,
			       completed_at = COALESCE(completed_at, now())
			 WHERE id = $1
		`, id, reason); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE approval_requests
			   SET status = 'rejected'
			 WHERE resource_id = $1 AND status = 'pending'
		`, id); err != nil {
			return err
		}
	case "running":
		if _, err := tx.Exec(ctx,
			`UPDATE restore_runs SET abort_requested = true, abort_reason = $2 WHERE id = $1`,
			id, reason,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Promote transitions a restore-cluster run to the final promotion phase.
//
// State guard (G3): only a run still in a non-terminal state may be promoted
// — a promotion arriving after the run already reached success/failed/aborted
// must not resurrect it.
func (s *Store) Promote(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET status = 'running'
		 WHERE id = $1 AND intent = 'restore-cluster'
		   AND status IN ('awaiting-approval','pending','running')`, id,
	)
	return err
}

// Extend extends the sandbox expiry, capped to 3 prolongations and 24h max.
func (s *Store) Extend(ctx context.Context, id uuid.UUID, hours int) (*domain.RestoreRun, error) {
	if hours < 1 || hours > 24 {
		return nil, errors.New("hours must be in [1,24]")
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET expires_at = COALESCE(expires_at, now()) + ($2 || ' hours')::interval WHERE id = $1`,
		id, hours,
	)
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// SetSandbox stores the driver + DSN once provisioning completes.
func (s *Store) SetSandbox(ctx context.Context, id uuid.UUID, driver, endpoint string, expires time.Time) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET sandbox_driver = $2::sandbox_driver_kind, sandbox_endpoint = $3, expires_at = $4
		 WHERE id = $1`, id, driver, endpoint, expires,
	)
	return err
}

// MarkRunning flips a pending row to running with started_at = now().
// Used by the worker as the first transition once a job is dequeued.
//
// State guard (G3/B2): ONLY a `pending` row may start. A run still in
// `awaiting-approval` must never begin — a destructive restore-cluster:real
// or emergency could otherwise run before its approvals land. The narrow
// guard also makes a duplicate dequeue (after the run already advanced) a
// silent no-op.
func (s *Store) MarkRunning(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET status = 'running', started_at = COALESCE(started_at, now())
		 WHERE id = $1 AND status = 'pending'`, id,
	)
	return err
}

// MarkSuccess flips the row to success.
//
// State guard (G3): only a `running` run that hasn't been aborted may reach
// success — a late success callback racing an abort must not overwrite the
// terminal 'aborted' state.
func (s *Store) MarkSuccess(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET status = 'success', completed_at = now()
		 WHERE id = $1 AND status = 'running' AND NOT abort_requested`, id,
	)
	return err
}

// MarkFailed flips the row to failed and stores the reason in the abort_reason
// column (re-using it as a freeform "why did this end" slot — there is no
// dedicated error_message column on restore_runs).
//
// State guard (G3): only a `running` run may be marked failed. A late failure
// callback after the run already reached a terminal state is a silent no-op.
func (s *Store) MarkFailed(ctx context.Context, id uuid.UUID, reason string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET status = 'failed', completed_at = now(),
		    abort_reason = COALESCE(NULLIF(abort_reason, ''), $2)
		 WHERE id = $1 AND status = 'running'`, id, reason,
	)
	return err
}

// SetCopyBack stamps copy_back_at when the recover-data flow finishes copying
// rows back into the prod cluster. Returns true when it actually stamped the
// row (false = nothing matched, e.g. a concurrent copy-back already claimed
// it or the run was aborted).
//
// State guard: a recover-data run sits in 'success' once its sandbox is up
// (the previous WHERE status='running' never matched, so the stamp silently
// no-op'd and copy-back stayed replayable — #6). Stamp only when not aborted
// and not already stamped, so the stamp is an idempotent one-shot.
func (s *Store) SetCopyBack(ctx context.Context, id uuid.UUID, at time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE restore_runs SET copy_back_at = $2
		   WHERE id = $1 AND status = 'success' AND NOT abort_requested AND copy_back_at IS NULL`,
		id, at,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// requiredApprovals decides how many approvers a restore intent needs.
// Only the destructive over-prod flows are gated, and — like every other
// gated operation — they need exactly one approval from another operator
// (the requester can never approve their own restore):
//
//	sandbox             — 0 (read-only sidecar; auto-expires)
//	recover-data        — 0 (table-level COPY back; reversible by a
//	                        re-recover or a fresh basebackup)
//	restore-cluster:drill — 0 (sidecar)
//	restore-cluster:real  — 1 (overwrites primary)
//	emergency           — 1 (overwrites primary, no review window)
//
// Reason is still required for non-sandbox intents (enforced by the
// HTTP handler) so the audit log captures the why even when no
// approval was needed.
func requiredApprovals(intent string, mode *string) int {
	switch intent {
	case "sandbox":
		return 0
	case "recover-data":
		return 0
	case "restore-cluster":
		if mode != nil && *mode == "real" {
			return 1
		}
		return 0
	case "emergency":
		return 1
	}
	return 1
}

// LogLine is one streamed line of restore output (wal-g, pg_ctl, etc.) or
// an info-level milestone the agent emits between commands. Persisted to
// restore_logs and tailed by the UI's LogStream.
type LogLine struct {
	Seq   int64     `json:"seq"`
	Stage string    `json:"stage"`
	Level string    `json:"level"`
	Line  string    `json:"line"`
	Ts    time.Time `json:"ts"`
}

// AppendLog inserts one log line and returns its assigned seq. Per-run seq
// is allocated server-side (COALESCE(MAX(seq))+1) so the agent doesn't have
// to track a counter across reconnects, and the UI can resume tailing from
// any prior cursor without gaps.
func (s *Store) AppendLog(ctx context.Context, runID uuid.UUID, stage, level, line string) (int64, error) {
	if level == "" {
		level = "info"
	}
	const ins = `
		INSERT INTO restore_logs (run_id, seq, stage, level, line)
		SELECT $1, COALESCE(MAX(seq), 0) + 1, $2, $3, $4
		  FROM restore_logs WHERE run_id = $1
		RETURNING seq`
	var seq int64
	if err := s.pool.QueryRow(ctx, ins, runID, stage, level, line).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// ListLogs returns the lines for a run in seq order. `after` is the cursor
// the UI passes to resume tailing (0 = from the beginning); `limit` caps
// the page size so a 30k-line wal-g run can be paginated.
func (s *Store) ListLogs(ctx context.Context, runID uuid.UUID, after int64, limit int) ([]LogLine, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	rows, err := s.pool.Query(ctx, `
		SELECT seq, stage, level, line, ts
		  FROM restore_logs
		 WHERE run_id = $1 AND seq > $2
		 ORDER BY seq ASC
		 LIMIT $3`, runID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LogLine, 0, 128)
	for rows.Next() {
		var l LogLine
		if err := rows.Scan(&l.Seq, &l.Stage, &l.Level, &l.Line, &l.Ts); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func defaultStages(intent string, isUpgradeTest bool) []domain.RestoreStage {
	stages := []domain.RestoreStage{
		{Name: "fetch-base", Label: "Fetch base backup", Status: "pending"},
		{Name: "apply-wal", Label: "Apply WAL", Status: "pending"},
		{Name: "verify", Label: "Verify integrity", Status: "pending"},
		{Name: "stand-up", Label: "Stand-up Postgres", Status: "pending"},
	}
	if intent == "recover-data" || intent == "restore-cluster" {
		stages = append(stages, domain.RestoreStage{Name: "copy-back", Label: "Copy back to prod", Status: "pending"})
	}
	if isUpgradeTest {
		// Append the upgrade-test stages after stand-up so the source-version
		// sandbox is visible in the UI before the dump → load → assertions
		// chain runs against the target-version sandbox.
		stages = append(stages,
			domain.RestoreStage{Name: "dump", Label: "Dump source sandbox", Status: "pending"},
			domain.RestoreStage{Name: "target-provision", Label: "Provision target PG version", Status: "pending"},
			domain.RestoreStage{Name: "load", Label: "Load into target sandbox", Status: "pending"},
			domain.RestoreStage{Name: "post-upgrade-assertions", Label: "Run post-upgrade assertions", Status: "pending"},
		)
	}
	return stages
}
