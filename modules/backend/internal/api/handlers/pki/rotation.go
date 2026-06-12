// SPDX-License-Identifier: AGPL-3.0-or-later
// Package pki exposes the internal-CA rollover / revoke HTTP surface.
// Mirrors the master-key rotation handlers in internal/api/handlers/seal:
// every begin call opens a 2-of-N approval, the rotator drives the
// state machine on Execute, and the gRPC trust-update broadcast is
// kicked off through the dispatcher hook registered at construction.
package pki

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	pgbcpki "github.com/pgbelaycrew/console/internal/auth/pki"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

// Deps wires the rotator + approval engine + audit logger into one
// HTTP-facing struct.
type Deps struct {
	Rotator   *pgbcpki.Rotator
	Holder    *pgbcpki.Holder
	Approvals *approvals.Engine
	Audit     *audit.Logger
	RBAC      *rbac.Engine
}

// Begin: POST /api/v1/pki/ca/rollover or /api/v1/pki/ca/revoke
//
// Body: { reason: string, trustWindowSeconds?: int }
//
// Creates a pki_ca_rotations row in 'pending' state and opens an
// approval_request requiring 1 approval from another admin (the requester
// can never approve their own). The new CA mint and trust-pool flip are
// deferred to /execute (post-approval) so an unfinished rotation can never
// wedge the CA pool with an un-approved CA cert.
func (d *Deps) Begin(kind pgbcpki.RotationKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, problem := d.requireAdmin(r)
		if problem != nil {
			apierr.Write(w, problem)
			return
		}
		var body struct {
			Reason             string `json:"reason"`
			TrustWindowSeconds int    `json:"trustWindowSeconds,omitempty"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Reason == "" {
			apierr.Write(w, apierr.BadRequest("reason is required"))
			return
		}
		rotID, err := d.Rotator.BeginRotation(r.Context(), kind, actor.Email, body.Reason)
		if err != nil {
			apierr.Write(w, apierr.Conflict(err.Error()))
			return
		}
		ttl := 24 * time.Hour
		approvalID, err := d.Approvals.Open(r.Context(),
			"pki_ca."+string(kind),
			rotID, actor.UserID, 1, &ttl,
		)
		if err != nil {
			apierr.Write(w, apierr.InternalServerError("open approval: "+err.Error()))
			return
		}
		if err := d.Rotator.AttachApproval(r.Context(), rotID, approvalID); err != nil {
			apierr.Write(w, apierr.InternalServerError("attach approval: "+err.Error()))
			return
		}
		uid := actor.UserID
		d.Audit.AppendBestEffort(r.Context(), audit.Entry{
			Actor: actor.Email, ActorUserID: &uid,
			Action:       "pki_ca." + string(kind) + ".begin",
			ResourceType: "pki_ca", ResourceID: &rotID,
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

// Execute: POST /api/v1/pki/ca/rotations/{id}/execute
//
// Body: { trustWindowSeconds?: int }
//
// Mints the new `pending` CA, pushes a CATrustUpdate to every connected
// agent, and transitions the rotation row into 'propagating'. Idempotent
// on retry — a rotation that is already past 'minted' returns the
// current state without minting again.
func (d *Deps) Execute(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		TrustWindowSeconds int `json:"trustWindowSeconds,omitempty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var trustWindow time.Duration
	if body.TrustWindowSeconds > 0 {
		trustWindow = time.Duration(body.TrustWindowSeconds) * time.Second
	}
	if err := d.Rotator.ExecuteRotation(r.Context(), id, trustWindow); err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "pki_ca.execute", ResourceType: "pki_ca", ResourceID: &id,
		Status: "success",
	})
	w.WriteHeader(http.StatusNoContent)
}

// Cancel: POST /api/v1/pki/ca/rotations/{id}/cancel
//
// Body: { reason: string }
//
// Best-effort cancellation — see Rotator.Cancel docs for the semantics
// at each state.
func (d *Deps) Cancel(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if err := d.Rotator.Cancel(r.Context(), id, body.Reason); err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "pki_ca.cancel", ResourceType: "pki_ca", ResourceID: &id,
		Status: "success", Details: map[string]any{"reason": body.Reason},
	})
	w.WriteHeader(http.StatusNoContent)
}

// Get: GET /api/v1/pki/ca/rotations/{id}
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	if _, problem := d.requireAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid rotation id"))
		return
	}
	rot, err := d.Rotator.GetRotation(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound(err.Error()))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rot)
}

// List: GET /api/v1/pki/ca/rotations
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	if _, problem := d.requireAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	rots, err := d.Rotator.ListRotations(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rots)
}

// ListCAs: GET /api/v1/pki/ca
//
// Returns every pki_ca row with status, fingerprint, expiry. Used by
// the Security UI's "Internal CA" card.
func (d *Deps) ListCAs(w http.ResponseWriter, r *http.Request) {
	if _, problem := d.requireAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	cas, err := d.Rotator.ListCAs(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cas)
}

func (d *Deps) requireAdmin(r *http.Request) (*rbac.Actor, *apierr.Problem) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		return nil, problem
	}
	if d.RBAC == nil {
		return actor, nil
	}
	if err := d.RBAC.Authorize(actor, "system", "manage", nil); err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			return nil, apierr.Forbidden("CA rollover requires system:manage")
		}
		return nil, apierr.Internal(slog.Default(), err)
	}
	return actor, nil
}
