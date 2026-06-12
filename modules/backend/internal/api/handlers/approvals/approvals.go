// SPDX-License-Identifier: AGPL-3.0-or-later
// Package approvals wires the multi-approval HTTP endpoints.
package approvals

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	pgbcapprovals "github.com/pgbelaycrew/console/internal/auth/approvals"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

type Deps struct {
	Engine *pgbcapprovals.Engine
	Audit  *audit.Logger
	// RBAC gates the decide action so only an actor holding approval:decide
	// (operator/admin) can satisfy a quorum — not any authenticated writer.
	RBAC *rbac.Engine
}

// Decide records the actor's decision (approve|reject) on a pending request.
func (d *Deps) Decide(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if d.RBAC != nil {
		if err := d.RBAC.Authorize(actor, "approval", "decide", nil); err != nil {
			apierr.Write(w, apierr.Forbidden("insufficient permissions"))
			return
		}
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid approval id"))
		return
	}
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	req, err := d.Engine.Decide(r.Context(), id, actor.UserID, body.Decision, body.Note)
	if err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action:       "approval." + body.Decision,
		ResourceType: req.ResourceType, ResourceID: &req.ResourceID,
		Status: "info",
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(toJSON(req))
}

// ListPending returns approval requests for which the actor is a valid voter.
func (d *Deps) ListPending(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	requests, err := d.Engine.PendingForActor(r.Context(), actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	out := make([]map[string]any, 0, len(requests))
	for i := range requests {
		out = append(out, toJSON(&requests[i]))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func toJSON(r *pgbcapprovals.Request) map[string]any {
	approvals := make([]map[string]any, 0, len(r.Approvals))
	for _, a := range r.Approvals {
		approvals = append(approvals, map[string]any{
			"approver":  a.ApproverID,
			"decision":  a.Decision,
			"decidedAt": a.DecidedAt,
		})
	}
	return map[string]any{
		"id":            r.ID,
		"resourceType":  r.ResourceType,
		"resourceId":    r.ResourceID,
		"requiredCount": r.RequiredCount,
		"currentCount":  r.CurrentCount,
		"requestedBy":   r.RequestedBy,
		"requestedAt":   r.RequestedAt,
		"status":        r.Status,
		"expiresAt":     r.ExpiresAt,
		"approvals":     approvals,
	}
}
