// SPDX-License-Identifier: AGPL-3.0-or-later
// Package team wires the REST endpoints for team members + invites.
package team

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbcteam "github.com/pgbelaycrew/console/internal/team"
)

type Deps struct {
	Store *pgbcteam.Store
	Audit *audit.Logger
	// RBAC gates the destructive endpoints (member role/status patch and
	// suspension). Without this, any logged-in user could re-role peers
	// — only the seeded `admin` role (resource=*, action=*) covers the
	// `team:update`/`team:delete` permissions checked below.
	RBAC *rbac.Engine
}

// requireTeamAdmin returns 403 unless the actor has team:<action>.
func (d *Deps) requireTeamAdmin(actor *rbac.Actor, action rbac.Action) *apierr.Problem {
	if d.RBAC == nil {
		return apierr.InternalServerError("rbac engine not wired")
	}
	if err := d.RBAC.Authorize(actor, "team", action, nil); err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			return apierr.Forbidden("insufficient permissions")
		}
		return apierr.Internal(slog.Default(), err)
	}
	return nil
}

// assignableRoles is the allow-list of roles a team grant may reference. It
// prevents an invite/role-patch from referencing an arbitrary (possibly
// future-privileged) role name.
var assignableRoles = map[string]bool{"viewer": true, "operator": true, "admin": true}

// validateRoleGrant rejects unknown role names and gates the privileged
// `admin` role behind the actor actually being an admin — closing the
// invite/role-patch privilege-escalation path (team S-1/S-2): an operator
// with team:update could otherwise mint an admin and self-escalate.
func (d *Deps) validateRoleGrant(actor *rbac.Actor, role string) *apierr.Problem {
	if !assignableRoles[role] {
		return apierr.BadRequest("unknown role: " + role)
	}
	if role == "admin" {
		// Only a full admin (resource=*, action=*) may grant admin.
		if err := d.RBAC.Authorize(actor, "system", "manage", nil); err != nil {
			return apierr.Forbidden("only an admin may grant the admin role")
		}
	}
	return nil
}

// Members returns every team member.
func (d *Deps) Members(w http.ResponseWriter, r *http.Request) {
	out, err := d.Store.ListMembers(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Invites lists pending/recent team invites. Read access mirrors Members
// (any authenticated team viewer); the destructive create/revoke paths
// remain admin-gated.
func (d *Deps) Invites(w http.ResponseWriter, r *http.Request) {
	out, err := d.Store.ListInvites(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// UpdateMember handles role / status patches.
func (d *Deps) UpdateMember(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireTeamAdmin(actor, "update"); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		Role   *string `json:"role"`
		Status *string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if body.Role != nil {
		if problem := d.validateRoleGrant(actor, *body.Role); problem != nil {
			apierr.Write(w, problem)
			return
		}
	}
	out, err := d.Store.UpdateMember(r.Context(), id, body.Role, body.Status)
	if err != nil {
		if errors.Is(err, pgbcteam.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "team.member.role-changed", ResourceType: "user", ResourceID: &id, Status: "success",
	})
	writeJSON(w, http.StatusOK, out)
}

// RemoveMember suspends a user.
func (d *Deps) RemoveMember(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireTeamAdmin(actor, "delete"); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.RemoveMember(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "team.member.suspended", ResourceType: "user", ResourceID: &id, Status: "success",
	})
	w.WriteHeader(http.StatusNoContent)
}

// CreateInvite issues an invite token.
func (d *Deps) CreateInvite(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireTeamAdmin(actor, "update"); problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if problem := d.validateRoleGrant(actor, body.Role); problem != nil {
		apierr.Write(w, problem)
		return
	}
	tok, id, err := d.Store.Invite(r.Context(), body.Email, body.Role, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "token": tok, "email": body.Email})
}

// RevokeInvite cancels a pending invite.
func (d *Deps) RevokeInvite(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireTeamAdmin(actor, "update"); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.RevokeInvite(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// AcceptInvite consumes a token (public endpoint).
func (d *Deps) AcceptInvite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Store.AcceptInvite(r.Context(), body.Token)
	if err != nil {
		apierr.Write(w, apierr.NotFound("invite not found or expired"))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
