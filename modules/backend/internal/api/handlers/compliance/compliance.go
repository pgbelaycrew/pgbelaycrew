// SPDX-License-Identifier: AGPL-3.0-or-later
// Package compliance wires the REST endpoints for compliance + bundles.
package compliance

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbccompliance "github.com/pgbelaycrew/console/internal/compliance"
)

type Deps struct {
	Pool  *pgxpool.Pool
	Store *pgbccompliance.Store
	Audit *audit.Logger
	// RBAC scopes bundle downloads to the actor's cluster grants. Without
	// this, any logged-in user could download any cluster's compliance
	// bundle via /compliance/bundles/{id}/download.
	RBAC *rbac.Engine
}

// requireClusterRead enforces cluster:read on the given cluster (D2). When
// clusterID is nil there is no per-cluster scope to bind, so the global
// fleet view is returned (still behind the session + WriteGate stack).
// nil-RBAC is treated as "not enforced" (matches DownloadBundle's pattern),
// which only happens in tests where RBAC is intentionally unwired.
func (d *Deps) requireClusterRead(r *http.Request, clusterID *uuid.UUID) *apierr.Problem {
	if d.RBAC == nil || clusterID == nil {
		return nil
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		return problem
	}
	if err := d.RBAC.Authorize(actor, "cluster", "read", clusterID); err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			// 404 (not 403) to avoid a cross-cluster existence oracle (E4).
			return apierr.NotFound("not found")
		}
		return apierr.Internal(slog.Default(), err)
	}
	return nil
}

// requireComplianceAdmin gates the global compliance mutations
// (evaluate/waiver/revoke/gap) on `compliance:manage` (D2). These are
// org-wide actions, so a cluster-scoped operator must not be able to grant
// or revoke fleet-wide waivers.
func (d *Deps) requireComplianceAdmin(r *http.Request) *apierr.Problem {
	if d.RBAC == nil {
		return nil
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		return problem
	}
	if err := d.RBAC.Authorize(actor, "compliance", "manage", nil); err != nil {
		return apierr.Forbidden("compliance administration requires admin")
	}
	return nil
}

// Frameworks lists the registered frameworks.
func (d *Deps) Frameworks(w http.ResponseWriter, r *http.Request) {
	out, err := d.Store.Frameworks(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Controls lists controls of a framework. `?clusterId=<uuid>` scopes
// evidence to that cluster's evaluation rows (drawer view); without it the
// fleet-wide latest is returned.
func (d *Deps) Controls(w http.ResponseWriter, r *http.Request) {
	clusterID, problem := parseClusterID(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireClusterRead(r, clusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	out, err := d.Store.ControlsByFramework(r.Context(), r.URL.Query().Get("framework"), clusterID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Control returns a single control. Accepts the same `?clusterId=` scope
// as the list endpoint.
func (d *Deps) Control(w http.ResponseWriter, r *http.Request) {
	clusterID, problem := parseClusterID(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireClusterRead(r, clusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	out, err := d.Store.Control(r.Context(), chi.URLParam(r, "id"), clusterID)
	if err != nil {
		if errors.Is(err, pgbccompliance.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// parseClusterID extracts a `clusterId` query param when present, returning
// (nil, nil) when absent and a 400 problem when malformed.
func parseClusterID(r *http.Request) (*uuid.UUID, *apierr.Problem) {
	v := r.URL.Query().Get("clusterId")
	if v == "" {
		return nil, nil
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return nil, apierr.BadRequest("invalid clusterId")
	}
	return &id, nil
}

// Evaluate runs the full evaluation cycle synchronously and returns the
// refreshed control list. Synchronous so the UI can re-render immediately
// after the recompute button — the cycle is sub-second on a small fleet.
// (The previous goroutine variant used the request context, which the
// runtime cancels on response, so the work was being aborted mid-flight.)
func (d *Deps) Evaluate(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireComplianceAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	// Use a fresh context detached from the request so a slow client
	// disconnect doesn't kill the run, but cap it so a stuck evaluator
	// can't hold the goroutine forever.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pgbccompliance.EvaluateAll(ctx, d.Pool, d.Store); err != nil {
		apierr.Write(w, apierr.InternalServerError("evaluate: "+err.Error()))
		return
	}
	clusterID, problem := parseClusterID(r)
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	out, err := d.Store.ControlsByFramework(r.Context(), r.URL.Query().Get("framework"), clusterID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Matrix returns the per-(cluster, control) latest evaluation status.
// Backs the compliance dashboard's framework matrix without UI-side
// synthesis (each cell is a real persisted evaluation, possibly via a
// global control fan-out for fleet-wide checks).
func (d *Deps) Matrix(w http.ResponseWriter, r *http.Request) {
	cells, err := d.Store.Matrix(r.Context(), r.URL.Query().Get("framework"))
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, cells)
}

// Waiver grants a waiver. Admin-only (RBAC enforced upstream).
func (d *Deps) Waiver(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireComplianceAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id := chi.URLParam(r, "id")
	var body struct {
		Reason    string     `json:"reason"`
		ExpiresAt time.Time  `json:"expiresAt"`
		ClusterID *uuid.UUID `json:"clusterId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Store.GrantWaiver(r.Context(), id, body.ClusterID, body.Reason, actor.UserID, body.ExpiresAt)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// RevokeWaiver removes a waiver immediately.
func (d *Deps) RevokeWaiver(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireComplianceAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.RevokeWaiver(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Gaps lists open compliance gaps.
func (d *Deps) Gaps(w http.ResponseWriter, r *http.Request) {
	out, err := d.Store.ListGaps(r.Context(), 100)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": nil})
}

// UpdateGap snoozes / resolves a gap.
func (d *Deps) UpdateGap(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireComplianceAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		SnoozedUntil *time.Time `json:"snoozedUntil"`
		Resolved     bool       `json:"resolved"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if err := d.Store.UpdateGap(r.Context(), id, body.SnoozedUntil, body.Resolved); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

// History returns daily counts. `?clusterId=` scopes the trend to a single
// cluster (plus fleet-wide evaluations); omitting it returns the global
// roll-up.
func (d *Deps) History(w http.ResponseWriter, r *http.Request) {
	days := 90
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 365 {
			days = n
		}
	}
	var clusterID *uuid.UUID
	if v := r.URL.Query().Get("clusterId"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			apierr.Write(w, apierr.BadRequest("invalid clusterId"))
			return
		}
		clusterID = &id
	}
	if problem := d.requireClusterRead(r, clusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	out, err := d.Store.History(r.Context(), days, clusterID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Ticker is a small live-events placeholder — EPIC-BE-11 wires SSE.
func (d *Deps) Ticker(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

// Attestations lists signed attestations, optionally scoped to a cluster.
// Backs the compliance dashboard's per-cluster attestations table — every
// successful L2/L3/L4 verification leaves one row in `attestations`.
func (d *Deps) Attestations(w http.ResponseWriter, r *http.Request) {
	var clusterID *uuid.UUID
	if v := r.URL.Query().Get("clusterId"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			apierr.Write(w, apierr.BadRequest("invalid clusterId"))
			return
		}
		clusterID = &id
	}
	if problem := d.requireClusterRead(r, clusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	out, err := d.Store.ListAttestations(r.Context(), clusterID, limit)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateBundle generates a bundle synchronously.
func (d *Deps) CreateBundle(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Framework *string    `json:"framework"`
		Period    string     `json:"period"`
		ClusterID *uuid.UUID `json:"clusterId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	bundle, _, err := pgbccompliance.Generate(r.Context(), d.Pool, body.Framework, body.ClusterID, body.Period, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, bundle)
}

// DownloadBundle re-generates and serves the ZIP. The token query param is
// ignored in this V1; production deployments use object storage signed URLs.
func (d *Deps) DownloadBundle(w http.ResponseWriter, r *http.Request) {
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
	const q = `SELECT framework_id, cluster_id, period, generated_by FROM compliance_bundles WHERE id = $1`
	var framework *string
	var clusterID *uuid.UUID
	var period string
	var by uuid.UUID
	if err := d.Pool.QueryRow(r.Context(), q, id).Scan(&framework, &clusterID, &period, &by); err != nil {
		apierr.Write(w, apierr.NotFound("bundle not found"))
		return
	}
	// RBAC gate: a bundle scoped to a specific cluster requires
	// `cluster:read` on that cluster; framework-wide bundles
	// (clusterID == nil) require the global `compliance:read`. Both
	// reduce to "the actor must already be entitled to *see* what the
	// bundle exposes".
	if d.RBAC != nil {
		var rbacErr error
		if clusterID != nil {
			rbacErr = d.RBAC.Authorize(actor, "cluster", "read", clusterID)
		} else {
			rbacErr = d.RBAC.Authorize(actor, "compliance", "read", nil)
		}
		if rbacErr != nil {
			if errors.Is(rbacErr, rbac.ErrForbidden) {
				apierr.Write(w, apierr.Forbidden("insufficient permissions for this bundle"))
				return
			}
			apierr.Write(w, apierr.Internal(slog.Default(), rbacErr))
			return
		}
	}
	_, body, err := pgbccompliance.Generate(r.Context(), d.Pool, framework, clusterID, period, by)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="bundle.zip"`)
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
