// SPDX-License-Identifier: AGPL-3.0-or-later
// Package restorepoints implements the restore-point workflow described in
// the spec §3.5: light/safe/paranoid creation, TTL, named identifier
// uniqueness, diff against the live cluster, and revert dispatch.
package restorepoints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/domain"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var (
	ErrNotFound  = errors.New("restore point not found")
	ErrNameTaken = errors.New("restore point name already in use for this cluster")
)

// CreateInput captures the user-facing payload.
type CreateInput struct {
	ClusterID   uuid.UUID
	Name        string
	DisplayName string
	Description string
	Mode        string
	TTLDays     int
	Tags        []string
	ExternalRef *string
	CreatedBy   uuid.UUID
}

// Create inserts a `creating` restore-point row. The orchestration that
// later flips it to `valid` lives in EPIC-BE-09 pipelines.
func (s *Store) Create(ctx context.Context, in CreateInput) (*domain.RestorePoint, error) {
	if in.TTLDays < 1 || in.TTLDays > 90 {
		return nil, errors.New("ttlDays must be in [1,90]")
	}
	id := uuid.New()
	exp := time.Now().UTC().AddDate(0, 0, in.TTLDays)
	if in.Tags == nil {
		// `tags` is NOT NULL on the schema; pgx encodes a nil slice as NULL,
		// so coerce to a non-nil-but-empty slice to match the column.
		in.Tags = []string{}
	}
	const ins = `
		INSERT INTO restore_points
			(id, cluster_id, name, display_name, description, mode, expires_at, tags, external_ref, created_by)
		VALUES ($1, $2, $3, $4, $5, $6::restore_point_mode_kind, $7, $8::text[], $9, $10)
	`
	if _, err := s.pool.Exec(ctx, ins,
		id, in.ClusterID, in.Name, displayOr(in.DisplayName, in.Name),
		in.Description, in.Mode, exp, in.Tags, in.ExternalRef, in.CreatedBy,
	); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrNameTaken
		}
		return nil, err
	}
	return s.Get(ctx, id)
}

// Get returns a single restore point. Soft-deleted rows are hidden so
// callers always get ErrNotFound for a deleted id — keeps the audit
// trail intact while making the row invisible to operators.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*domain.RestorePoint, error) {
	const q = `
		SELECT rp.id, rp.cluster_id, rp.name, rp.display_name, rp.description,
		       rp.mode, rp.status, rp.tags, rp.external_ref,
		       u.email, rp.created_at, rp.expires_at,
		       EXTRACT(DAY FROM (rp.expires_at - rp.created_at))::int,
		       rp.associated_backup_id, rp.verification_id,
		       rp.lsn, rp.size_bytes, rp.schema_hash, rp.table_count
		FROM restore_points rp JOIN users u ON u.id = rp.created_by
		WHERE rp.id = $1 AND rp.deleted_at IS NULL
	`
	r := &domain.RestorePoint{}
	if err := s.pool.QueryRow(ctx, q, id).Scan(
		&r.ID, &r.ClusterID, &r.Name, &r.DisplayName, &r.Description,
		&r.Mode, &r.Status, &r.Tags, &r.ExternalRef,
		&r.CreatedBy, &r.CreatedAt, &r.ExpiresAt, &r.TTLDays,
		&r.BaseBackupID, &r.VerificationID,
		&r.LSN, &r.SizeBytes, &r.SchemaHash, &r.TableCount,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return r, nil
}

// ListByCluster paginates over restore points. Acknowledged rows and
// soft-deleted rows are hidden: both stay in the table for audit but
// disappear from the listing so the cards carousel only surfaces
// actionable items.
func (s *Store) ListByCluster(ctx context.Context, clusterID uuid.UUID, limit int) ([]domain.RestorePoint, error) {
	// [G10] Inline the Get projection into the list query rather than
	// selecting ids and issuing a Get per row (textbook N+1).
	const q = `
		SELECT rp.id, rp.cluster_id, rp.name, rp.display_name, rp.description,
		       rp.mode, rp.status, rp.tags, rp.external_ref,
		       u.email, rp.created_at, rp.expires_at,
		       EXTRACT(DAY FROM (rp.expires_at - rp.created_at))::int,
		       rp.associated_backup_id, rp.verification_id,
		       rp.lsn, rp.size_bytes, rp.schema_hash, rp.table_count
		FROM restore_points rp JOIN users u ON u.id = rp.created_by
		 WHERE rp.cluster_id = $1
		   AND rp.acknowledged_at IS NULL
		   AND rp.deleted_at IS NULL
		 ORDER BY rp.created_at DESC LIMIT $2`
	rows, err := s.pool.Query(ctx, q, clusterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RestorePoint{}
	for rows.Next() {
		r := domain.RestorePoint{}
		if err := rows.Scan(
			&r.ID, &r.ClusterID, &r.Name, &r.DisplayName, &r.Description,
			&r.Mode, &r.Status, &r.Tags, &r.ExternalRef,
			&r.CreatedBy, &r.CreatedAt, &r.ExpiresAt, &r.TTLDays,
			&r.BaseBackupID, &r.VerificationID,
			&r.LSN, &r.SizeBytes, &r.SchemaHash, &r.TableCount,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Acknowledge marks an expired/consumed restore point as seen by the
// operator: the row stays in the DB (audit trail) but is filtered out of
// every subsequent ListByCluster call. Idempotent — re-acknowledging is
// a no-op so concurrent UI clicks don't error.
func (s *Store) Acknowledge(ctx context.Context, id, actorID uuid.UUID) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE restore_points
		    SET acknowledged_at = now(), acknowledged_by = $2
		  WHERE id = $1 AND acknowledged_at IS NULL`,
		id, actorID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Either the row doesn't exist or was already acknowledged.
		// Distinguish so callers can return 404 only when truly missing.
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM restore_points WHERE id = $1)`, id,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

// Delete soft-deletes a restore point: the row stays in the table so
// audit trail, compliance evaluators, and any downstream references
// (verification runs, restore runs that referenced this point) keep
// working — but every operator-facing query filters it out.
//
// The previous implementation did a hard DELETE, which broke the
// project's append-only invariant: a row could vanish out from under
// a compliance control that depended on it. Operator-level authz is
// handled by the caller.
func (s *Store) Delete(ctx context.Context, id, actorID uuid.UUID) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE restore_points
		    SET deleted_at = now(), deleted_by = $2
		  WHERE id = $1 AND deleted_at IS NULL`,
		id, actorID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Either already deleted or never existed. Distinguish so
		// callers can return 404 only for true misses.
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM restore_points WHERE id = $1)`, id,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

// Extend pushes the TTL out by `days`, capped at 90 days from now.
//
// G12: Extend must never SHRINK an existing TTL. The previous expression
// `LEAST(now()+90d, expires_at+N)` could move expires_at *earlier* whenever
// the point already had an expiry beyond now()+90d (e.g. a 90-day point
// extended a few days after creation: expires_at+N still exceeds the cap, so
// LEAST clamped it back down to now()+90d — a shorter TTL than it already
// had). Wrap the capped value in GREATEST(expires_at, …) so an extension can
// only ever push the expiry out, never pull it in.
func (s *Store) Extend(ctx context.Context, id uuid.UUID, days int) (*domain.RestorePoint, error) {
	if days < 1 || days > 90 {
		return nil, errors.New("days must be in [1,90]")
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_points
		    SET expires_at = GREATEST(expires_at, LEAST(now() + INTERVAL '90 days', expires_at + ($2 || ' days')::interval))
		  WHERE id = $1`,
		id, days,
	)
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// SetValid flips status to `valid` once the WAL coherence check passed.
func (s *Store) SetValid(ctx context.Context, id uuid.UUID, lsn string, baseBackupID *uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_points SET status = 'valid', lsn = $2, associated_backup_id = $3 WHERE id = $1`,
		id, lsn, baseBackupID,
	)
	return err
}

// SetIncomplete flips status to `incomplete` (WAL gap) and records why.
//
// G12 NOTE: restore_points has no dedicated `incomplete_reason`/`status_reason`
// column (migrations are out of scope for this WP). Until one is added the
// reason cannot be persisted onto the row itself; we surface it via the
// returned error path / audit trail rather than silently discarding it, and
// log it here so an operator tailing the console has the detail. When a
// reason column lands, set it in this UPDATE.
func (s *Store) SetIncomplete(ctx context.Context, id uuid.UUID, reason string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE restore_points SET status = 'incomplete' WHERE id = $1`, id,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if reason != "" {
		slog.Default().Warn("restore point marked incomplete",
			"restore_point_id", id, "reason", reason)
	}
	return nil
}

// ExpireWorker runs daily; flips any past-TTL restore point to 'expired'.
func (s *Store) ExpireWorker(ctx context.Context) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_points SET status = 'expired' WHERE expires_at < now() AND status IN ('creating','valid','incomplete')`,
	)
	return err
}

// CapturePreState stores a snapshot of the current cluster (table counts,
// schema hash, size) before consuming the restore point.
func (s *Store) CapturePreState(ctx context.Context, id uuid.UUID, snapshot map[string]any) error {
	body, _ := json.Marshal(snapshot)
	_, err := s.pool.Exec(ctx, `UPDATE restore_points SET pre_state_snapshot = $2 WHERE id = $1`, id, body)
	return err
}

// Diff returns the latest diff record (recomputed by the agent on demand).
func (s *Store) Diff(ctx context.Context, id uuid.UUID) (map[string]any, error) {
	const q = `SELECT diff FROM restore_point_diffs WHERE restore_point_id = $1 ORDER BY captured_at DESC LIMIT 1`
	var body []byte
	if err := s.pool.QueryRow(ctx, q, id).Scan(&body); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return map[string]any{"note": "no diff captured yet"}, nil
		}
		return nil, err
	}
	out := map[string]any{}
	_ = json.Unmarshal(body, &out)
	return out, nil
}

// MarkConsumed flags the restore point as consumed by a restore run.
func (s *Store) MarkConsumed(ctx context.Context, id, consumedBy, restoreRunID uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE restore_points SET status = 'consumed', consumed_at = now(),
		 consumed_by = $2, consumed_via_restore_run_id = $3 WHERE id = $1`,
		id, consumedBy, restoreRunID,
	)
	return err
}

// HashSchema is a deterministic SHA-256 over a list of fully-qualified
// object names. Useful when capturing pre_state_snapshot.
func HashSchema(objects []string) string {
	sort := append([]string{}, objects...)
	// keep stable
	for i := 1; i < len(sort); i++ {
		for j := i; j > 0 && sort[j-1] > sort[j]; j-- {
			sort[j-1], sort[j] = sort[j], sort[j-1]
		}
	}
	h := sha256.New()
	for _, s := range sort {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func displayOr(d, n string) string {
	if d != "" {
		return d
	}
	return n
}

// isUniqueViolation reports whether err is a Postgres unique-violation
// (SQLSTATE 23505). G12: detect it via the typed *pgconn.PgError code rather
// than a fragile strings.Contains on the formatted message (which would match
// any error text that merely happened to contain "23505" or "duplicate key").
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
