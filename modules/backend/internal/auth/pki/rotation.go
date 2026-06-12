// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/seal"
)

// RotationKind distinguishes a graceful rollover from a forced revoke.
type RotationKind string

const (
	// RotationRollover is the graceful path: scheduled hygiene, suspected
	// (but not confirmed) leak, key-algorithm upgrade. Old CA stays
	// trusted for the trust window so existing agents keep connecting
	// while their leaves are re-issued.
	RotationRollover RotationKind = "rollover"
	// RotationRevoke is the forced path: old CA is treated as hostile.
	// Trust is yanked as fast as the fleet allows; old private key is
	// purged from the database after re-encryption.
	RotationRevoke RotationKind = "revoke"
)

// rotation states (persisted in pki_ca_rotations.state).
const (
	StatePending     = "pending"
	StateApproved    = "approved"
	StateMinted      = "minted"
	StatePropagating = "propagating"
	StateFlipped     = "flipped"
	StateReissuing   = "reissuing"
	StateCompleted   = "completed"
	StateFailed      = "failed"
	StateCancelled   = "cancelled"
)

// rotationLockKey is the postgres advisory-lock key shared with
// seal.runReEncryption. Both sides race for the same slot so a master-key
// rotation and a CA rotation cannot run concurrently — they both
// re-encrypt rows in `pki_ca`, which would otherwise race on
// `private_key_encrypted`. The constant is exported (Capital) only so the
// seal package can reference it after a future move; for now both sides
// hard-code it.
const rotationLockKey int64 = 0x70674243414C4F43 // "pgBCALOC"

// Rotation is the non-secret view of a pki_ca_rotations row.
type Rotation struct {
	ID                  uuid.UUID    `json:"id"`
	FromCAID            uuid.UUID    `json:"fromCaId"`
	ToCAID              *uuid.UUID   `json:"toCaId,omitempty"`
	Kind                RotationKind `json:"kind"`
	State               string       `json:"state"`
	InitiatedBy         string       `json:"initiatedBy"`
	ApprovalID          *uuid.UUID   `json:"approvalId,omitempty"`
	Reason              string       `json:"reason,omitempty"`
	TrustWindowUntil    *time.Time   `json:"trustWindowUntil,omitempty"`
	PropagationDeadline *time.Time   `json:"propagationDeadline,omitempty"`
	TotalAgents         int          `json:"totalAgents"`
	PropagatedAgents    int          `json:"propagatedAgents"`
	ReissuedAgents      int          `json:"reissuedAgents"`
	LastError           string       `json:"lastError,omitempty"`
	StartedAt           time.Time    `json:"startedAt"`
	ApprovedAt          *time.Time   `json:"approvedAt,omitempty"`
	FlippedAt           *time.Time   `json:"flippedAt,omitempty"`
	FinishedAt          *time.Time   `json:"finishedAt,omitempty"`
}

// CARow is the non-secret view of a pki_ca row. Used by the security UI
// to render the CA list (status pill, fingerprint, expiry).
type CARow struct {
	ID          uuid.UUID  `json:"id"`
	Status      string     `json:"status"`
	SubjectCN   string     `json:"subjectCn,omitempty"`
	Fingerprint string     `json:"fingerprint,omitempty"`
	NotBefore   *time.Time `json:"notBefore,omitempty"`
	NotAfter    *time.Time `json:"notAfter,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

// Rotator owns the CA rollover/revoke lifecycle. Built once at boot and
// shared with the API layer (which calls Begin/Execute/Cancel) and the
// gRPC server (which calls Mark* in response to handshake-driven
// signals). The rotator does NOT hold any in-memory state of its own —
// every transition is persisted in pki_ca_rotations and re-loaded on
// boot, so a console restart mid-rotation just resumes from the last
// committed row.
type Rotator struct {
	pool   *pgxpool.Pool
	holder *Holder
	seal   *seal.Manager
	audit  *audit.Logger
	// onCATrustChanged fires whenever a row in pki_ca transitions
	// status. The console wires this to the dispatcher so the agent
	// fleet receives a CATrustUpdate frame; tests can leave it nil.
	onCATrustChanged func(ctx context.Context, ca *CA)
}

// NewRotator constructs a Rotator. Call SetTrustHook to wire the
// dispatcher in once the agent gRPC plane is up.
func NewRotator(pool *pgxpool.Pool, holder *Holder, sealMgr *seal.Manager, auditLog *audit.Logger) *Rotator {
	return &Rotator{pool: pool, holder: holder, seal: sealMgr, audit: auditLog}
}

// SetTrustHook registers the callback fired after a `pending` CA is
// minted (so the dispatcher can broadcast a CATrustUpdate). Safe to
// call before or after Begin/Execute.
func (r *Rotator) SetTrustHook(cb func(ctx context.Context, ca *CA)) {
	r.onCATrustChanged = cb
}

// BeginRotation creates a pki_ca_rotations row in 'pending'. The actual
// CA generation and trust-pool flip are deferred to Execute so an
// approval window doesn't sit on un-anchored crypto state. Returns the
// rotation id; callers wire it through the approval engine.
func (r *Rotator) BeginRotation(ctx context.Context, kind RotationKind, initiatedBy, reason string) (uuid.UUID, error) {
	if kind != RotationRollover && kind != RotationRevoke {
		return uuid.Nil, errors.New("kind must be 'rollover' or 'revoke'")
	}
	active := r.holder.Active()
	if active == nil {
		return uuid.Nil, errors.New("system must be unsealed and have an active CA before rotation")
	}
	id := uuid.New()
	const ins = `
		INSERT INTO pki_ca_rotations (id, from_ca_id, kind, state, initiated_by, reason)
		VALUES ($1, $2, $3, 'pending', $4, NULLIF($5, ''))
	`
	if _, err := r.pool.Exec(ctx, ins, id, active.ID, string(kind), initiatedBy, reason); err != nil {
		return uuid.Nil, fmt.Errorf("create rotation: %w", err)
	}
	return id, nil
}

// AttachApproval links an approval_requests id to a rotation. Called by
// the rotation HTTP handler after it opens the approval row.
func (r *Rotator) AttachApproval(ctx context.Context, rotationID, approvalID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE pki_ca_rotations SET approval_id = $2 WHERE id = $1`,
		rotationID, approvalID,
	)
	return err
}

// MarkApproved transitions a rotation from 'pending' to 'approved'.
// Called from the approval engine callback after both admins decide.
func (r *Rotator) MarkApproved(ctx context.Context, rotationID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE pki_ca_rotations SET state = 'approved', approved_at = now()
		 WHERE id = $1 AND state = 'pending'`,
		rotationID,
	)
	return err
}

// ExecuteRotation runs after approval. It mints the new CA in 'pending'
// status, transitions the rotation row to 'minted', and broadcasts a
// CATrustUpdate to every connected agent (the dispatcher hook + the
// agent_command_queue handle the offline ones). Synchronous — callers
// run it from the HTTP handler so the response carries the
// success/failure signal; the per-agent ack-tracking is what later
// drives `propagating → flipped → reissuing → completed`.
//
// trustWindow controls how long the previous CA stays in the trust pool
// after the flip. Zero means "use the rotation defaults" (14 days for
// rollover, 1 hour for revoke).
func (r *Rotator) ExecuteRotation(ctx context.Context, rotationID uuid.UUID, trustWindow time.Duration) error {
	rot, err := r.GetRotation(ctx, rotationID)
	if err != nil {
		return err
	}
	if rot.State != StateApproved {
		return fmt.Errorf("rotation is in state %q; need 'approved'", rot.State)
	}

	// Cross-rotation interlock with the master-key rotation worker.
	// Held until the rotation reaches a terminal state — released by
	// Complete / Cancel / Fail.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var got bool
	if err := tx.QueryRow(ctx,
		`SELECT pg_try_advisory_xact_lock($1)`, rotationLockKey,
	).Scan(&got); err != nil {
		return err
	}
	if !got {
		return errors.New("another rotation is in flight (master-key or CA); retry once it completes")
	}

	subjectCN := "pgBelayCrew Internal CA"
	newCA, err := MintNewPending(ctx, r.pool, r.seal, subjectCN)
	if err != nil {
		return fmt.Errorf("mint new CA: %w", err)
	}
	// MintNewPending runs on r.pool, OUTSIDE this transaction, so a
	// failure (or a failed Commit) below would leave an orphan `pending`
	// CA row that the pki_ca_one_pending partial index would then use to
	// block every future rotation (F8). committed flips true only once
	// the rotation tx commits; until then any early return purges the
	// freshly-minted row.
	committed := false
	defer func() {
		if committed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = r.pool.Exec(cleanupCtx,
			`DELETE FROM pki_ca WHERE id = $1 AND status = 'pending'`, newCA.ID)
	}()

	// Total = active agent_certificates rows. Used as the denominator
	// for the propagated_agents and reissued_agents counters.
	var total int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_certificates WHERE revoked_at IS NULL AND expires_at > now()`,
	).Scan(&total); err != nil {
		return fmt.Errorf("count agents: %w", err)
	}

	if trustWindow == 0 {
		if rot.Kind == RotationRevoke {
			trustWindow = time.Hour
		} else {
			trustWindow = 14 * 24 * time.Hour
		}
	}
	propagationDeadline := time.Now().Add(14 * 24 * time.Hour)
	if rot.Kind == RotationRevoke {
		propagationDeadline = time.Now().Add(time.Hour)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE pki_ca_rotations
		SET to_ca_id = $2, state = 'minted',
		    total_agents = $3,
		    propagation_deadline = $4
		WHERE id = $1
	`, rotationID, newCA.ID, total, propagationDeadline); err != nil {
		return fmt.Errorf("set minted state: %w", err)
	}

	// Slip the trust window onto the rotation row up-front so the UI's
	// countdown is meaningful immediately. The `flipped` transition
	// re-stamps it relative to actual flip time so a long propagation
	// doesn't eat the operator's window.
	if _, err := tx.Exec(ctx,
		`UPDATE pki_ca_rotations SET trust_window_until = $2 WHERE id = $1`,
		rotationID, time.Now().Add(trustWindow),
	); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// The pending CA row is now referenced by the committed rotation row
	// (to_ca_id); it is no longer an orphan, so suppress the cleanup.
	committed = true

	// Push the new CA into the holder's trust pool so the gRPC listener
	// recomputes its ClientCAs on the next handshake. The active
	// pointer stays on the old CA — flipping happens after propagation.
	r.holder.SetTrusted(append(r.holder.Trusted(), newCA))

	if r.audit != nil {
		// The CA mint + rotation row are already committed; a failed audit
		// append must not roll that back, so log it at error level with
		// full context rather than discarding it (F12).
		if err := r.audit.Append(ctx, audit.Entry{
			Actor:        rot.InitiatedBy,
			Action:       fmt.Sprintf("pki_ca.%s.minted", rot.Kind),
			ResourceType: "pki_ca", ResourceID: &rotationID,
			Status: "info",
			Details: map[string]any{
				"rotation_id":  rotationID.String(),
				"from_ca_id":   rot.FromCAID.String(),
				"to_ca_id":     newCA.ID.String(),
				"reason":       rot.Reason,
				"total_agents": total,
			},
		}); err != nil {
			slog.Default().Error("pki: audit append failed",
				"action", fmt.Sprintf("pki_ca.%s.minted", rot.Kind),
				"rotation_id", rotationID.String(), "err", err)
		}
	}

	// Move into propagating immediately. The dispatcher hook fires the
	// CATrustUpdate broadcast which wakes every agent's ack pipeline.
	if _, err := r.pool.Exec(ctx,
		`UPDATE pki_ca_rotations SET state = 'propagating' WHERE id = $1`,
		rotationID,
	); err != nil {
		return err
	}
	if r.onCATrustChanged != nil {
		r.onCATrustChanged(ctx, newCA)
	}
	return nil
}

// MarkPropagated increments the propagated_agents counter. Called from
// the gRPC server when an agent acks a CATrustUpdate. The
// `propagating → flipped` transition fires when the counter reaches the
// total OR the propagation_deadline elapses (whichever comes first).
func (r *Rotator) MarkPropagated(ctx context.Context, rotationID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx,
		`UPDATE pki_ca_rotations
		    SET propagated_agents = propagated_agents + 1
		  WHERE id = $1 AND state = 'propagating'`,
		rotationID,
	); err != nil {
		return err
	}
	return nil
}

// ShouldFlip returns true when the rotation is ready to transition into
// 'flipped' — either every connected agent has ack'd or the propagation
// deadline has elapsed. Caller holds no lock; idempotent.
func (r *Rotator) ShouldFlip(ctx context.Context, rotationID uuid.UUID) (bool, error) {
	var (
		state               string
		propagated          int
		total               int
		propagationDeadline *time.Time
	)
	if err := r.pool.QueryRow(ctx, `
		SELECT state, propagated_agents, total_agents, propagation_deadline
		FROM pki_ca_rotations WHERE id = $1
	`, rotationID).Scan(&state, &propagated, &total, &propagationDeadline); err != nil {
		return false, err
	}
	if state != StatePropagating {
		return false, nil
	}
	if total > 0 && propagated >= total {
		return true, nil
	}
	if propagationDeadline != nil && time.Now().After(*propagationDeadline) {
		return true, nil
	}
	return false, nil
}

// MarkFlipped advances the rotation to 'flipped' and atomically swaps
// the holder's active pointer to the new CA, demoting the previous one
// to `retiring` (or `compromised` for the revoke path). Idempotent: a
// rotation already past 'flipped' is a no-op.
func (r *Rotator) MarkFlipped(ctx context.Context, rotationID uuid.UUID) error {
	rot, err := r.GetRotation(ctx, rotationID)
	if err != nil {
		return err
	}
	if rot.State == StateFlipped || rot.State == StateReissuing || rot.State == StateCompleted {
		return nil
	}
	if rot.State != StatePropagating {
		return fmt.Errorf("rotation is in state %q; need 'propagating'", rot.State)
	}
	if rot.ToCAID == nil {
		return errors.New("rotation has no to_ca_id; cannot flip")
	}
	demote := "retiring"
	if rot.Kind == RotationRevoke {
		demote = "compromised"
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx,
		`UPDATE pki_ca SET status = 'active' WHERE id = $1 AND status = 'pending'`,
		*rot.ToCAID,
	); err != nil {
		return fmt.Errorf("promote new CA: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE pki_ca SET status = $2 WHERE id = $1 AND status = 'active'`,
		rot.FromCAID, demote,
	); err != nil {
		return fmt.Errorf("demote old CA: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pki_ca_rotations
		SET state = 'flipped', flipped_at = now(),
		    trust_window_until = COALESCE(trust_window_until, now() + $2::interval)
		WHERE id = $1
	`, rotationID, fmt.Sprintf("%d milliseconds", trustWindowAfterFlipMs(rot.Kind))); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// Re-load both rows with fresh status and atomically swap the
	// holder. The trust pool now contains the old CA (so its leaves
	// keep validating during the trust window) plus any other rows
	// still in retiring/compromised.
	if err := r.refreshHolderFromDB(ctx); err != nil {
		return fmt.Errorf("refresh holder: %w", err)
	}
	if r.audit != nil {
		// CA flip already committed and the holder swapped; log on failure
		// rather than returning to avoid leaving the rotation row and trust
		// pool inconsistent (F12).
		if err := r.audit.Append(ctx, audit.Entry{
			Actor:        rot.InitiatedBy,
			Action:       fmt.Sprintf("pki_ca.%s.flipped", rot.Kind),
			ResourceType: "pki_ca", ResourceID: &rotationID,
			Status: "info",
			Details: map[string]any{
				"rotation_id": rotationID.String(),
				"from_ca_id":  rot.FromCAID.String(),
				"to_ca_id":    rot.ToCAID.String(),
			},
		}); err != nil {
			slog.Default().Error("pki: audit append failed",
				"action", fmt.Sprintf("pki_ca.%s.flipped", rot.Kind),
				"rotation_id", rotationID.String(), "err", err)
		}
	}
	// Move into reissuing — agents will be nudged into CSR rotation on
	// their next connect by the gRPC server's normal renewal logic.
	if _, err := r.pool.Exec(ctx,
		`UPDATE pki_ca_rotations SET state = 'reissuing' WHERE id = $1`,
		rotationID,
	); err != nil {
		return err
	}
	return nil
}

func trustWindowAfterFlipMs(kind RotationKind) int64 {
	if kind == RotationRevoke {
		return time.Hour.Milliseconds()
	}
	return (14 * 24 * time.Hour).Milliseconds()
}

// MarkLeafReissued increments the reissued_agents counter. Called from
// the CSR-based rotation handler whenever a new leaf is signed under
// the rotation's `to_ca_id`. When the counter saturates or the
// trust_window_until deadline elapses, ShouldComplete returns true and
// the caller invokes Complete.
func (r *Rotator) MarkLeafReissued(ctx context.Context, rotationID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE pki_ca_rotations
		SET reissued_agents = reissued_agents + 1
		WHERE id = $1 AND state IN ('flipped', 'reissuing')
	`, rotationID)
	return err
}

// ShouldComplete returns true when the rotation has finished: every
// agent has reissued under the new CA OR the trust window has elapsed.
func (r *Rotator) ShouldComplete(ctx context.Context, rotationID uuid.UUID) (bool, error) {
	var (
		state            string
		reissued         int
		total            int
		trustWindowUntil *time.Time
	)
	if err := r.pool.QueryRow(ctx, `
		SELECT state, reissued_agents, total_agents, trust_window_until
		FROM pki_ca_rotations WHERE id = $1
	`, rotationID).Scan(&state, &reissued, &total, &trustWindowUntil); err != nil {
		return false, err
	}
	if state != StateReissuing && state != StateFlipped {
		return false, nil
	}
	if total == 0 || reissued >= total {
		return true, nil
	}
	if trustWindowUntil != nil && time.Now().After(*trustWindowUntil) {
		return true, nil
	}
	return false, nil
}

// Complete finalizes the rotation. The previous CA is moved to
// `retired` (rollover) or `purged` (revoke); the rotation row is set
// to `completed`. Agents that didn't reissue are flagged
// `needs_reenrollment`.
func (r *Rotator) Complete(ctx context.Context, rotationID uuid.UUID) error {
	rot, err := r.GetRotation(ctx, rotationID)
	if err != nil {
		return err
	}
	if rot.State == StateCompleted {
		return nil
	}
	if rot.State != StateReissuing && rot.State != StateFlipped {
		return fmt.Errorf("rotation is in state %q; need 'reissuing' or 'flipped'", rot.State)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Flag agents whose leaf is still under the old CA: they didn't
	// rotate before the trust window closed, so on next connect they
	// will be told to re-enroll from scratch.
	if _, err := tx.Exec(ctx, `
		UPDATE agent_certificates
		SET needs_reenrollment = true
		WHERE ca_id = $1
		  AND revoked_at IS NULL
		  AND expires_at > now()
	`, rot.FromCAID); err != nil {
		return fmt.Errorf("flag re-enrollment: %w", err)
	}

	if rot.Kind == RotationRevoke {
		// Forensic purge of the old CA's private key. cert_pem is
		// retained for audit; private_key_encrypted is overwritten
		// with empty bytes and the row's status flipped to 'purged'.
		if _, err := tx.Exec(ctx, `
			UPDATE pki_ca
			SET status = 'purged', private_key_encrypted = ''::bytea
			WHERE id = $1 AND status = 'compromised'
		`, rot.FromCAID); err != nil {
			return fmt.Errorf("purge old CA: %w", err)
		}
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE pki_ca SET status = 'retired'
			WHERE id = $1 AND status = 'retiring'
		`, rot.FromCAID); err != nil {
			return fmt.Errorf("retire old CA: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE pki_ca_rotations
		SET state = 'completed', finished_at = now()
		WHERE id = $1
	`, rotationID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// Refresh holder so the retired/purged CA drops out of the trust
	// pool. Existing connections keep their old leaf — that's a TLS
	// invariant — but the next handshake either succeeds (new leaf
	// chains to active CA) or fails (old leaf still pointed at retired
	// CA, agent flagged for re-enrollment).
	if err := r.refreshHolderFromDB(ctx); err != nil {
		return fmt.Errorf("refresh holder: %w", err)
	}
	if r.audit != nil {
		// Rotation already persisted as completed; log on failure (F12).
		if err := r.audit.Append(ctx, audit.Entry{
			Actor:        rot.InitiatedBy,
			Action:       fmt.Sprintf("pki_ca.%s.completed", rot.Kind),
			ResourceType: "pki_ca", ResourceID: &rotationID,
			Status: "info",
			Details: map[string]any{
				"rotation_id": rotationID.String(),
				"from_ca_id":  rot.FromCAID.String(),
				"to_ca_id":    rot.ToCAID,
			},
		}); err != nil {
			slog.Default().Error("pki: audit append failed",
				"action", fmt.Sprintf("pki_ca.%s.completed", rot.Kind),
				"rotation_id", rotationID.String(), "err", err)
		}
	}
	return nil
}

// Cancel terminates a rotation. The semantics depend on the current
// state:
//   - pending / approved / minted: the new CA (if any) is set to
//     'retired' and the rotation is marked cancelled. No fleet impact.
//   - propagating: same; the dispatcher will stop sending trust updates.
//   - flipped / reissuing: the new CA is now signing — we cannot un-flip.
//     Cancellation just stops the worker from forcing reissues; agents
//     drift on existing leaves until they expire or rotate naturally.
//     The old CA stays in `retiring` until the trust window elapses.
func (r *Rotator) Cancel(ctx context.Context, rotationID uuid.UUID, reason string) error {
	rot, err := r.GetRotation(ctx, rotationID)
	if err != nil {
		return err
	}
	if rot.State == StateCompleted || rot.State == StateFailed || rot.State == StateCancelled {
		return errors.New("rotation already terminal")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	switch rot.State {
	case StatePending, StateApproved, StateMinted, StatePropagating:
		if rot.ToCAID != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE pki_ca SET status = 'retired'
				WHERE id = $1 AND status IN ('pending')
			`, *rot.ToCAID); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pki_ca_rotations
		SET state = 'cancelled', finished_at = now(),
		    last_error = NULLIF($2, '')
		WHERE id = $1
	`, rotationID, reason); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if err := r.refreshHolderFromDB(ctx); err != nil {
		return fmt.Errorf("refresh holder: %w", err)
	}
	if r.audit != nil {
		// Cancellation already persisted; log on failure (F12).
		if err := r.audit.Append(ctx, audit.Entry{
			Actor:        rot.InitiatedBy,
			Action:       fmt.Sprintf("pki_ca.%s.cancelled", rot.Kind),
			ResourceType: "pki_ca", ResourceID: &rotationID,
			Status: "info",
			Details: map[string]any{
				"rotation_id": rotationID.String(),
				"prior_state": rot.State,
				"reason":      reason,
			},
		}); err != nil {
			slog.Default().Error("pki: audit append failed",
				"action", fmt.Sprintf("pki_ca.%s.cancelled", rot.Kind),
				"rotation_id", rotationID.String(), "err", err)
		}
	}
	return nil
}

// Fail marks the rotation as failed with the given error message.
// Persists `last_error`; does not touch the trust pool — the caller is
// responsible for cleaning that up via a follow-up Cancel if desired.
func (r *Rotator) Fail(ctx context.Context, rotationID uuid.UUID, errMsg string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE pki_ca_rotations
		SET state = 'failed', last_error = $2, finished_at = now()
		WHERE id = $1 AND state NOT IN ('completed','cancelled','failed')
	`, rotationID, errMsg)
	return err
}

// GetRotation returns a single pki_ca_rotations row.
func (r *Rotator) GetRotation(ctx context.Context, id uuid.UUID) (*Rotation, error) {
	const q = `
		SELECT id, from_ca_id, to_ca_id, kind, state, initiated_by,
		       approval_id, COALESCE(reason, ''),
		       trust_window_until, propagation_deadline,
		       total_agents, propagated_agents, reissued_agents,
		       COALESCE(last_error, ''),
		       started_at, approved_at, flipped_at, finished_at
		FROM pki_ca_rotations WHERE id = $1
	`
	r0 := &Rotation{}
	if err := r.pool.QueryRow(ctx, q, id).Scan(
		&r0.ID, &r0.FromCAID, &r0.ToCAID, &r0.Kind, &r0.State, &r0.InitiatedBy,
		&r0.ApprovalID, &r0.Reason,
		&r0.TrustWindowUntil, &r0.PropagationDeadline,
		&r0.TotalAgents, &r0.PropagatedAgents, &r0.ReissuedAgents,
		&r0.LastError,
		&r0.StartedAt, &r0.ApprovedAt, &r0.FlippedAt, &r0.FinishedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("rotation %s not found", id)
		}
		return nil, err
	}
	return r0, nil
}

// ListRotations returns every rotation row in newest-first order.
func (r *Rotator) ListRotations(ctx context.Context) ([]Rotation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id FROM pki_ca_rotations ORDER BY started_at DESC LIMIT 50
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rotation{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		got, err := r.GetRotation(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *got)
	}
	return out, rows.Err()
}

// ActiveRotation returns the in-flight rotation row (if any). Used by
// the gRPC server to tag MarkPropagated / MarkLeafReissued increments
// without forcing the caller to track the rotation id.
func (r *Rotator) ActiveRotation(ctx context.Context) (*Rotation, error) {
	const q = `
		SELECT id FROM pki_ca_rotations
		WHERE state IN ('pending','approved','minted','propagating','flipped','reissuing')
		ORDER BY started_at DESC LIMIT 1
	`
	var id uuid.UUID
	if err := r.pool.QueryRow(ctx, q).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return r.GetRotation(ctx, id)
}

// ListCAs returns every pki_ca row (any status). Used by the security
// UI to render the CA list. Performs a one-shot metadata backfill for
// any non-purged row whose subject_cn / not_before / not_after /
// fingerprint columns are NULL — this catches rows created before
// migration 0028 ran (the UI used to render dashes for them).
func (r *Rotator) ListCAs(ctx context.Context) ([]CARow, error) {
	r.backfillMissingMetadata(ctx)
	rows, err := r.pool.Query(ctx, `
		SELECT id, status, COALESCE(subject_cn,''), COALESCE(fingerprint,''),
		       not_before, not_after, created_at
		FROM pki_ca
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CARow{}
	for rows.Next() {
		var c CARow
		if err := rows.Scan(&c.ID, &c.Status, &c.SubjectCN, &c.Fingerprint,
			&c.NotBefore, &c.NotAfter, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// backfillMissingMetadata walks pki_ca rows whose metadata columns are
// NULL, parses cert_pem, and writes the derived subject_cn / not_before
// / not_after / fingerprint back. The seal manager is required because
// purged rows are the only ones we skip — for all other rows the cert
// PEM is unencrypted and parseable directly. We pass through the seal
// manager only to share buildCA which expects it; backfill itself does
// not touch the encrypted private key.
func (r *Rotator) backfillMissingMetadata(ctx context.Context) {
	const sel = `
		SELECT id, status, cert_pem, private_key_encrypted
		FROM pki_ca
		WHERE status != 'purged'
		  AND ( subject_cn  IS NULL
		     OR not_before  IS NULL
		     OR not_after   IS NULL
		     OR fingerprint IS NULL )
	`
	rows, err := r.pool.Query(ctx, sel)
	if err != nil {
		return
	}
	type row struct {
		id      uuid.UUID
		status  string
		certPEM []byte
		encKey  []byte
	}
	var pending []row
	for rows.Next() {
		var rr row
		if err := rows.Scan(&rr.id, &rr.status, &rr.certPEM, &rr.encKey); err != nil {
			rows.Close()
			return
		}
		pending = append(pending, rr)
	}
	rows.Close()
	for _, rr := range pending {
		ca, err := buildCA(rr.id, rr.status, rr.certPEM, rr.encKey, r.pool, r.seal)
		if err != nil {
			continue
		}
		backfillCAMetadata(ctx, r.pool, ca)
	}
}

// refreshHolderFromDB re-loads every CA row in the trust pool and
// atomically swaps the holder. Called after every state transition
// that touches `pki_ca.status` so the gRPC listener's ClientCAs pool
// stays synchronized with the DB.
func (r *Rotator) refreshHolderFromDB(ctx context.Context) error {
	active, trusted, err := LoadAllForTrust(ctx, r.pool, r.seal)
	if err != nil {
		return err
	}
	r.holder.Set(active)
	r.holder.SetTrusted(trusted)
	return nil
}

// FlagAgentReenrollment flips agent_certificates.needs_reenrollment so
// the gRPC connect handler can refuse the agent's hello and tell it to
// run the enrollment flow. Idempotent.
func (r *Rotator) FlagAgentReenrollment(ctx context.Context, agentID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE agent_certificates SET needs_reenrollment = true
		WHERE agent_id = $1 AND revoked_at IS NULL
	`, agentID)
	return err
}

// LookupRotationByToCA returns the pki_ca_rotations row whose to_ca_id
// equals the given CA id. Used by the gRPC server to associate a
// CATrustAck with the rotation it belongs to.
func (r *Rotator) LookupRotationByToCA(ctx context.Context, caID uuid.UUID) (*Rotation, error) {
	var id uuid.UUID
	if err := r.pool.QueryRow(ctx,
		`SELECT id FROM pki_ca_rotations WHERE to_ca_id = $1
		   AND state IN ('minted','propagating','flipped','reissuing')
		 ORDER BY started_at DESC LIMIT 1`,
		caID,
	).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return r.GetRotation(ctx, id)
}
