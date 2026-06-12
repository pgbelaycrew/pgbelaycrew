// SPDX-License-Identifier: AGPL-3.0-or-later
// Package agents owns the CRUD on the `agents` table and the discovery
// snapshot. The actual gRPC stream lives in internal/grpc — this package is
// driver-agnostic.
package agents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// RevokePriorEnrollments soft-deletes any non-revoked rows that match
// the same physical host. Called by the enrollment handler before
// inserting a fresh row so workers' "latest primary by enrolled_at"
// lookup can't pick a dead row left behind by a re-enrollment.
//
// Match strategy:
//   - If machineID is non-empty: revoke prior rows with the *same*
//     machine_id in the cluster (preferred — survives hostname rename).
//   - Always also revoke prior rows with the same (cluster_id, hostname)
//     even if their machine_id differs. That covers the legacy-agent
//     case (NULL machine_id) and the "I reinstalled and reused the
//     hostname" case (the operator's mental model expects the old row
//     to retire).
func (s *Store) RevokePriorEnrollments(ctx context.Context, clusterID uuid.UUID, hostname, machineID string) ([]string, error) {
	var fingerprints []string
	collect := func(rows pgx.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var fp string
			if err := rows.Scan(&fp); err != nil {
				return err
			}
			fingerprints = append(fingerprints, fp)
		}
		return rows.Err()
	}
	if machineID != "" {
		rows, err := s.pool.Query(ctx,
			`UPDATE agents SET revoked_at = now()
			   WHERE cluster_id = $1 AND machine_id = $2 AND revoked_at IS NULL
			   RETURNING cert_fingerprint`,
			clusterID, machineID,
		)
		if err != nil {
			return nil, err
		}
		if err := collect(rows); err != nil {
			return nil, err
		}
	}
	rows, err := s.pool.Query(ctx,
		`UPDATE agents SET revoked_at = now()
		 WHERE cluster_id = $1 AND hostname = $2 AND revoked_at IS NULL
		 RETURNING cert_fingerprint`,
		clusterID, hostname,
	)
	if err != nil {
		return fingerprints, err
	}
	if err := collect(rows); err != nil {
		return fingerprints, err
	}
	return fingerprints, nil
}

var ErrNotFound = errors.New("agent not found")

// CreateOnEnrollment is invoked by the gRPC enrollment handshake once the
// agent presented a valid one-shot token. The cert fingerprint is the
// stable identity going forward.
//
// machineID may be empty (legacy agents); when present it's stored so a
// later re-enrollment from the same physical host is treated as a
// replacement instead of a fresh agent.
func (s *Store) CreateOnEnrollment(ctx context.Context, clusterID uuid.UUID, hostname, role, fingerprint, machineID string) (*domain.Agent, error) {
	id := uuid.New()
	var machineIDArg any
	if machineID != "" {
		machineIDArg = machineID
	} else {
		machineIDArg = nil
	}
	const q = `
		INSERT INTO agents (id, cluster_id, hostname, role, cert_fingerprint, status, machine_id)
		VALUES ($1, $2, $3, $4::agent_role_kind, $5, 'online', $6)
		RETURNING id, enrolled_at
	`
	var enrolledAt time.Time
	if err := s.pool.QueryRow(ctx, q, id, clusterID, hostname, role, fingerprint, machineIDArg).Scan(&id, &enrolledAt); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Get returns an agent by id.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*domain.Agent, error) {
	const q = `
		SELECT id, cluster_id, hostname, role, version, cert_fingerprint, status, last_seen_at, enrolled_at, COALESCE(machine_id, '')
		FROM agents WHERE id = $1
	`
	a := &domain.Agent{}
	if err := s.pool.QueryRow(ctx, q, id).Scan(
		&a.ID, &a.ClusterID, &a.Hostname, &a.Role, &a.Version,
		&a.Fingerprint, &a.Status, &a.LastSeenAt, &a.EnrolledAt, &a.MachineID,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return a, nil
}

// ListByCluster returns active (non-revoked) agents of a cluster.
// Revoked rows are kept for audit purposes but excluded from the API
// listing — the UI is meant to show "agents currently registered with
// this cluster", not the historical graveyard.
func (s *Store) ListByCluster(ctx context.Context, clusterID uuid.UUID) ([]domain.Agent, error) {
	const q = `
		SELECT id, cluster_id, hostname, role, version, cert_fingerprint, status, last_seen_at, enrolled_at, COALESCE(machine_id, '')
		FROM agents
		WHERE cluster_id = $1 AND revoked_at IS NULL
		ORDER BY enrolled_at
	`
	rows, err := s.pool.Query(ctx, q, clusterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Agent{}
	for rows.Next() {
		a := domain.Agent{}
		if err := rows.Scan(
			&a.ID, &a.ClusterID, &a.Hostname, &a.Role, &a.Version,
			&a.Fingerprint, &a.Status, &a.LastSeenAt, &a.EnrolledAt, &a.MachineID,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// UpdateHeartbeat refreshes `last_seen_at` and toggles status if needed.
func (s *Store) UpdateHeartbeat(ctx context.Context, id uuid.UUID) error {
	const q = `UPDATE agents SET last_seen_at = now(), status = 'online' WHERE id = $1`
	_, err := s.pool.Exec(ctx, q, id)
	return err
}

// UpdateRole persists the agent's freshly-observed Postgres role. Returns
// the previous role and a `changed` flag so the caller can decide whether
// to publish a transition event.
//
// The role column is bound to the agent_role_kind domain ('primary' |
// 'replica'); any other value is rejected at the DB layer.
func (s *Store) UpdateRole(ctx context.Context, id uuid.UUID, role string) (prev string, changed bool, err error) {
	var current string
	if err = s.pool.QueryRow(ctx, `SELECT role FROM agents WHERE id = $1`, id).Scan(&current); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, ErrNotFound
		}
		return "", false, err
	}
	if current == role {
		return current, false, nil
	}
	if _, err = s.pool.Exec(ctx,
		`UPDATE agents SET role = $2::agent_role_kind WHERE id = $1`, id, role,
	); err != nil {
		return current, false, err
	}
	return current, true, nil
}

// SetVersion records the agent's reported build version. Called from
// the gRPC Hello handshake so the Enrolled-agents UI doesn't show an
// empty cell for newly-connected agents. Empty `version` is a no-op
// (we'd rather keep the prior value than blank it).
func (s *Store) SetVersion(ctx context.Context, id uuid.UUID, version string) error {
	if version == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE agents SET version = $2 WHERE id = $1 AND version <> $2`,
		id, version,
	)
	return err
}

// SetStatus is used by the heartbeat watchdog to flip degraded / offline.
func (s *Store) SetStatus(ctx context.Context, id uuid.UUID, status string) error {
	_, err := s.pool.Exec(ctx, `UPDATE agents SET status = $2 WHERE id = $1`, id, status)
	return err
}

// Revoke marks the agent revoked and forces it offline. The PKI revocation
// is performed separately by the caller.
func (s *Store) Revoke(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE agents SET revoked_at = now(), status = 'offline' WHERE id = $1 AND revoked_at IS NULL`,
		id,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveDiscovery upserts the most recent discovery snapshot for an agent and
// pushes the relevant fields back to the cluster row.
func (s *Store) SaveDiscovery(ctx context.Context, agentID, clusterID uuid.UUID, pgVersion string, extensions []byte, settings []byte, dbSize int64, walLSN string, walAge int) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	const upsert = `
		INSERT INTO agent_discovery (agent_id, pg_version, extensions, pg_settings, db_size_bytes, wal_lsn, last_archived_wal_age_seconds)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (agent_id) DO UPDATE SET
			captured_at = now(),
			pg_version = EXCLUDED.pg_version,
			extensions = EXCLUDED.extensions,
			pg_settings = EXCLUDED.pg_settings,
			db_size_bytes = EXCLUDED.db_size_bytes,
			wal_lsn = EXCLUDED.wal_lsn,
			last_archived_wal_age_seconds = EXCLUDED.last_archived_wal_age_seconds
	`
	if _, err := tx.Exec(ctx, upsert, agentID, pgVersion, extensions, settings, dbSize, walLSN, walAge); err != nil {
		return err
	}
	const updCluster = `
		UPDATE clusters SET pg_version = $2, extensions = $3::jsonb, size_bytes = $4
		WHERE id = $1 AND deleted_at IS NULL
	`
	if _, err := tx.Exec(ctx, updCluster, clusterID, pgVersion, extensions, dbSize); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
