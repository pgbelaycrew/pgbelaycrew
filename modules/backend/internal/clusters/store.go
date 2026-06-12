// SPDX-License-Identifier: AGPL-3.0-or-later
// Package clusters owns the CRUD on the `clusters` table plus the
// computation of derived fields (health, RTO/RPO measured) consumed by the
// UI dashboard.
package clusters

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// CreateInput captures the fields a user can set at creation.
type CreateInput struct {
	Name             string
	Description      string
	Criticality      string
	RtoTargetSeconds int
	RpoTargetSeconds int
	StorageBackendID *uuid.UUID
}

// Create inserts a new cluster.
func (s *Store) Create(ctx context.Context, in CreateInput) (*domain.Cluster, error) {
	id := uuid.New()
	const q = `
		INSERT INTO clusters
			(id, name, description, criticality, rto_target_seconds, rpo_target_seconds, storage_backend_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at
	`
	var createdAt time.Time
	if err := s.pool.QueryRow(ctx, q,
		id, in.Name, in.Description, in.Criticality,
		in.RtoTargetSeconds, in.RpoTargetSeconds, in.StorageBackendID,
	).Scan(&id, &createdAt); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Get returns a cluster by ID, with derived fields hydrated.
//
// `rto_measured_seconds`, `rpo_measured_seconds`, and `last_backup_at` are
// not authored by any background worker today, so reading the bare columns
// always yields NULL on the dashboard. We compute them on the fly:
//   - rto: latest successful verification_runs.rto_measured_seconds
//   - rpo: now() − wal_archive_status.last_archived_at (the true effective
//     recovery point: PITR replays forward to the last archived WAL),
//     falling back to now() − backup_runs.completed_at when no WAL
//     status row has been written yet (no primary enrolled, archiving
//     off, or rollup hasn't ticked yet).
//   - last_backup_at: most recent successful backup_runs.completed_at
//
// The persisted columns stay as fallbacks so a future rollup writer can
// take over without breaking the read path.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*domain.Cluster, error) {
	const q = `
		SELECT id, name, description, criticality,
		       COALESCE(
		         (SELECT br.pg_version FROM backup_runs br
		           WHERE br.cluster_id = c.id AND br.status = 'success'
		             AND br.pg_version IS NOT NULL AND br.pg_version <> ''
		             AND br.deleted_at IS NULL
		           ORDER BY br.completed_at DESC LIMIT 1),
		         pg_version
		       ) AS pg_version,
		       extensions,
		       COALESCE(
		         live_size_bytes,
		         (SELECT br.size_bytes FROM backup_runs br
		           WHERE br.cluster_id = c.id AND br.status = 'success'
		             AND br.size_bytes IS NOT NULL AND br.size_bytes > 0
		             AND br.deleted_at IS NULL
		           ORDER BY br.completed_at DESC LIMIT 1),
		         size_bytes
		       ) AS size_bytes,
		       storage_backend_id, schedule_cron, rto_target_seconds, rpo_target_seconds,
		       COALESCE(
		         (SELECT vr.rto_measured_seconds
		            FROM verification_runs vr
		           WHERE vr.cluster_id = c.id AND vr.status = 'success'
		             AND vr.rto_measured_seconds IS NOT NULL
		           ORDER BY vr.completed_at DESC NULLS LAST LIMIT 1),
		         rto_measured_seconds
		       ) AS rto_measured_seconds,
		       COALESCE(
		         (SELECT EXTRACT(EPOCH FROM (now() - was.last_archived_at))::int
		            FROM wal_archive_status was
		           WHERE was.cluster_id = c.id AND was.last_archived_at IS NOT NULL),
		         (SELECT EXTRACT(EPOCH FROM (now() - br.completed_at))::int
		            FROM backup_runs br
		           WHERE br.cluster_id = c.id AND br.status = 'success'
		             AND br.completed_at IS NOT NULL AND br.deleted_at IS NULL
		           ORDER BY br.completed_at DESC LIMIT 1),
		         rpo_measured_seconds
		       ) AS rpo_measured_seconds,
		       health,
		       COALESCE(
		         (SELECT br.completed_at FROM backup_runs br
		           WHERE br.cluster_id = c.id AND br.status = 'success'
		             AND br.completed_at IS NOT NULL AND br.deleted_at IS NULL
		           ORDER BY br.completed_at DESC LIMIT 1),
		         last_backup_at
		       ) AS last_backup_at,
		       next_backup_at, pending_deletion, created_at, walg_managed_by
		FROM clusters c
		WHERE id = $1 AND deleted_at IS NULL
	`
	c := &domain.Cluster{}
	var pendingJSON []byte
	if err := s.pool.QueryRow(ctx, q, id).Scan(
		&c.ID, &c.Name, &c.Description, &c.Criticality, &c.PgVersion, &c.Extensions, &c.SizeBytes,
		&c.StorageBackendID, &c.Schedule, &c.RtoTargetSeconds, &c.RpoTargetSeconds,
		&c.RtoMeasuredSeconds, &c.RpoMeasuredSeconds, &c.Health,
		&c.LastBackupAt, &c.NextBackupAt, &pendingJSON, &c.CreatedAt, &c.WalgManagedBy,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if len(pendingJSON) > 0 && string(pendingJSON) != "null" {
		var pd domain.ClusterDeletionRequest
		if err := json.Unmarshal(pendingJSON, &pd); err == nil {
			c.PendingDeletion = &pd
		}
	}
	return c, nil
}

// ErrNotFound signals the cluster does not exist or is soft-deleted.
var ErrNotFound = errors.New("cluster not found")

// List returns a slice of clusters with cursor pagination. The same RTO/RPO
// /last_backup_at derivation as Get applies — see the doc comment there.
//
// Performance: the previous implementation embedded 5 correlated
// subqueries against backup_runs and 1 against verification_runs in
// the SELECT list. With 50 clusters that's 300 nested LIMIT-1 plan
// nodes per dashboard load. We collapse the per-cluster picks into
// two CTEs (latest_backup, latest_verification) that DISTINCT ON
// (cluster_id) once, then JOIN. The CTEs evaluate over the indexed
// (cluster_id, completed_at DESC) path — single sequential pass —
// and the main SELECT becomes a flat join. Net query plan complexity
// drops from O(clusters × subqueries) to O(clusters).
func (s *Store) List(ctx context.Context, after *time.Time, afterID *uuid.UUID, limit int, criticality, health, search string) ([]domain.Cluster, error) {
	q := `
		WITH latest_backup AS (
		    SELECT DISTINCT ON (cluster_id)
		        cluster_id, pg_version, size_bytes, completed_at
		    FROM backup_runs
		    WHERE status = 'success'
		      AND deleted_at IS NULL
		      AND completed_at IS NOT NULL
		    ORDER BY cluster_id, completed_at DESC
		),
		latest_verification AS (
		    SELECT DISTINCT ON (cluster_id)
		        cluster_id, rto_measured_seconds
		    FROM verification_runs
		    WHERE status = 'success' AND rto_measured_seconds IS NOT NULL
		    ORDER BY cluster_id, completed_at DESC NULLS LAST
		)
		SELECT c.id, c.name, c.description, c.criticality,
		       COALESCE(NULLIF(lb.pg_version, ''), c.pg_version) AS pg_version,
		       c.extensions,
		       COALESCE(c.live_size_bytes,
		                NULLIF(lb.size_bytes, 0),
		                c.size_bytes) AS size_bytes,
		       c.storage_backend_id, c.schedule_cron,
		       c.rto_target_seconds, c.rpo_target_seconds,
		       COALESCE(lv.rto_measured_seconds, c.rto_measured_seconds) AS rto_measured_seconds,
		       COALESCE(
		         -- [H7] scalar subquery (mirrors Get) instead of a LEFT JOIN on
		         -- wal_archive_status: the table has no 1:1 guarantee per cluster,
		         -- so a JOIN could multiply cluster rows and break cursor
		         -- pagination/counts.
		         (SELECT EXTRACT(EPOCH FROM (now() - was.last_archived_at))::int
		            FROM wal_archive_status was
		           WHERE was.cluster_id = c.id AND was.last_archived_at IS NOT NULL),
		         EXTRACT(EPOCH FROM (now() - lb.completed_at))::int,
		         c.rpo_measured_seconds
		       ) AS rpo_measured_seconds,
		       c.health,
		       COALESCE(lb.completed_at, c.last_backup_at) AS last_backup_at,
		       c.next_backup_at, c.pending_deletion, c.created_at, c.walg_managed_by
		FROM clusters c
		LEFT JOIN latest_backup       lb  ON lb.cluster_id = c.id
		LEFT JOIN latest_verification lv  ON lv.cluster_id = c.id
		WHERE c.deleted_at IS NULL
	`
	args := []any{}
	if criticality != "" {
		args = append(args, criticality)
		q += " AND c.criticality = $" + itoa(len(args))
	}
	if health != "" {
		args = append(args, health)
		q += " AND c.health = $" + itoa(len(args))
	}
	if search != "" {
		args = append(args, "%"+search+"%")
		q += " AND c.name ILIKE $" + itoa(len(args))
	}
	if after != nil && afterID != nil {
		args = append(args, *after, *afterID)
		q += " AND (c.created_at, c.id) < ($" + itoa(len(args)-1) + ", $" + itoa(len(args)) + ")"
	}
	q += " ORDER BY c.created_at DESC, c.id DESC LIMIT $" + itoa(len(args)+1)
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Cluster{}
	for rows.Next() {
		c := domain.Cluster{}
		var pendingJSON []byte
		if err := rows.Scan(
			&c.ID, &c.Name, &c.Description, &c.Criticality, &c.PgVersion, &c.Extensions, &c.SizeBytes,
			&c.StorageBackendID, &c.Schedule, &c.RtoTargetSeconds, &c.RpoTargetSeconds,
			&c.RtoMeasuredSeconds, &c.RpoMeasuredSeconds, &c.Health,
			&c.LastBackupAt, &c.NextBackupAt, &pendingJSON, &c.CreatedAt, &c.WalgManagedBy,
		); err != nil {
			return nil, err
		}
		if len(pendingJSON) > 0 && string(pendingJSON) != "null" {
			var pd domain.ClusterDeletionRequest
			if err := json.Unmarshal(pendingJSON, &pd); err == nil {
				c.PendingDeletion = &pd
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// UpdateInput is the patch payload for the clusters/{id} endpoint.
type UpdateInput struct {
	Name             *string
	Description      *string
	Criticality      *string
	RtoTargetSeconds *int
	RpoTargetSeconds *int
	// WalgManagedBy toggles whether the agent's /etc/pgbelaycrew/walg.json
	// is operator-owned or fully rendered by the console. Allowed values
	// are "operator" (today's default) and "console" (the dispatcher
	// emits walg_file and the agent overwrites on every policy.apply).
	WalgManagedBy *string
}

// Update applies a non-derived-field patch.
func (s *Store) Update(ctx context.Context, id uuid.UUID, in UpdateInput) (*domain.Cluster, error) {
	const q = `
		UPDATE clusters SET
			name = COALESCE($2, name),
			description = COALESCE($3, description),
			criticality = COALESCE($4::criticality_kind, criticality),
			rto_target_seconds = COALESCE($5, rto_target_seconds),
			rpo_target_seconds = COALESCE($6, rpo_target_seconds),
			walg_managed_by = COALESCE($7, walg_managed_by)
		WHERE id = $1 AND deleted_at IS NULL
	`
	tag, err := s.pool.Exec(ctx, q, id, in.Name, in.Description, in.Criticality, in.RtoTargetSeconds, in.RpoTargetSeconds, in.WalgManagedBy)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, id)
}

// SoftDelete marks the cluster as deleted (effective only after approvals).
func (s *Store) SoftDelete(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE clusters SET deleted_at = now() WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetPendingDeletion records the deletion-request payload alongside the row.
func (s *Store) SetPendingDeletion(ctx context.Context, id uuid.UUID, pd *domain.ClusterDeletionRequest) error {
	if pd == nil {
		_, err := s.pool.Exec(ctx, `UPDATE clusters SET pending_deletion = NULL WHERE id = $1`, id)
		return err
	}
	body, err := json.Marshal(pd)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE clusters SET pending_deletion = $2 WHERE id = $1 AND deleted_at IS NULL`, id, body)
	return err
}

// itoa is a tiny helper for inline placeholder generation.
func itoa(i int) string { return strconv.Itoa(i) }
