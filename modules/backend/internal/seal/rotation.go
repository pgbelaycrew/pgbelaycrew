// SPDX-License-Identifier: AGPL-3.0-or-later
package seal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/pgbelaycrew/console/internal/audit"
	pgbccrypto "github.com/pgbelaycrew/console/internal/crypto"
)

// RotationKind distinguishes a graceful rotation from a forced revoke.
type RotationKind string

const (
	RotationRotate RotationKind = "rotate"
	RotationRevoke RotationKind = "revoke"
)

// Rotation is the non-secret view of a master_key_rotations row.
type Rotation struct {
	ID          uuid.UUID    `json:"id"`
	FromVersion uint8        `json:"fromVersion"`
	ToVersion   *uint8       `json:"toVersion,omitempty"`
	Kind        RotationKind `json:"kind"`
	State       string       `json:"state"`
	InitiatedBy string       `json:"initiatedBy"`
	ApprovalID  *uuid.UUID   `json:"approvalId,omitempty"`
	Reason      string       `json:"reason,omitempty"`
	TotalBlobs  int          `json:"totalBlobs"`
	DoneBlobs   int          `json:"doneBlobs"`
	LastError   string       `json:"lastError,omitempty"`
	StartedAt   time.Time    `json:"startedAt"`
	ApprovedAt  *time.Time   `json:"approvedAt,omitempty"`
	FinishedAt  *time.Time   `json:"finishedAt,omitempty"`
}

// rotationTables enumerates every encrypted column whose blob is
// wrapped directly under the master key. Per-row DEKs (storage backend
// credentials) are wrapped under the master key in `dek_wrapped`; the
// `encrypted_blob` itself is sealed under that DEK and does NOT need
// re-encryption when the master key rotates.
type rotationTable struct {
	table  string
	pk     string
	column string
}

var rotationTables = []rotationTable{
	{"webhook_destinations", "id", "secret_encrypted"},
	{"pki_ca", "id", "private_key_encrypted"},
	{"attestation_signing_keys", "id", "private_key_encrypted"},
	{"storage_credentials", "id", "dek_wrapped"},
	// storage_libsodium_keys.dek_wrapped is also wrapped directly under
	// the master key (storage.Store.SetLibsodiumKey: seal.Encrypt(dek)),
	// so it must be re-wrapped on a master-key rotation. Omitting it
	// would leave the libsodium key undecryptable after a revoke (F3).
	{"storage_libsodium_keys", "storage_backend_id", "dek_wrapped"},
}

// rotationLockKey mirrors pki.rotationLockKey — both rotation engines
// race for the same advisory-lock slot so a master-key rotation cannot
// run concurrently with a CA rollover (both touch pki_ca rows). Session
// and transaction advisory locks share one lock space, so the seal
// side's session-level lock (held across the whole rotation, including
// the re-encryption sweep) still mutually excludes the CA side's
// xact-scoped lock. Released via pg_advisory_unlock on the same
// connection once the rotation reaches a terminal state.
const rotationLockKey int64 = 0x70674243414C4F43 // "pgBCALOC"

// BeginRotation creates a master_key_rotations row in 'pending' state.
// The actual master-key generation and re-wrap happen at Execute time
// — we don't want to commit to a new key until two admins have agreed
// to the rotation.
func (m *Manager) BeginRotation(ctx context.Context, kind RotationKind, initiatedBy, reason string) (uuid.UUID, error) {
	if kind != RotationRotate && kind != RotationRevoke {
		return uuid.Nil, errors.New("kind must be 'rotate' or 'revoke'")
	}
	m.mu.RLock()
	from := m.activeVersion
	state := m.state
	m.mu.RUnlock()
	if from == 0 || state != StateUnsealed {
		return uuid.Nil, errors.New("system must be unsealed to start a rotation")
	}

	id := uuid.New()
	const ins = `
		INSERT INTO master_key_rotations (id, from_version, kind, state, initiated_by, reason)
		VALUES ($1, $2, $3, 'pending', $4, NULLIF($5, ''))
	`
	if _, err := m.pool.Exec(ctx, ins, id, int(from), string(kind), initiatedBy, reason); err != nil {
		// Hits master_key_rotations_one_in_flight if another rotation is
		// pending/approved/running.
		return uuid.Nil, fmt.Errorf("create rotation: %w", err)
	}
	return id, nil
}

// AttachApproval links an approval_requests id to a rotation. Called by
// the rotation HTTP handler after it opens the approval row.
func (m *Manager) AttachApproval(ctx context.Context, rotationID, approvalID uuid.UUID) error {
	_, err := m.pool.Exec(ctx,
		`UPDATE master_key_rotations SET approval_id = $2 WHERE id = $1`,
		rotationID, approvalID,
	)
	return err
}

// MarkApproved transitions a rotation from 'pending' to 'approved'.
// Called from the approval engine callback.
func (m *Manager) MarkApproved(ctx context.Context, rotationID uuid.UUID) error {
	_, err := m.pool.Exec(ctx,
		`UPDATE master_key_rotations SET state = 'approved', approved_at = now()
		 WHERE id = $1 AND state = 'pending'`,
		rotationID,
	)
	return err
}

// ExecuteRotation runs after approval. It generates the new master key,
// wraps it under password, writes it as a new master_keys row, demotes
// the previous active version to 'retired' (or 'compromised' for
// revoke), then walks every encrypted blob in the database and
// re-wraps it under the new key. The function is synchronous — callers
// run it in a background goroutine and poll the rotation row for
// progress.
func (m *Manager) ExecuteRotation(ctx context.Context, rotationID uuid.UUID, password string) error {
	if password == "" {
		return errors.New("password is required")
	}

	var rot Rotation
	if err := m.pool.QueryRow(ctx, `
		SELECT id, from_version, kind, state, initiated_by, COALESCE(reason, '')
		FROM master_key_rotations WHERE id = $1
	`, rotationID).Scan(
		&rot.ID, &rot.FromVersion, &rot.Kind, &rot.State, &rot.InitiatedBy, &rot.Reason,
	); err != nil {
		return fmt.Errorf("load rotation: %w", err)
	}
	if rot.State != "approved" {
		return fmt.Errorf("rotation is in state %q; need 'approved'", rot.State)
	}

	// Cross-rotation interlock with the CA rotation engine. We hold a
	// SESSION-level advisory lock on a dedicated pooled connection for
	// the entire rotation lifecycle — including the long runReEncryption
	// sweep — so a CA rollover cannot race the master-key sweep over the
	// same pki_ca rows. A tx-scoped lock would be released at the early
	// commit below, leaving the sweep unprotected (F2). The lock and the
	// matching unlock MUST use the same connection.
	lockConn, err := m.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire rotation lock conn: %w", err)
	}
	defer lockConn.Release()
	var got bool
	if err := lockConn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock($1)`, rotationLockKey,
	).Scan(&got); err != nil {
		return err
	}
	if !got {
		return errors.New("another rotation is in flight (master-key or CA); retry once it completes")
	}
	defer func() {
		// Best-effort release on the same connection before it returns to
		// the pool. Use a fresh context so a cancelled ctx still unlocks.
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = lockConn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, rotationLockKey)
	}()

	// Generate the new master key + new KDF params.
	newKey := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, newKey); err != nil {
		return err
	}
	defer Zero(newKey)

	params, err := DefaultArgon2idParams()
	if err != nil {
		return err
	}
	kek, err := DeriveKEK(password, params)
	if err != nil {
		return err
	}
	defer Zero(kek)

	wrapped, err := pgbccrypto.Encrypt(kek, newKey)
	if err != nil {
		return fmt.Errorf("wrap new master key: %w", err)
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return err
	}

	// Persist the new version + transition states atomically.
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var newVer int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(version), 0) + 1 FROM master_keys`,
	).Scan(&newVer); err != nil {
		return err
	}
	if newVer > 255 {
		return errors.New("master key version exhausted (255 max for the 1-byte envelope field)")
	}

	prevStatus := "retired"
	if rot.Kind == RotationRevoke {
		prevStatus = "compromised"
	}
	if _, err := tx.Exec(ctx,
		`UPDATE master_keys SET status = $2, retired_at = now() WHERE version = $1`,
		int(rot.FromVersion), prevStatus,
	); err != nil {
		return fmt.Errorf("demote v%d: %w", rot.FromVersion, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO master_keys (version, wrapped_key, kdf_alg, kdf_params, status, created_by, reason)
		VALUES ($1, $2, 'argon2id', $3::jsonb, 'active', $4, $5)
	`, newVer, wrapped, paramsJSON, rot.InitiatedBy, fmt.Sprintf("%s of v%d: %s", rot.Kind, rot.FromVersion, rot.Reason)); err != nil {
		return fmt.Errorf("insert v%d: %w", newVer, err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE master_key_rotations SET to_version = $2, state = 'running', started_at = now() WHERE id = $1`,
		rotationID, newVer,
	); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// Load the new key into in-memory state and switch active version.
	m.mu.Lock()
	keyCopy := make([]byte, 32)
	copy(keyCopy, newKey)
	m.keys[uint8(newVer)] = keyCopy //nolint:gosec // bounded by newVer > 255 check above
	m.activeVersion = uint8(newVer) //nolint:gosec // bounded by newVer > 255 check above
	m.mu.Unlock()

	if m.audit != nil {
		// Log (don't return) on failure: the new master key is already
		// committed and active at this point, so aborting the rotation here
		// would be worse than a missing audit row. Surface it at error
		// level with full context so it can be reconciled (F12).
		if err := m.audit.Append(ctx, audit.Entry{
			Actor:        rot.InitiatedBy,
			Action:       fmt.Sprintf("master_key.%s.executing", rot.Kind),
			ResourceType: "master_key",
			Status:       "info",
			Details: map[string]any{
				"rotation_id":  rotationID.String(),
				"from_version": rot.FromVersion,
				"to_version":   newVer,
				"reason":       rot.Reason,
			},
		}); err != nil && m.logger != nil {
			m.logger.Error("seal: audit append failed",
				"action", fmt.Sprintf("master_key.%s.executing", rot.Kind),
				"rotation_id", rotationID.String(), "err", err)
		}
	}

	// Re-encrypt every blob under the new key. We track progress in
	// master_key_rotations.done_blobs so the UI can render a live bar.
	if err := m.runReEncryption(ctx, rotationID, uint8(newVer)); err != nil { //nolint:gosec // bounded by newVer > 255 check above
		_, _ = m.pool.Exec(ctx,
			`UPDATE master_key_rotations SET state = 'failed', last_error = $2, finished_at = now() WHERE id = $1`,
			rotationID, err.Error(),
		)
		return err
	}

	// Revoke: the old version is forensically purged — wrapped_key is
	// overwritten with empty bytes (see master_keys_purged_has_no_key
	// constraint) and the in-memory copy is zeroed. Before purging, do a
	// final re-scan for any blob still stamped with the old key version.
	// A blob that escaped the sweep (e.g. a concurrent insert, or an
	// encrypted column missing from rotationTables) would become
	// permanently undecryptable once the old key is gone — so we refuse
	// to purge and fail the rotation instead (F3). The cross-rotation
	// advisory lock is still held here, but new application writes are
	// not blocked, so this re-scan is the backstop.
	if rot.Kind == RotationRevoke {
		if n, where, err := m.countOldVersionBlobs(ctx, rot.FromVersion); err != nil {
			_, _ = m.pool.Exec(ctx,
				`UPDATE master_key_rotations SET state = 'failed', last_error = $2, finished_at = now() WHERE id = $1`,
				rotationID, err.Error(),
			)
			return err
		} else if n > 0 {
			rescanErr := fmt.Errorf("refusing to purge v%d: %d blob(s) still encrypted under it (%s); aborting before data loss", rot.FromVersion, n, where)
			_, _ = m.pool.Exec(ctx,
				`UPDATE master_key_rotations SET state = 'failed', last_error = $2, finished_at = now() WHERE id = $1`,
				rotationID, rescanErr.Error(),
			)
			return rescanErr
		}
		if _, err := m.pool.Exec(ctx,
			`UPDATE master_keys SET status = 'purged', purged_at = now(), wrapped_key = ''::bytea WHERE version = $1`,
			int(rot.FromVersion),
		); err != nil {
			return fmt.Errorf("purge v%d: %w", rot.FromVersion, err)
		}
		m.mu.Lock()
		if k, ok := m.keys[rot.FromVersion]; ok {
			Zero(k)
			delete(m.keys, rot.FromVersion)
		}
		m.mu.Unlock()
	}

	if _, err := m.pool.Exec(ctx,
		`UPDATE master_key_rotations SET state = 'completed', finished_at = now() WHERE id = $1`,
		rotationID,
	); err != nil {
		return err
	}

	if m.audit != nil {
		// The rotation is already persisted as 'completed'; a failed audit
		// append must not turn that into a returned error (F12). Log it.
		if err := m.audit.Append(ctx, audit.Entry{
			Actor:        rot.InitiatedBy,
			Action:       fmt.Sprintf("master_key.%s.completed", rot.Kind),
			ResourceType: "master_key",
			Status:       "info",
			Details:      map[string]any{"rotation_id": rotationID.String(), "from_version": rot.FromVersion, "to_version": newVer},
		}); err != nil && m.logger != nil {
			m.logger.Error("seal: audit append failed",
				"action", fmt.Sprintf("master_key.%s.completed", rot.Kind),
				"rotation_id", rotationID.String(), "err", err)
		}
	}
	return nil
}

// countOldVersionBlobs re-scans every rotation table for blobs still
// stamped with the given master-key version. The envelope header is
// [fmt][key_version], so the version is byte offset 1 of the blob and
// can be matched in SQL via get_byte() without decrypting. Returns the
// total count and the first table.column that still has matches (for a
// helpful error message). Used by the revoke path as a final guard
// before the old key is irreversibly purged (F3).
func (m *Manager) countOldVersionBlobs(ctx context.Context, oldVersion uint8) (int, string, error) {
	var total int
	var firstWhere string
	for _, t := range rotationTables {
		var n int
		// octet_length >= 2 guards get_byte against short/zero-length blobs.
		q := fmt.Sprintf(
			`SELECT COUNT(*) FROM %s WHERE %s IS NOT NULL AND octet_length(%s) >= 2 AND get_byte(%s, 1) = $1`,
			t.table, t.column, t.column, t.column,
		)
		if err := m.pool.QueryRow(ctx, q, int(oldVersion)).Scan(&n); err != nil {
			return 0, "", fmt.Errorf("re-scan %s.%s: %w", t.table, t.column, err)
		}
		if n > 0 && firstWhere == "" {
			firstWhere = t.table + "." + t.column
		}
		total += n
	}
	return total, firstWhere, nil
}

func (m *Manager) runReEncryption(ctx context.Context, rotationID uuid.UUID, toVersion uint8) error {
	var total int
	for _, t := range rotationTables {
		var n int
		if err := m.pool.QueryRow(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s IS NOT NULL AND octet_length(%s) > 0`, t.table, t.column, t.column),
		).Scan(&n); err != nil {
			return fmt.Errorf("count %s: %w", t.table, err)
		}
		total += n
	}
	if _, err := m.pool.Exec(ctx,
		`UPDATE master_key_rotations SET total_blobs = $2 WHERE id = $1`,
		rotationID, total,
	); err != nil {
		return err
	}

	for _, t := range rotationTables {
		if err := m.reEncryptTable(ctx, rotationID, t, toVersion); err != nil {
			return fmt.Errorf("re-encrypt %s: %w", t.table, err)
		}
	}
	return nil
}

func (m *Manager) reEncryptTable(ctx context.Context, rotationID uuid.UUID, t rotationTable, toVersion uint8) error {
	rows, err := m.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s, %s FROM %s WHERE %s IS NOT NULL AND octet_length(%s) > 0`,
			t.pk, t.column, t.table, t.column, t.column),
	)
	if err != nil {
		return err
	}
	type job struct {
		pk   uuid.UUID
		blob []byte
	}
	jobs := []job{}
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.pk, &j.blob); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, j := range jobs {
		// Skip blobs already stamped with the target version.
		if v, ok := pgbccrypto.EnvelopeKeyVersion(j.blob); ok && v == toVersion {
			continue
		}
		plaintext, err := m.Decrypt(j.blob)
		if err != nil {
			return fmt.Errorf("%s pk=%s decrypt: %w", t.table, j.pk, err)
		}
		newBlob, err := m.EncryptForVersion(toVersion, plaintext)
		Zero(plaintext)
		if err != nil {
			return fmt.Errorf("%s pk=%s re-encrypt: %w", t.table, j.pk, err)
		}
		if _, err := m.pool.Exec(ctx,
			fmt.Sprintf(`UPDATE %s SET %s = $2 WHERE %s = $1`, t.table, t.column, t.pk),
			j.pk, newBlob,
		); err != nil {
			return fmt.Errorf("%s pk=%s update: %w", t.table, j.pk, err)
		}
		if _, err := m.pool.Exec(ctx,
			`UPDATE master_key_rotations SET done_blobs = done_blobs + 1 WHERE id = $1`,
			rotationID,
		); err != nil {
			return err
		}
	}
	return nil
}

// GetRotation returns a single rotation row.
func (m *Manager) GetRotation(ctx context.Context, id uuid.UUID) (*Rotation, error) {
	const q = `
		SELECT id, from_version, to_version, kind, state, initiated_by,
		       approval_id, COALESCE(reason, ''),
		       total_blobs, done_blobs, COALESCE(last_error, ''),
		       started_at, approved_at, finished_at
		FROM master_key_rotations WHERE id = $1
	`
	r := &Rotation{}
	var fromVer int
	var toVer *int
	if err := m.pool.QueryRow(ctx, q, id).Scan(
		&r.ID, &fromVer, &toVer, &r.Kind, &r.State, &r.InitiatedBy,
		&r.ApprovalID, &r.Reason,
		&r.TotalBlobs, &r.DoneBlobs, &r.LastError,
		&r.StartedAt, &r.ApprovedAt, &r.FinishedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("rotation %s not found", id)
		}
		return nil, err
	}
	r.FromVersion = uint8(fromVer) //nolint:gosec // master_keys.version is constrained to [0,255]
	if toVer != nil {
		v := uint8(*toVer) //nolint:gosec // master_keys.version is constrained to [0,255]
		r.ToVersion = &v
	}
	return r, nil
}

// ListRotations returns every rotation in newest-first order. Used by
// the UI's "history" panel and by the worker on boot to detect crashed
// in-flight rotations (state='running' with stale started_at).
func (m *Manager) ListRotations(ctx context.Context) ([]Rotation, error) {
	// Single projection rather than SELECT id + GetRotation-per-row (WP10).
	rows, err := m.pool.Query(ctx, `
		SELECT id, from_version, to_version, kind, state, initiated_by,
		       approval_id, COALESCE(reason, ''),
		       total_blobs, done_blobs, COALESCE(last_error, ''),
		       started_at, approved_at, finished_at
		FROM master_key_rotations ORDER BY started_at DESC LIMIT 50
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rotation{}
	for rows.Next() {
		r := Rotation{}
		var fromVer int
		var toVer *int
		if err := rows.Scan(
			&r.ID, &fromVer, &toVer, &r.Kind, &r.State, &r.InitiatedBy,
			&r.ApprovalID, &r.Reason,
			&r.TotalBlobs, &r.DoneBlobs, &r.LastError,
			&r.StartedAt, &r.ApprovedAt, &r.FinishedAt,
		); err != nil {
			return nil, err
		}
		r.FromVersion = uint8(fromVer) //nolint:gosec // version constrained to [0,255]
		if toVer != nil {
			v := uint8(*toVer) //nolint:gosec // version constrained to [0,255]
			r.ToVersion = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
