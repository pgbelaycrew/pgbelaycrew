// SPDX-License-Identifier: AGPL-3.0-or-later
package seal

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	pgbcseal "github.com/pgbelaycrew/console/internal/seal"
)

// RotationDeps extends Deps with the approval engine — rotations and
// revokes go through the existing two-of-N approver flow that already
// gates restores and cluster-deletion.
type RotationDeps struct {
	Manager   *pgbcseal.Manager
	Approvals *approvals.Engine
	Audit     *audit.Logger
	Deps
}

// Begin: POST /api/v1/master-keys/rotate or /revoke
//
// Request: { reason: string }
//
// Creates a master_key_rotations row in 'pending' state and opens an
// approval_request requiring 1 approval from another admin (the requester
// can never approve their own). The actual master-key generation + re-wrap
// is deferred to /execute (post-approval) so the new password never has to
// live in process memory across an approval window.
func (d *RotationDeps) Begin(kind pgbcseal.RotationKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, problem := d.requireAdmin(r)
		if problem != nil {
			apierr.Write(w, problem)
			return
		}
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Reason == "" {
			apierr.Write(w, apierr.BadRequest("reason is required"))
			return
		}

		rotID, err := d.Manager.BeginRotation(r.Context(), kind, actor.Email, body.Reason)
		if err != nil {
			apierr.Write(w, apierr.Conflict(err.Error()))
			return
		}

		// Open the approval row. resource_type is namespaced so the
		// rotation callback only fires for its own kind.
		ttl := 24 * time.Hour
		approvalID, err := d.Approvals.Open(r.Context(),
			"master_key."+string(kind),
			rotID, actor.UserID, 1, &ttl,
		)
		if err != nil {
			apierr.Write(w, apierr.InternalServerError("open approval: "+err.Error()))
			return
		}
		if err := d.Manager.AttachApproval(r.Context(), rotID, approvalID); err != nil {
			apierr.Write(w, apierr.InternalServerError("attach approval: "+err.Error()))
			return
		}
		uid := actor.UserID
		d.Audit.AppendBestEffort(r.Context(), audit.Entry{
			Actor: actor.Email, ActorUserID: &uid,
			Action:       "master_key." + string(kind) + ".begin",
			ResourceType: "master_key", ResourceID: &rotID,
			Status:  "info",
			Details: map[string]any{"approval_id": approvalID, "reason": body.Reason},
		})

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rotationId":        rotID,
			"approvalId":        approvalID,
			"requiredApprovals": 1,
		})
	}
}

// Execute: POST /api/v1/master-keys/rotations/{id}/execute
//
// Request: { password: string }
//
// Runs the actual re-encryption. The password is used to derive the
// KEK that wraps the new master key — the operator who triggers
// execute is the one who chooses the new password. Synchronous from
// the caller's POV (the request blocks for ~250ms KDF + however long
// the re-encryption takes); the UI polls /rotations/{id} for progress
// if it wants to render a bar without holding the connection open.
func (d *RotationDeps) Execute(w http.ResponseWriter, r *http.Request) {
	actor, problem := d.requireAdmin(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid rotation id"))
		return
	}
	var body passwordBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password == "" {
		apierr.Write(w, apierr.BadRequest("password is required"))
		return
	}
	if err := d.Manager.ExecuteRotation(r.Context(), id, body.Password); err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "master_key.rotate.execute", ResourceType: "master_key", ResourceID: &id,
		Status: "success",
	})
	w.WriteHeader(http.StatusNoContent)
}

// Get: GET /api/v1/master-keys/rotations/{id}
func (d *RotationDeps) Get(w http.ResponseWriter, r *http.Request) {
	if _, problem := d.requireAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid rotation id"))
		return
	}
	rot, err := d.Manager.GetRotation(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound(err.Error()))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rot)
}

// List: GET /api/v1/master-keys/rotations
func (d *RotationDeps) List(w http.ResponseWriter, r *http.Request) {
	if _, problem := d.requireAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	rots, err := d.Manager.ListRotations(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rots)
}
