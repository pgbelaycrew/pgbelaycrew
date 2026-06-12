// SPDX-License-Identifier: AGPL-3.0-or-later
// Package backups wires the REST endpoints for /backups.
package backups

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
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	pgbcbackups "github.com/pgbelaycrew/console/internal/backups"
)

type Deps struct {
	Runner    *pgbcbackups.Runner
	Approvals *approvals.Engine
	Audit     *audit.Logger
}

// List paginates a cluster's backups.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Runner.ListByCluster(r.Context(), id, r.URL.Query().Get("type"), r.URL.Query().Get("status"), 100)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": nil})
}

// Create enqueues a manual or pre-event backup.
func (d *Deps) Create(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	var body struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	uid := actor.UserID
	run, err := d.Runner.Enqueue(r.Context(), pgbcbackups.EnqueueInput{
		ClusterID: id, Type: body.Type, Trigger: "manual",
		TriggeredBy: &uid, Reason: body.Reason,
	})
	if err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "backup.run", ResourceType: "backup", ResourceID: &run.ID, Status: "info",
		Details: map[string]any{"reason": body.Reason, "type": body.Type},
	})
	writeJSON(w, http.StatusAccepted, run)
}

// Get returns a single run.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	run, err := d.Runner.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcbackups.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// Abort flags an in-flight backup for cancellation.
func (d *Deps) Abort(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Runner.Abort(r.Context(), id); err != nil {
		if errors.Is(err, pgbcbackups.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not abortable"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Delete requires a single approval (from another operator) before the
// actual soft-delete fires.
func (d *Deps) Delete(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if _, err := d.Approvals.Open(r.Context(), "backup.delete", id, actor.UserID, 1, nil); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	apierr.Write(w, apierr.Conflict("approvals pending — see /api/v1/approvals"))
}

// WalStatus exposes the WAL archiving snapshot.
func (d *Deps) WalStatus(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Runner.WalArchiveStatus(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
