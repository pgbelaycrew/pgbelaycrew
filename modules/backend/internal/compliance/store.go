// SPDX-License-Identifier: AGPL-3.0-or-later
// Package compliance reads the compliance_* tables, runs evaluators, and
// exposes the projections the UI needs (controls list, gaps, history,
// ticker, bundles).
package compliance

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

var ErrNotFound = errors.New("not found")

// Frameworks lists the registered frameworks.
func (s *Store) Frameworks(ctx context.Context) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, version, description FROM compliance_frameworks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name, version, desc string
		if err := rows.Scan(&id, &name, &version, &desc); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "name": name, "version": version, "description": desc})
	}
	return out, nil
}

// ControlsByFramework returns the controls of a framework with the latest
// evaluation status (or `unknown` if never evaluated).
//
// When `clusterID` is non-nil, evidence/status/freshness are taken from the
// per-cluster evaluation row, falling back to a global (cluster_id IS NULL)
// row for fleet-wide evaluators. Without this scoping, the LATERAL pick
// returned whichever row was most recently inserted across all clusters —
// so a per-cluster evaluator like `restores.upgrade_test_recent` could
// surface another cluster's evidence (or none, if that cluster failed)
// in the current cluster's drawer. When clusterID is nil, the legacy
// fleet-rollup behaviour is preserved.
func (s *Store) ControlsByFramework(ctx context.Context, framework string, clusterID *uuid.UUID) ([]domain.ComplianceControl, error) {
	const q = `
		SELECT c.id, c.framework_id, c.section, c.title, c.description,
		       c.also_satisfies,
		       COALESCE(e.status, 'unknown'::control_status_kind) AS status,
		       COALESCE(e.evidence, '[]'::jsonb) AS evidence,
		       COALESCE(e.evidence_freshness, 'expired'::evidence_freshness_kind) AS freshness,
		       e.evidence_updated_at
		FROM compliance_controls c
		LEFT JOIN LATERAL (
			SELECT * FROM compliance_evaluations
			 WHERE control_id = c.id
			   AND ($2::uuid IS NULL
			        OR cluster_id = $2::uuid
			        OR cluster_id IS NULL)
			 ORDER BY
			   -- When a cluster scope is set, prefer that cluster's row
			   -- over the global fallback; latest wins within each tier.
			   CASE
			     WHEN $2::uuid IS NOT NULL AND cluster_id = $2::uuid THEN 0
			     WHEN $2::uuid IS NOT NULL AND cluster_id IS NULL    THEN 1
			     ELSE 0
			   END,
			   evaluated_at DESC
			 LIMIT 1
		) e ON true
		WHERE ($1 = '' OR c.framework_id = $1)
		ORDER BY c.id
	`
	rows, err := s.pool.Query(ctx, q, framework, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ComplianceControl{}
	ids := []string{}
	for rows.Next() {
		c := domain.ComplianceControl{}
		var evidence []byte
		if err := rows.Scan(
			&c.ID, &c.Framework, &c.Section, &c.Title, &c.Description,
			&c.AlsoSatisfies, &c.Status, &evidence, &c.EvidenceFreshness, &c.EvidenceUpdatedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(evidence, &c.Evidence)
		// Persisted evaluations stored `null::jsonb` whenever an evaluator
		// returned a nil slice; SQL COALESCE doesn't catch JSON null, and a
		// nil slice marshals to `null` over the wire — which makes the UI's
		// `{#each evidence}` throw. Coerce to empty slice so consumers
		// never see a missing array.
		if c.Evidence == nil {
			c.Evidence = []domain.EvidenceLink{}
		}
		if c.AlsoSatisfies == nil {
			c.AlsoSatisfies = []string{}
		}
		out = append(out, c)
		ids = append(ids, c.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// [H8] Batch the per-control activeWaiver lookup: fetch every active
	// waiver for the listed controls in a single round-trip and map in
	// memory, rather than issuing one query per row (~100 per dashboard load).
	if len(ids) > 0 {
		waivers, err := s.activeWaivers(ctx, ids)
		if err != nil {
			return nil, err
		}
		for i := range out {
			if w, ok := waivers[out[i].ID]; ok {
				out[i].Waiver = w
			}
		}
	}
	return out, nil
}

// Control returns a single control by id, optionally scoped to a cluster
// (see ControlsByFramework for the scoping semantics).
//
// Performance: the previous implementation called ControlsByFramework("")
// — which scans every control across every framework, runs a LATERAL
// per row, plus a per-row activeWaiver() — and linearly searched the
// result. With ~100 controls, the compliance detail drawer paid that
// cost once per control opened. We now run the same SELECT shape with
// a `WHERE c.id = $3` filter so the planner returns at most one row.
func (s *Store) Control(ctx context.Context, id string, clusterID *uuid.UUID) (*domain.ComplianceControl, error) {
	const q = `
		SELECT c.id, c.framework_id, c.section, c.title, c.description,
		       c.also_satisfies,
		       COALESCE(e.status, 'unknown'::control_status_kind) AS status,
		       COALESCE(e.evidence, '[]'::jsonb) AS evidence,
		       COALESCE(e.evidence_freshness, 'expired'::evidence_freshness_kind) AS freshness,
		       e.evidence_updated_at
		FROM compliance_controls c
		LEFT JOIN LATERAL (
			SELECT * FROM compliance_evaluations
			 WHERE control_id = c.id
			   AND ($2::uuid IS NULL
			        OR cluster_id = $2::uuid
			        OR cluster_id IS NULL)
			 ORDER BY
			   CASE
			     WHEN $2::uuid IS NOT NULL AND cluster_id = $2::uuid THEN 0
			     WHEN $2::uuid IS NOT NULL AND cluster_id IS NULL    THEN 1
			     ELSE 0
			   END,
			   evaluated_at DESC
			 LIMIT 1
		) e ON true
		WHERE c.id = $1
	`
	c := domain.ComplianceControl{}
	var evidence []byte
	err := s.pool.QueryRow(ctx, q, id, clusterID).Scan(
		&c.ID, &c.Framework, &c.Section, &c.Title, &c.Description,
		&c.AlsoSatisfies, &c.Status, &evidence, &c.EvidenceFreshness, &c.EvidenceUpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal(evidence, &c.Evidence)
	if c.Evidence == nil {
		c.Evidence = []domain.EvidenceLink{}
	}
	if c.AlsoSatisfies == nil {
		c.AlsoSatisfies = []string{}
	}
	if w, _ := s.activeWaiver(ctx, c.ID); w != nil {
		c.Waiver = w
	}
	return &c, nil
}

// MatrixCell is one (cluster, control) intersection projected from the
// latest persisted compliance_evaluation. Used by the per-cluster matrix
// endpoint the UI's compliance dashboard renders.
type MatrixCell struct {
	ClusterID         uuid.UUID  `json:"clusterId"`
	ControlID         string     `json:"controlId"`
	Framework         string     `json:"framework"`
	Status            string     `json:"status"`
	EvidenceFreshness string     `json:"evidenceFreshness"`
	EvidenceUpdatedAt *time.Time `json:"evidenceUpdatedAt"`
}

// Matrix returns the latest per-(cluster, control) evaluation for active
// clusters. Global evaluators (cluster_id IS NULL on the eval row) are
// projected onto every cluster so the UI never sees gaps.
//
// `framework` filters by framework_id; empty string returns all.
func (s *Store) Matrix(ctx context.Context, framework string) ([]MatrixCell, error) {
	const q = `
		WITH active_clusters AS (
			SELECT id FROM clusters WHERE deleted_at IS NULL
		),
		controls AS (
			SELECT id, framework_id FROM compliance_controls
			 WHERE ($1 = '' OR framework_id = $1)
		),
		latest_per_cluster AS (
			SELECT DISTINCT ON (control_id, cluster_id)
				control_id, cluster_id, status, evidence_freshness, evidence_updated_at
			  FROM compliance_evaluations
			 WHERE cluster_id IS NOT NULL
			 ORDER BY control_id, cluster_id, evaluated_at DESC
		),
		latest_global AS (
			SELECT DISTINCT ON (control_id)
				control_id, status, evidence_freshness, evidence_updated_at
			  FROM compliance_evaluations
			 WHERE cluster_id IS NULL
			 ORDER BY control_id, evaluated_at DESC
		)
		SELECT
			ac.id AS cluster_id,
			c.id  AS control_id,
			c.framework_id,
			COALESCE(lpc.status, lg.status, 'unknown'::control_status_kind),
			COALESCE(lpc.evidence_freshness, lg.evidence_freshness, 'expired'::evidence_freshness_kind),
			COALESCE(lpc.evidence_updated_at, lg.evidence_updated_at)
		  FROM active_clusters ac
		  CROSS JOIN controls c
		  LEFT JOIN latest_per_cluster lpc
		         ON lpc.control_id = c.id AND lpc.cluster_id = ac.id
		  LEFT JOIN latest_global lg
		         ON lg.control_id = c.id
		 ORDER BY c.id, ac.id
	`
	rows, err := s.pool.Query(ctx, q, framework)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MatrixCell{}
	for rows.Next() {
		var cell MatrixCell
		if err := rows.Scan(
			&cell.ClusterID, &cell.ControlID, &cell.Framework,
			&cell.Status, &cell.EvidenceFreshness, &cell.EvidenceUpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, cell)
	}
	return out, nil
}

// PersistEvaluation writes an evaluation row. A nil `evidence` slice is
// normalised to `[]` so the JSONB column never holds `null` — that
// distinction matters because COALESCE on the read side catches SQL NULL
// but not JSON null, and `null` deserialises to a nil slice in Go that
// then marshals to `"null"` over the wire.
func (s *Store) PersistEvaluation(ctx context.Context, controlID string, clusterID *uuid.UUID, status string, evidence []domain.EvidenceLink, freshness string, updatedAt *time.Time) error {
	if evidence == nil {
		evidence = []domain.EvidenceLink{}
	}
	body, _ := json.Marshal(evidence)
	const q = `
		INSERT INTO compliance_evaluations (control_id, cluster_id, status, evidence, evidence_freshness, evidence_updated_at)
		VALUES ($1, $2, $3::control_status_kind, $4, $5::evidence_freshness_kind, $6)
	`
	_, err := s.pool.Exec(ctx, q, controlID, clusterID, status, body, freshness, updatedAt)
	return err
}

// GrantWaiver records a waiver. Caller is responsible for RBAC check.
func (s *Store) GrantWaiver(ctx context.Context, controlID string, clusterID *uuid.UUID, reason string, grantedBy uuid.UUID, expiresAt time.Time) (*domain.ComplianceWaiver, error) {
	id := uuid.New()
	const q = `
		INSERT INTO compliance_waivers (id, control_id, cluster_id, reason, granted_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	if _, err := s.pool.Exec(ctx, q, id, controlID, clusterID, reason, grantedBy, expiresAt); err != nil {
		return nil, err
	}
	return s.activeWaiver(ctx, controlID)
}

// RevokeWaiver removes a waiver.
func (s *Store) RevokeWaiver(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE compliance_waivers SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) activeWaiver(ctx context.Context, controlID string) (*domain.ComplianceWaiver, error) {
	const q = `
		SELECT reason, u.email, granted_at, expires_at FROM compliance_waivers w
		JOIN users u ON u.id = w.granted_by
		WHERE w.control_id = $1 AND w.revoked_at IS NULL AND w.expires_at > now()
		ORDER BY w.granted_at DESC LIMIT 1
	`
	w := &domain.ComplianceWaiver{}
	if err := s.pool.QueryRow(ctx, q, controlID).Scan(&w.Reason, &w.GrantedBy, &w.GrantedAt, &w.ExpiresAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return w, nil
}

// activeWaivers returns the latest active waiver per control for the given
// control ids in a single query (batched form of activeWaiver, see [H8]).
// Controls without an active waiver are simply absent from the map.
func (s *Store) activeWaivers(ctx context.Context, controlIDs []string) (map[string]*domain.ComplianceWaiver, error) {
	const q = `
		SELECT DISTINCT ON (w.control_id)
		       w.control_id, w.reason, u.email, w.granted_at, w.expires_at
		  FROM compliance_waivers w
		  JOIN users u ON u.id = w.granted_by
		 WHERE w.control_id = ANY($1)
		   AND w.revoked_at IS NULL
		   AND w.expires_at > now()
		 ORDER BY w.control_id, w.granted_at DESC
	`
	rows, err := s.pool.Query(ctx, q, controlIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*domain.ComplianceWaiver{}
	for rows.Next() {
		var controlID string
		w := &domain.ComplianceWaiver{}
		if err := rows.Scan(&controlID, &w.Reason, &w.GrantedBy, &w.GrantedAt, &w.ExpiresAt); err != nil {
			return nil, err
		}
		out[controlID] = w
	}
	return out, rows.Err()
}

// ListGaps returns open + recent gaps.
func (s *Store) ListGaps(ctx context.Context, limit int) ([]domain.ComplianceGap, error) {
	const q = `
		SELECT id, control_id, framework_id, COALESCE(cluster_id::text, ''),
		       title, severity, blast_radius,
		       recommended_action, detected_at, snoozed_until, resolved_at
		FROM compliance_gaps WHERE resolved_at IS NULL ORDER BY detected_at DESC LIMIT $1
	`
	rows, err := s.pool.Query(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ComplianceGap{}
	for rows.Next() {
		g := domain.ComplianceGap{}
		var clusterStr string
		if err := rows.Scan(&g.ID, &g.ControlID, &g.Framework, &clusterStr,
			&g.Title, &g.Severity, &g.BlastRadius,
			&g.RecommendedAction, &g.DetectedAt, &g.SnoozedUntil, &g.Waiver,
		); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}

// UpdateGap snoozes / resolves a gap.
func (s *Store) UpdateGap(ctx context.Context, id uuid.UUID, snoozedUntil *time.Time, resolved bool) error {
	if resolved {
		_, err := s.pool.Exec(ctx, `UPDATE compliance_gaps SET resolved_at = now() WHERE id = $1`, id)
		return err
	}
	_, err := s.pool.Exec(ctx, `UPDATE compliance_gaps SET snoozed_until = $2 WHERE id = $1`, id, snoozedUntil)
	return err
}

// ListAttestations returns signed L2+ attestations newest-first, optionally
// scoped to a single cluster. Backs the compliance dashboard's
// per-cluster attestations table — every successful L2/L3/L4 verification
// run writes one row to the `attestations` table when it completes.
func (s *Store) ListAttestations(ctx context.Context, clusterID *uuid.UUID, limit int) ([]domain.Attestation, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `
		SELECT id, verification_id, cluster_id, backup_id, level, rto_seconds, signed_at, encode(signature, 'hex')
		  FROM attestations
		 WHERE ($1::uuid IS NULL OR cluster_id = $1)
		 ORDER BY signed_at DESC
		 LIMIT $2`
	rows, err := s.pool.Query(ctx, q, clusterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Attestation{}
	for rows.Next() {
		a := domain.Attestation{}
		if err := rows.Scan(
			&a.ID, &a.VerificationID, &a.ClusterID, &a.BackupID, &a.Level, &a.RtoSeconds, &a.SignedAt, &a.Signature,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// History returns daily pass/warn/fail counts for the last N days.
//
// Each row represents the *prevailing* compliance state at end-of-day —
// the latest persisted evaluation per (control, cluster) carried forward
// across days where nothing was re-evaluated. Counting raw eval rows
// instead would leave the bar chart empty on days when no evaluator ran,
// even though the real state hadn't changed.
//
// When clusterID is non-nil the result is restricted to evaluations for
// that cluster plus fleet-wide evaluations (cluster_id IS NULL), which
// apply to every cluster. nil scopes to the whole fleet.
func (s *Store) History(ctx context.Context, days int, clusterID *uuid.UUID) ([]map[string]any, error) {
	// Window-function approach: for each (control, cluster) pair, derive
	// the [eval_day, next_eval_day) range during which a given status was
	// active, then for each day in the requested window count how many
	// pairs were in pass/warn/fail. This avoids a correlated subquery and
	// stays linear in the number of evaluations.
	const q = `
		WITH bounds AS (
			SELECT (CURRENT_DATE - ($1::int - 1) * INTERVAL '1 day')::date AS start_day,
			       CURRENT_DATE                                                AS end_day
		),
		days AS (
			SELECT generate_series(start_day, end_day, INTERVAL '1 day')::date AS day
			  FROM bounds
		),
		scoped AS (
			SELECT control_id, cluster_id, status,
			       evaluated_at,
			       evaluated_at::date AS eval_day
			  FROM compliance_evaluations
			 WHERE $2::uuid IS NULL OR cluster_id = $2 OR cluster_id IS NULL
		),
		latest_per_day AS (
			-- One row per (control, cluster, day): the last status persisted
			-- that calendar day. Multiple evals on the same day collapse to
			-- the most recent one.
			SELECT DISTINCT ON (control_id, cluster_id, eval_day)
			       control_id, cluster_id, status, eval_day
			  FROM scoped
			 ORDER BY control_id, cluster_id, eval_day, evaluated_at DESC
		),
		ranges AS (
			-- Each row's status is active from eval_day until the next
			-- eval for the same (control, cluster); if no successor, until
			-- forever (next_day = NULL, treated as +infinity below).
			SELECT control_id, cluster_id, status, eval_day,
			       LEAD(eval_day) OVER (
			           PARTITION BY control_id, cluster_id
			           ORDER BY eval_day
			       ) AS next_day
			  FROM latest_per_day
		)
		SELECT d.day,
		       COALESCE(COUNT(*) FILTER (WHERE r.status = 'pass'), 0)::int AS pass,
		       COALESCE(COUNT(*) FILTER (WHERE r.status = 'warn'), 0)::int AS warn,
		       COALESCE(COUNT(*) FILTER (WHERE r.status = 'fail'), 0)::int AS fail
		  FROM days d
		  LEFT JOIN ranges r
		         ON r.eval_day <= d.day
		        AND (r.next_day IS NULL OR r.next_day > d.day)
		 GROUP BY d.day
		 ORDER BY d.day
	`
	rows, err := s.pool.Query(ctx, q, days, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var day time.Time
		var pass, warn, fail int
		if err := rows.Scan(&day, &pass, &warn, &fail); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"date": day.Format("2006-01-02"),
			"pass": pass, "warn": warn, "fail": fail,
		})
	}
	return out, nil
}
