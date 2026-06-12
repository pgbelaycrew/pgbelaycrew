// SPDX-License-Identifier: AGPL-3.0-or-later
// Package seal exposes the seal-state HTTP surface: status, first-boot
// init, unseal, and manual reseal. status is public (the SPA polls it
// before the user has a session); init/unseal/seal require an
// authenticated admin actor.
package seal

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbcseal "github.com/pgbelaycrew/console/internal/seal"
)

type Deps struct {
	Manager *pgbcseal.Manager
	RBAC    *rbac.Engine
	Audit   *audit.Logger
}

// Status returns the seal state and active master-key version. Always
// public — the UI polls this before the user has a session so it can
// route to login → unseal-modal as appropriate. Never includes key
// material.
func (d *Deps) Status(w http.ResponseWriter, r *http.Request) {
	stats := d.Manager.Stats()
	versions, err := d.Manager.Versions(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	out := map[string]any{
		"state":         stats.State,
		"activeVersion": stats.ActiveVersion,
		"versions":      versions,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

type passwordBody struct {
	Password string `json:"password"`
}

// Init handles first-boot initialisation. Valid only when state is
// `uninitialized` (fresh deployment) or `needs-import` (transition from
// the legacy PGBC_MASTER_KEY env). Generates a fresh master key, wraps
// it under an Argon2id-derived KEK, persists as version 1.
func (d *Deps) Init(w http.ResponseWriter, r *http.Request) {
	actor, problem := d.requireAdmin(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body passwordBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password == "" {
		apierr.Write(w, apierr.BadRequest("password is required"))
		return
	}
	if err := d.Manager.Init(r.Context(), body.Password, actor.Email); err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	d.audit(r, actor, "master_key.init", "success", nil)
	w.WriteHeader(http.StatusNoContent)
}

// Unseal accepts the operator password and unwraps every non-purged
// master_keys row into in-memory state. After this call, the system's
// encrypted-data routes start succeeding.
func (d *Deps) Unseal(w http.ResponseWriter, r *http.Request) {
	actor, problem := d.requireAdmin(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body passwordBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password == "" {
		apierr.Write(w, apierr.BadRequest("password is required"))
		return
	}
	if err := d.Manager.Unseal(r.Context(), body.Password); err != nil {
		// Audit failed unseal attempts at warn level so brute-force
		// attempts surface in the audit log.
		d.audit(r, actor, "master_key.unseal", "failure", map[string]any{"error": err.Error()})
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	d.audit(r, actor, "master_key.unseal", "success", nil)
	w.WriteHeader(http.StatusNoContent)
}

// Seal manually re-seals the system, zeroing all in-memory master
// keys. Encrypted-data routes will fail until Unseal is called again.
// Useful as a panic button.
func (d *Deps) Seal(w http.ResponseWriter, r *http.Request) {
	actor, problem := d.requireAdmin(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	d.Manager.Seal()
	d.audit(r, actor, "master_key.seal", "success", nil)
	w.WriteHeader(http.StatusNoContent)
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
			return nil, apierr.Forbidden("seal management requires system:manage")
		}
		return nil, apierr.Internal(slog.Default(), err)
	}
	return actor, nil
}

func (d *Deps) audit(r *http.Request, actor *rbac.Actor, action, status string, details map[string]any) {
	if d.Audit == nil {
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor:        actor.Email,
		ActorUserID:  &uid,
		Action:       action,
		ResourceType: "master_key",
		Status:       status,
		Details:      details,
	})
}
