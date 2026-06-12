// SPDX-License-Identifier: AGPL-3.0-or-later
package compliance

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/domain"
)

// Evaluator is a single compliance check. The clusterID arg scopes the
// evaluation: nil means fleet-wide (used by controls in `GlobalEvaluators`),
// non-nil filters every projection to that cluster's slice of the fleet.
type Evaluator func(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (status string, evidence []domain.EvidenceLink, freshness string, updatedAt *time.Time, err error)

// Registry binds the auto_evaluator names from compliance_controls.
var Registry = map[string]Evaluator{
	"verifications.l2_in_last_year": evalL2InLastYear,
	"backups.recent_success":        evalRecentBackupSuccess,
	"agents.heartbeat_recent":       evalAgentHeartbeatRecent,
	"auth.rbac_active":              evalRBACActive,
	"storage.versioning_enabled":    evalStorageVersioning,
	"storage.object_lock_enabled":   evalStorageObjectLock,
	"audit.chain_intact":            evalAuditChainIntact,
	"restores.drill_recent":         evalRestoreDrillRecent,
	"restores.upgrade_test_recent":  evalUpgradeTestRecent,
	"auth.mtls_in_transit":          evalMTLSInTransit,
	"hipaa.emergency_mode_ready":    evalEmergencyMode,
	"crypto.kek_dek_split":          evalKEKDEKSplit,
}

// GlobalEvaluators marks evaluators that don't take a cluster scope —
// they reflect fleet-wide state (RBAC seeded, audit chain integrity,
// KEK/DEK split). EvaluateAll runs these once with cluster_id=NULL; all
// other evaluators run once per cluster.
var GlobalEvaluators = map[string]bool{
	"auth.rbac_active":     true,
	"audit.chain_intact":   true,
	"crypto.kek_dek_split": true,
}

// where appends `AND cluster_id = $N` when clusterID is set, returning the
// SQL fragment + arg slice. Keeps each evaluator's query terse.
func clusterFilter(col string, clusterID *uuid.UUID) (string, []any) {
	if clusterID == nil {
		return "", nil
	}
	return " AND " + col + " = $1", []any{*clusterID}
}

func evalL2InLastYear(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	filter, args := clusterFilter("cluster_id", clusterID)
	q := `
		SELECT COUNT(*) FROM verification_runs
		WHERE level >= 'L2' AND status = 'success' AND completed_at > now() - INTERVAL '1 year'` + filter
	var n int
	if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if n == 0 {
		return "fail", nil, "expired", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "verification", RefID: "aggregate", Label: "L2+ verifications in 365d", CollectedAt: now},
	}, "fresh", &now, nil
}

func evalRecentBackupSuccess(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	filter, args := clusterFilter("cluster_id", clusterID)
	q := `SELECT COUNT(*) FROM backup_runs WHERE status = 'success' AND completed_at > now() - INTERVAL '7 days'` + filter
	var n int
	if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if n == 0 {
		return "fail", nil, "expired", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "policy", RefID: "aggregate", Label: "Backups succeeded in 7d", CollectedAt: now},
	}, "fresh", &now, nil
}

func evalAgentHeartbeatRecent(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	filter, args := clusterFilter("cluster_id", clusterID)
	q := `SELECT COUNT(*) FROM agents WHERE last_seen_at > now() - INTERVAL '5 minutes' AND revoked_at IS NULL` + filter
	var n int
	if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	status := "pass"
	if n == 0 {
		status = "warn"
	}
	return status, []domain.EvidenceLink{
		{Type: "audit", RefID: "agents.heartbeat", Label: "Agents seen in 5min", CollectedAt: now},
	}, "fresh", &now, nil
}

// evalRBACActive — fleet-wide. Roles are not scoped per cluster.
func evalRBACActive(ctx context.Context, pool *pgxpool.Pool, _ *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	const q = `SELECT COUNT(*) FROM roles`
	var n int
	if err := pool.QueryRow(ctx, q).Scan(&n); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if n < 3 {
		return "fail", nil, "expired", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "audit", RefID: "roles", Label: "RBAC roles seeded", CollectedAt: now},
	}, "fresh", &now, nil
}

// evalStorageVersioning — when scoped to a cluster, checks the cluster's
// own backend; fleet-wide checks any active backend.
func evalStorageVersioning(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	var n int
	if clusterID != nil {
		const q = `
			SELECT COUNT(*) FROM storage_backends sb
			 JOIN clusters c ON c.storage_backend_id = sb.id
			 WHERE sb.deleted_at IS NULL AND sb.versioning = true AND c.id = $1`
		if err := pool.QueryRow(ctx, q, *clusterID).Scan(&n); err != nil {
			return "unknown", nil, "expired", nil, err
		}
	} else {
		const q = `SELECT COUNT(*) FROM storage_backends WHERE deleted_at IS NULL AND versioning = true`
		if err := pool.QueryRow(ctx, q).Scan(&n); err != nil {
			return "unknown", nil, "expired", nil, err
		}
	}
	now := time.Now().UTC()
	if n == 0 {
		return "fail", nil, "expired", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "policy", RefID: "storage.versioning", Label: "Bucket versioning enabled", CollectedAt: now},
	}, "fresh", &now, nil
}

func evalStorageObjectLock(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	var n int
	if clusterID != nil {
		const q = `
			SELECT COUNT(*) FROM storage_backends sb
			 JOIN clusters c ON c.storage_backend_id = sb.id
			 WHERE sb.deleted_at IS NULL AND sb.object_lock = true AND c.id = $1`
		if err := pool.QueryRow(ctx, q, *clusterID).Scan(&n); err != nil {
			return "unknown", nil, "expired", nil, err
		}
	} else {
		const q = `SELECT COUNT(*) FROM storage_backends WHERE deleted_at IS NULL AND object_lock = true`
		if err := pool.QueryRow(ctx, q).Scan(&n); err != nil {
			return "unknown", nil, "expired", nil, err
		}
	}
	now := time.Now().UTC()
	if n == 0 {
		return "warn", nil, "fresh", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "policy", RefID: "storage.object_lock", Label: "Object Lock active", CollectedAt: now},
	}, "fresh", &now, nil
}

// evalAuditChainIntact — fleet-wide. The audit log is global.
//
// This delegates to audit.VerifyChain, which recomputes every entry's
// content hash and not just the previous_hash → entry_hash linkage. The
// old LAG()-only check (H3) verified that the chain links matched but
// never re-hashed the row contents, so an attacker who edited a row's
// details and recomputed only that row's entry_hash (and the next row's
// previous_hash) would pass undetected. Re-hashing the canonical content
// closes that gap.
func evalAuditChainIntact(ctx context.Context, pool *pgxpool.Pool, _ *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	ok, brokenAt, err := audit.NewLogger(pool).VerifyChain(ctx)
	if err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if !ok {
		return "fail", []domain.EvidenceLink{
			{Type: "audit", RefID: fmt.Sprintf("audit_log.id=%d", brokenAt), Label: "Audit hash chain broken", CollectedAt: now},
		}, "fresh", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "audit", RefID: "audit_log.chain", Label: "Audit hash chain intact", CollectedAt: now},
	}, "fresh", &now, nil
}

func evalRestoreDrillRecent(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	filter, args := clusterFilter("cluster_id", clusterID)
	q := `
		SELECT COUNT(*) FROM restore_runs
		WHERE status = 'success'
		  AND completed_at > now() - INTERVAL '90 days'
		  AND (
		    intent = 'sandbox'
		    OR (intent = 'restore-cluster' AND cluster_mode = 'drill')
		  )` + filter
	var n int
	if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if n == 0 {
		return "fail", nil, "expired", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "restore", RefID: "drill", Label: "Drill restore in last 90d", CollectedAt: now},
	}, "fresh", &now, nil
}

// evalUpgradeTestRecent reports `pass` when a successful upgrade test
// has run within the last 365 days for the cluster (or anywhere when
// scoped fleet-wide). Compliance frameworks increasingly ask for
// evidence that major-version upgrades have been rehearsed against
// real data — this is that evidence.
//
// "Successful" here means restore_runs.status = 'success' AND
// the auto-injected error-severity assertions all passed
// (assertions_failed_at_error = 0). A run that completed but had an
// extension parity check fail at warn severity still qualifies.
func evalUpgradeTestRecent(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	filter, args := clusterFilter("rr.cluster_id", clusterID)
	// One evidence row per qualifying run, capped at 10 — auditors care
	// about *which* upgrade tests ran, not just whether the count was
	// non-zero. Each refID is the restore_runs UUID so the UI can link
	// straight to the run's detail page.
	q := `
		SELECT rr.id::text,
		       COALESCE(rr.completed_at, rr.started_at),
		       COALESCE(NULLIF(rr.target_pg_version, ''), '?'),
		       COALESCE(rr.upgrade_method::text, 'dump-restore')
		  FROM restore_runs rr
		 WHERE rr.status = 'success'
		   AND rr.is_upgrade_test = true
		   AND rr.completed_at > now() - INTERVAL '365 days'
		   AND COALESCE((
		     SELECT count(*) FROM restore_upgrade_assertions
		      WHERE restore_run_id = rr.id AND severity = 'error' AND NOT passed
		   ), 0) = 0` + filter + `
		 ORDER BY rr.completed_at DESC
		 LIMIT 10`
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return "unknown", nil, "expired", nil, err
	}
	defer rows.Close()
	var evidence []domain.EvidenceLink
	for rows.Next() {
		var (
			id          string
			completedAt time.Time
			targetPg    string
			method      string
		)
		if err := rows.Scan(&id, &completedAt, &targetPg, &method); err != nil {
			return "unknown", nil, "expired", nil, err
		}
		evidence = append(evidence, domain.EvidenceLink{
			Type:        "restore",
			RefID:       id,
			Label:       fmt.Sprintf("Upgrade rehearsal → PG %s (%s)", targetPg, method),
			CollectedAt: completedAt.UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if len(evidence) == 0 {
		return "fail", nil, "expired", &now, nil
	}
	return "pass", evidence, "fresh", &now, nil
}

// evalMTLSInTransit — when scoped to a cluster, checks that cluster's
// agents; fleet-wide checks every agent.
func evalMTLSInTransit(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	filter, args := clusterFilter("cluster_id", clusterID)
	q := `
		SELECT
			COUNT(*)                                    AS total,
			COUNT(*) FILTER (WHERE cert_fingerprint <> '') AS with_cert
		FROM agents WHERE revoked_at IS NULL` + filter
	var total, withCert int
	if err := pool.QueryRow(ctx, q, args...).Scan(&total, &withCert); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if total == 0 {
		return "warn", nil, "fresh", &now, nil
	}
	if withCert < total {
		return "fail", nil, "fresh", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "audit", RefID: "agents.mtls", Label: "All active agents have mTLS certificates", CollectedAt: now},
	}, "fresh", &now, nil
}

func evalEmergencyMode(ctx context.Context, pool *pgxpool.Pool, clusterID *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	if clusterID != nil {
		// Per-cluster: does this cluster have a standby agent?
		const q = `
			SELECT COUNT(*) FROM agents
			WHERE cluster_id = $1 AND role = 'standby' AND revoked_at IS NULL`
		var n int
		if err := pool.QueryRow(ctx, q, *clusterID).Scan(&n); err != nil {
			return "unknown", nil, "expired", nil, err
		}
		now := time.Now().UTC()
		if n == 0 {
			return "fail", nil, "fresh", &now, nil
		}
		return "pass", []domain.EvidenceLink{
			{Type: "audit", RefID: "agents.standby", Label: "Cluster has a standby agent", CollectedAt: now},
		}, "fresh", &now, nil
	}
	const q = `
		SELECT COUNT(*) FROM clusters c WHERE c.deleted_at IS NULL
		  AND NOT EXISTS (
		    SELECT 1 FROM agents a
		    WHERE a.cluster_id = c.id AND a.role = 'standby' AND a.revoked_at IS NULL
		  )
	`
	var withoutStandby int
	if err := pool.QueryRow(ctx, q).Scan(&withoutStandby); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if withoutStandby > 0 {
		return "fail", nil, "fresh", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "audit", RefID: "agents.standby", Label: "Every cluster has a standby agent", CollectedAt: now},
	}, "fresh", &now, nil
}

// evalKEKDEKSplit — fleet-wide. storage_credentials live per-backend; the
// cluster scope doesn't change the answer.
func evalKEKDEKSplit(ctx context.Context, pool *pgxpool.Pool, _ *uuid.UUID) (string, []domain.EvidenceLink, string, *time.Time, error) {
	const q = `
		SELECT
			COUNT(*) FILTER (WHERE role = 'primary')                                   AS primaries,
			COUNT(*) FILTER (WHERE role = 'primary' AND octet_length(dek_wrapped) > 0) AS wrapped,
			COUNT(*) FILTER (WHERE role = 'primary' AND created_at < now() - INTERVAL '365 days'
			                       AND promoted_at IS NULL)                            AS stale
		FROM storage_credentials
	`
	var primaries, wrapped, stale int
	if err := pool.QueryRow(ctx, q).Scan(&primaries, &wrapped, &stale); err != nil {
		return "unknown", nil, "expired", nil, err
	}
	now := time.Now().UTC()
	if primaries == 0 {
		return "warn", nil, "fresh", &now, nil
	}
	if wrapped < primaries {
		return "fail", nil, "fresh", &now, nil
	}
	if stale > 0 {
		return "warn", []domain.EvidenceLink{
			{Type: "policy", RefID: "credentials.rotation", Label: "Rotation overdue (>365d)", CollectedAt: now},
		}, "fresh", &now, nil
	}
	return "pass", []domain.EvidenceLink{
		{Type: "policy", RefID: "credentials.kek_dek", Label: "All primary credentials wrapped with KEK", CollectedAt: now},
	}, "fresh", &now, nil
}

// EvaluateAll runs every registered evaluator and persists results.
// Global evaluators (see GlobalEvaluators) run once with cluster_id=NULL;
// per-cluster evaluators run once per active cluster, persisting one row
// per (control, cluster) pair so the per-cluster matrix endpoint can
// project current state without further synthesis.
func EvaluateAll(ctx context.Context, pool *pgxpool.Pool, store *Store) error {
	const q = `SELECT id, auto_evaluator FROM compliance_controls WHERE auto_evaluator IS NOT NULL`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return err
	}
	type pair struct{ id, eval string }
	pairs := []pair{}
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.eval); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	rows.Close()

	clusterIDs, err := activeClusterIDs(ctx, pool)
	if err != nil {
		return err
	}

	for _, p := range pairs {
		ev, ok := Registry[p.eval]
		if !ok {
			continue
		}
		if GlobalEvaluators[p.eval] {
			status, evidence, freshness, updatedAt, err := ev(ctx, pool, nil)
			if err != nil {
				continue
			}
			_ = store.PersistEvaluation(ctx, p.id, nil, status, evidence, freshness, updatedAt)
			continue
		}
		for i := range clusterIDs {
			cid := clusterIDs[i]
			status, evidence, freshness, updatedAt, err := ev(ctx, pool, &cid)
			if err != nil {
				continue
			}
			_ = store.PersistEvaluation(ctx, p.id, &cid, status, evidence, freshness, updatedAt)
		}
	}
	return nil
}

func activeClusterIDs(ctx context.Context, pool *pgxpool.Pool) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx, `SELECT id FROM clusters WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}
