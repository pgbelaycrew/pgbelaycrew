// SPDX-License-Identifier: AGPL-3.0-or-later
// Package backups owns the policy + run lifecycle. The policy is versioned
// (every PUT creates v+1, marks the prior inactive); rollbacks reactivate a
// past version. Runs live in `backup_runs`; the agent reports progress and
// completion via gRPC, which is converted into status transitions here.
package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var (
	ErrNotFound        = errors.New("not found")
	ErrInUse           = errors.New("backup referenced by an in-flight run")
	ErrHasRestorePoint = errors.New("backup is referenced by a valid restore point")
)

// PolicyInput is the patch payload for PUT /policy.
type PolicyInput struct {
	StorageBackendID  uuid.UUID
	FullSchedule      string
	DeltaSchedule     *string
	RetentionDays     int
	RetentionMinFulls int
	Compression       string
	Encryption        bool
	WalgExtra         map[string]any
	Notes             string
	AppliedBy         uuid.UUID
}

// PutPolicy creates v+1 and marks it active. Older versions remain readable
// for the policy/history endpoint.
func (s *Store) PutPolicy(ctx context.Context, clusterID uuid.UUID, in PolicyInput) (*domain.Policy, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx,
		`UPDATE backup_policies SET active = false WHERE cluster_id = $1 AND active = true`, clusterID,
	); err != nil {
		return nil, err
	}
	var nextVersion int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(version), 0) + 1 FROM backup_policies WHERE cluster_id = $1`, clusterID,
	).Scan(&nextVersion); err != nil {
		return nil, err
	}
	id := uuid.New()
	walgExtra, _ := json.Marshal(in.WalgExtra)
	const ins = `
		INSERT INTO backup_policies
			(id, cluster_id, storage_backend_id, full_schedule, delta_schedule,
			 retention_days, retention_min_fulls, compression, encryption_enabled,
			 walg_extra, version, active, applied_by, notes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,true,$12,$13)
	`
	if _, err := tx.Exec(ctx, ins,
		id, clusterID, in.StorageBackendID,
		in.FullSchedule, in.DeltaSchedule,
		in.RetentionDays, in.RetentionMinFulls,
		in.Compression, in.Encryption,
		walgExtra, nextVersion, in.AppliedBy, in.Notes,
	); err != nil {
		return nil, err
	}
	// Cache fields on cluster row used by /clusters list & cards.
	if _, err := tx.Exec(ctx,
		`UPDATE clusters SET schedule_cron = $2, storage_backend_id = $3 WHERE id = $1`,
		clusterID, in.FullSchedule, in.StorageBackendID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetActivePolicy(ctx, clusterID)
}

// GetActivePolicy returns the version=active row.
func (s *Store) GetActivePolicy(ctx context.Context, clusterID uuid.UUID) (*domain.Policy, error) {
	const q = `
		SELECT bp.cluster_id, bp.version, bp.full_schedule, bp.delta_schedule,
		       bp.retention_days, bp.retention_min_fulls, bp.compression,
		       bp.encryption_enabled, bp.applied_at, u.email, COALESCE(bp.notes, '')
		FROM backup_policies bp
		JOIN users u ON u.id = bp.applied_by
		WHERE bp.cluster_id = $1 AND bp.active = true
	`
	p := &domain.Policy{ClusterID: clusterID}
	if err := s.pool.QueryRow(ctx, q, clusterID).Scan(
		&p.ClusterID, &p.Version, &p.FullSchedule, &p.DeltaSchedule,
		&p.RetentionDays, &p.RetentionMinFulls, &p.Compression,
		&p.Encryption, &p.AppliedAt, &p.AppliedBy, &p.Notes,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

// History returns every version, newest first.
func (s *Store) History(ctx context.Context, clusterID uuid.UUID) ([]domain.Policy, error) {
	const q = `
		SELECT bp.cluster_id, bp.version, bp.full_schedule, bp.delta_schedule,
		       bp.retention_days, bp.retention_min_fulls, bp.compression,
		       bp.encryption_enabled, bp.applied_at, u.email, COALESCE(bp.notes, '')
		FROM backup_policies bp
		JOIN users u ON u.id = bp.applied_by
		WHERE bp.cluster_id = $1 ORDER BY bp.version DESC
	`
	rows, err := s.pool.Query(ctx, q, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Policy{}
	for rows.Next() {
		p := domain.Policy{}
		if err := rows.Scan(
			&p.ClusterID, &p.Version, &p.FullSchedule, &p.DeltaSchedule,
			&p.RetentionDays, &p.RetentionMinFulls, &p.Compression,
			&p.Encryption, &p.AppliedAt, &p.AppliedBy, &p.Notes,
		); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// RollbackTo reactivates an old version (creates a new row that copies the
// target version's settings to keep the audit trail linear).
func (s *Store) RollbackTo(ctx context.Context, clusterID uuid.UUID, targetVersion int, appliedBy uuid.UUID) (*domain.Policy, error) {
	const q = `
		SELECT storage_backend_id, full_schedule, delta_schedule, retention_days,
		       retention_min_fulls, compression, encryption_enabled, walg_extra
		FROM backup_policies WHERE cluster_id = $1 AND version = $2
	`
	var (
		storageID         uuid.UUID
		fullSchedule      string
		deltaSchedule     *string
		retentionDays     int
		retentionMinFulls int
		compression       string
		encryption        bool
		walgExtraJSON     []byte
	)
	if err := s.pool.QueryRow(ctx, q, clusterID, targetVersion).Scan(
		&storageID, &fullSchedule, &deltaSchedule,
		&retentionDays, &retentionMinFulls, &compression, &encryption, &walgExtraJSON,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("version %d not found: %w", targetVersion, ErrNotFound)
		}
		return nil, err
	}
	walgExtra := map[string]any{}
	_ = json.Unmarshal(walgExtraJSON, &walgExtra)
	return s.PutPolicy(ctx, clusterID, PolicyInput{
		StorageBackendID:  storageID,
		FullSchedule:      fullSchedule,
		DeltaSchedule:     deltaSchedule,
		RetentionDays:     retentionDays,
		RetentionMinFulls: retentionMinFulls,
		Compression:       compression,
		Encryption:        encryption,
		WalgExtra:         walgExtra,
		AppliedBy:         appliedBy,
		Notes:             fmt.Sprintf("rollback to v%d", targetVersion),
	})
}
