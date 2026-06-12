// SPDX-License-Identifier: AGPL-3.0-or-later
// Package verifications orchestrates L1/L2/L3/L4 runs: scheduling, sandbox
// provisioning (via internal/sandbox), assertion execution, RTO breakdown
// computation, and signed attestation emission.
package verifications

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

// Store wraps verification_runs / scenarios / assertions / attestations.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var ErrNotFound = errors.New("verification not found")

// EnqueueInput captures a manual verification request.
type EnqueueInput struct {
	ClusterID uuid.UUID
	BackupID  *uuid.UUID
	Level     string
}

// Enqueue creates a queued verification. If BackupID is nil, the latest
// successful full backup is used.
func (s *Store) Enqueue(ctx context.Context, in EnqueueInput) (*domain.VerificationRun, error) {
	backupID := in.BackupID
	if backupID == nil {
		const sel = `
			SELECT id FROM backup_runs WHERE cluster_id = $1 AND type = 'full' AND status = 'success'
			AND deleted_at IS NULL ORDER BY started_at DESC LIMIT 1
		`
		var id uuid.UUID
		if err := s.pool.QueryRow(ctx, sel, in.ClusterID).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, errors.New("no eligible backup")
			}
			return nil, err
		}
		backupID = &id
	} else {
		// Bind the caller-supplied backup to the path cluster. The
		// cluster-authz middleware only sees the {id} cluster in the URL,
		// not a backupId in the body — without this check a user scoped to
		// cluster A could verify (and attest) cluster B's backup by id.
		var owned bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM backup_runs WHERE id = $1 AND cluster_id = $2 AND deleted_at IS NULL)`,
			*backupID, in.ClusterID,
		).Scan(&owned); err != nil {
			return nil, err
		}
		if !owned {
			return nil, errors.New("backup does not belong to this cluster")
		}
	}
	id := uuid.New()
	const ins = `
		INSERT INTO verification_runs (id, cluster_id, backup_id, level, status, started_at)
		VALUES ($1, $2, $3, $4::verification_level_kind, 'queued', now())
	`
	if _, err := s.pool.Exec(ctx, ins, id, in.ClusterID, *backupID, in.Level); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Get returns a single verification run.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*domain.VerificationRun, error) {
	const q = `
		SELECT id, cluster_id, backup_id, level, status,
		       COALESCE(sandbox_driver::text, ''),
		       started_at, completed_at, rto_measured_seconds, duration_seconds,
		       COALESCE(assertion_results, '[]'::jsonb), attestation_id, scenario_version,
		       COALESCE(rto_breakdown, '{}'::jsonb),
		       COALESCE(log_lines, '[]'::jsonb)
		FROM verification_runs WHERE id = $1
	`
	v := &domain.VerificationRun{}
	var (
		startedAt    *time.Time
		assertionsJS []byte
		breakdownJS  []byte
		logLinesJS   []byte
	)
	if err := s.pool.QueryRow(ctx, q, id).Scan(
		&v.ID, &v.ClusterID, &v.BackupID, &v.Level, &v.Status, &v.SandboxDriver,
		&startedAt, &v.CompletedAt, &v.RtoMeasuredSeconds, &v.DurationSeconds,
		&assertionsJS, &v.AttestationID, &v.ScenarioVersion, &breakdownJS, &logLinesJS,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if startedAt != nil {
		v.StartedAt = *startedAt
	}
	_ = json.Unmarshal(assertionsJS, &v.AssertionResults)
	_ = json.Unmarshal(breakdownJS, &v.RtoBreakdown)
	_ = json.Unmarshal(logLinesJS, &v.LogLines)
	return v, nil
}

// ListByCluster returns paginated runs for a cluster in a single query.
// The previous implementation fetched ids then ran Get(id) per row,
// which at ~100 prior runs per cluster meant 101 round-trips per
// page-load — now it's exactly one. Same SELECT shape as Get(), one
// pass over the rowset. NULLS LAST on started_at keeps queued runs
// (no started_at yet) at the bottom of the list, matching the UI.
func (s *Store) ListByCluster(ctx context.Context, clusterID uuid.UUID, limit int) ([]domain.VerificationRun, error) {
	const q = `
		SELECT id, cluster_id, backup_id, level, status,
		       COALESCE(sandbox_driver::text, ''),
		       started_at, completed_at, rto_measured_seconds, duration_seconds,
		       COALESCE(assertion_results, '[]'::jsonb), attestation_id, scenario_version,
		       COALESCE(rto_breakdown, '{}'::jsonb),
		       COALESCE(log_lines, '[]'::jsonb)
		FROM verification_runs
		WHERE cluster_id = $1
		ORDER BY started_at DESC NULLS LAST
		LIMIT $2
	`
	rows, err := s.pool.Query(ctx, q, clusterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.VerificationRun{}
	for rows.Next() {
		v := domain.VerificationRun{}
		var (
			startedAt    *time.Time
			assertionsJS []byte
			breakdownJS  []byte
			logLinesJS   []byte
		)
		if err := rows.Scan(
			&v.ID, &v.ClusterID, &v.BackupID, &v.Level, &v.Status, &v.SandboxDriver,
			&startedAt, &v.CompletedAt, &v.RtoMeasuredSeconds, &v.DurationSeconds,
			&assertionsJS, &v.AttestationID, &v.ScenarioVersion, &breakdownJS, &logLinesJS,
		); err != nil {
			return nil, err
		}
		if startedAt != nil {
			v.StartedAt = *startedAt
		}
		_ = json.Unmarshal(assertionsJS, &v.AssertionResults)
		_ = json.Unmarshal(breakdownJS, &v.RtoBreakdown)
		_ = json.Unmarshal(logLinesJS, &v.LogLines)
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetRunning transitions queued → running and records the sandbox driver.
func (s *Store) SetRunning(ctx context.Context, id uuid.UUID, driver string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE verification_runs SET status = 'running', started_at = now(),
		 sandbox_driver = $2::sandbox_driver_kind WHERE id = $1`,
		id, driver,
	)
	return err
}

// Complete persists a successful run and emits an attestation.
func (s *Store) Complete(ctx context.Context, id uuid.UUID, rtoSec int, breakdown map[string]int, assertions []domain.AssertionResult, signingKey ed25519.PrivateKey, signingKeyID uuid.UUID) (*domain.Attestation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	bd, _ := json.Marshal(breakdown)
	res, _ := json.Marshal(assertions)
	// State guard (G3): only a run that is still `running` may complete. A
	// duplicate/out-of-order completion callback (or one racing an abort,
	// which flips the row to 'failed') matches no row; QueryRow then returns
	// pgx.ErrNoRows and we short-circuit with ErrNotFound instead of resurrecting
	// a terminal run or minting a second attestation.
	const upd = `
		UPDATE verification_runs SET status = 'success', completed_at = now(),
			rto_measured_seconds = $2, duration_seconds = EXTRACT(EPOCH FROM (now() - started_at))::int,
			assertion_results = $3, rto_breakdown = $4
		WHERE id = $1 AND status = 'running' RETURNING cluster_id, backup_id, level
	`
	var clusterID, backupID uuid.UUID
	var level string
	if err := tx.QueryRow(ctx, upd, id, rtoSec, res, bd).Scan(&clusterID, &backupID, &level); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	// Sign canonical JSON: ordered fields, no whitespace. signedAt is
	// computed ONCE (G1): the same instant must appear in the canonical
	// string we sign, the signed_at column we persist, and the returned
	// struct — otherwise the attestation re-canonicalizes to different
	// bytes at verify time and the signature never validates.
	signedAt := time.Now().UTC()
	canonical := fmt.Sprintf(
		`{"backup_id":"%s","cluster_id":"%s","level":"%s","rto_seconds":%d,"signed_at":"%s","verification_id":"%s"}`,
		backupID, clusterID, level, rtoSec, signedAt.Format(time.RFC3339), id,
	)
	signature := ed25519.Sign(signingKey, []byte(canonical))

	attID := uuid.New()
	// Duplicate-insert guard (G3): the status guard above already prevents a
	// second Complete, but if two callbacks both observed 'running' before the
	// row flipped, ON CONFLICT keeps the unique idx_attestations_verification_unique
	// index from raising — at most one attestation per verification run.
	// Persist signed_at explicitly with the SAME instant embedded in the
	// canonical JSON (G1) — relying on the column's DEFAULT now() would
	// stamp a third, later timestamp that disagrees with the signed bytes.
	const ins = `
		INSERT INTO attestations (id, verification_id, cluster_id, backup_id, level, rto_seconds,
			signing_key_id, signature, canonical_json, signed_at)
		VALUES ($1, $2, $3, $4, $5::verification_level_kind, $6, $7, $8, $9, $10)
		ON CONFLICT (verification_id) DO NOTHING
	`
	if _, err := tx.Exec(ctx, ins, attID, id, clusterID, backupID, level, rtoSec, signingKeyID, signature, canonical, signedAt); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE verification_runs SET attestation_id = $2 WHERE id = $1`, id, attID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &domain.Attestation{
		ID: attID, VerificationID: id, ClusterID: clusterID, BackupID: backupID,
		Level: level, RtoSeconds: rtoSec, SignedAt: signedAt,
		Signature: hex.EncodeToString(signature),
	}, nil
}

// Fail flips a run to failed.
func (s *Store) Fail(ctx context.Context, id uuid.UUID, reason string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE verification_runs SET status = 'failed', completed_at = now(), error_message = $2 WHERE id = $1`,
		id, reason,
	)
	return err
}

// Abort cancels a queued/running run.
func (s *Store) Abort(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE verification_runs SET status = 'failed', error_message = 'aborted', completed_at = now()
		 WHERE id = $1 AND status IN ('queued','running')`,
		id,
	)
	return err
}

// Attestation returns the signed attestation by verification id.
func (s *Store) Attestation(ctx context.Context, verID uuid.UUID) (*domain.Attestation, error) {
	const q = `
		SELECT id, verification_id, cluster_id, backup_id, level, rto_seconds, signed_at, encode(signature, 'hex')
		FROM attestations WHERE verification_id = $1
	`
	a := &domain.Attestation{}
	if err := s.pool.QueryRow(ctx, q, verID).Scan(
		&a.ID, &a.VerificationID, &a.ClusterID, &a.BackupID, &a.Level, &a.RtoSeconds, &a.SignedAt, &a.Signature,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return a, nil
}

// BackupScore aggregates recent verifications into a green/orange/red score.
//
// G13: two correctness fixes versus the prior query —
//   - User aborts must not count as failures. Abort() records the run as
//     status='failed' with error_message='aborted' (the verification status
//     domain has no dedicated 'aborted' value — see migration 0016 NOTE
//     below), so a genuine failure is `status='failed' AND error_message IS
//     DISTINCT FROM 'aborted'`. Counting aborts as failures would flip a
//     cluster to orange every time an operator cancels a run.
//   - Use an explicit `level IN ('L2','L3','L4')` set rather than the lexical
//     `level >= 'L2'`. The `>=` form relies on string ordering of the enum
//     and silently breaks the moment a level label stops being a single
//     character (e.g. 'L10'); the explicit set is order-independent.
//
// G13 NOTE: a first-class 'aborted' verification status (mirroring
// backup_runs / restore_runs) would be cleaner than sentinel error text, but
// adding it to verification_status_kind is a migration (out of scope here).
func (s *Store) BackupScore(ctx context.Context, clusterID uuid.UUID) (string, map[string]any, error) {
	const q = `
		SELECT
			COUNT(*) FILTER (WHERE status = 'success' AND level IN ('L2','L3','L4')) AS l2plus_success,
			COUNT(*) FILTER (WHERE status = 'failed' AND error_message IS DISTINCT FROM 'aborted') AS failures,
			MAX(completed_at) FILTER (WHERE status = 'success' AND level IN ('L2','L3','L4')) AS last_l2plus
		FROM verification_runs WHERE cluster_id = $1 AND completed_at > now() - INTERVAL '30 days'
	`
	var success, failures int
	var lastL2 *time.Time
	if err := s.pool.QueryRow(ctx, q, clusterID).Scan(&success, &failures, &lastL2); err != nil {
		return "unknown", nil, err
	}
	score := "green"
	switch {
	case lastL2 == nil || time.Since(*lastL2) > 30*24*time.Hour:
		score = "red"
	case failures > 0:
		score = "orange"
	}
	return score, map[string]any{"l2plus_success": success, "failures": failures, "last_l2plus": lastL2}, nil
}
