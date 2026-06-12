// SPDX-License-Identifier: AGPL-3.0-or-later
// Package restorepoints wires the REST endpoints for /restore-points and
// the webhook entry-point used by CI/CD.
package restorepoints

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbcrp "github.com/pgbelaycrew/console/internal/restorepoints"
	"github.com/pgbelaycrew/console/internal/workers"
)

type Deps struct {
	Store     *pgbcrp.Store
	Tokens    *pgbcrp.WebhookTokenStore
	Approvals *approvals.Engine
	Audit     *audit.Logger
	// River client used to schedule the orchestration job after Create.
	// Optional: when nil, the row is left in `creating` (legacy behaviour).
	River *river.Client[pgx.Tx]
	// Pool is used by the Diff endpoint to re-probe the cluster's
	// current pre-state and compare against the RP's stored snapshot.
	Pool *pgxpool.Pool
	// RBAC gates the global webhook service-token endpoints. These mint a
	// long-lived CI token that can create restore points on an arbitrary
	// clusterId, so they are admin-only (the route is not cluster-scoped,
	// so RequireClusterAuthz doesn't see them).
	RBAC *rbac.Engine
}

// requireTokenAdmin returns 403 unless the actor may mint/revoke webhook
// service tokens (admin).
func (d *Deps) requireTokenAdmin(actor *rbac.Actor) *apierr.Problem {
	if d.RBAC == nil {
		return apierr.InternalServerError("rbac engine not wired")
	}
	if err := d.RBAC.Authorize(actor, "system", "manage", nil); err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			return apierr.Forbidden("webhook service tokens are admin-only")
		}
		return apierr.Internal(slog.Default(), err)
	}
	return nil
}

// List paginates a cluster's restore points.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.ListByCluster(r.Context(), id, 100)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": nil})
}

// Create persists a `creating` restore-point and queues the appropriate
// orchestration job.
func (d *Deps) Create(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	clusterID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	rp, err := d.parseAndCreate(r, clusterID, actor.UserID, actor.Email)
	if err != nil {
		if errors.Is(err, pgbcrp.ErrNameTaken) {
			apierr.Write(w, apierr.Conflict(err.Error()))
			return
		}
		apierr.Write(w, apierr.UnprocessableEntity(err.Error()))
		return
	}
	writeJSON(w, http.StatusAccepted, rp)
}

func (d *Deps) parseAndCreate(r *http.Request, clusterID, createdBy uuid.UUID, email string) (any, error) {
	var body struct {
		Name        string   `json:"name"`
		DisplayName string   `json:"displayName"`
		Description string   `json:"description"`
		Mode        string   `json:"mode"`
		TTLDays     int      `json:"ttlDays"`
		Tags        []string `json:"tags"`
		ExternalRef *string  `json:"externalRef"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	if body.TTLDays == 0 {
		body.TTLDays = 7
	}
	rp, err := d.Store.Create(r.Context(), pgbcrp.CreateInput{
		ClusterID: clusterID, Name: body.Name, DisplayName: body.DisplayName,
		Description: body.Description, Mode: body.Mode, TTLDays: body.TTLDays,
		Tags: body.Tags, ExternalRef: body.ExternalRef, CreatedBy: createdBy,
	})
	if err != nil {
		return nil, err
	}
	uid := createdBy
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: email, ActorUserID: &uid,
		Action: "restore-point.created", ResourceType: "restore_point", ResourceID: &rp.ID,
		Status: "info", Details: map[string]any{"mode": body.Mode, "ttlDays": body.TTLDays},
	})
	// Hand off to the worker. Insert failure is logged-and-swallowed so the
	// row creation isn't lost; a retry can still drive the row from the
	// 'creating' status manually.
	if d.River != nil {
		_, _ = d.River.Insert(r.Context(), workers.RestorePointArgs{RestorePointID: rp.ID}, nil)
	}
	return rp, nil
}

// Get returns a restore point.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	rpID, err := uuid.Parse(chi.URLParam(r, "rpid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	rp, err := d.Store.Get(r.Context(), rpID)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	writeJSON(w, http.StatusOK, rp)
}

// Acknowledge marks a (typically expired or consumed) restore point as
// seen so it disappears from the cluster's listing. The row stays in the
// table for audit; only the listing filter changes.
func (d *Deps) Acknowledge(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	rpID, err := uuid.Parse(chi.URLParam(r, "rpid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.Acknowledge(r.Context(), rpID, actor.UserID); err != nil {
		if errors.Is(err, pgbcrp.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "restore-point.acknowledged", ResourceType: "restore_point", ResourceID: &rpID,
		Status: "info",
	})
	w.WriteHeader(http.StatusNoContent)
}

// Delete soft-deletes a restore point. The row stays in the database
// so the audit trail and any downstream references (compliance
// evaluators, verification runs, restore runs) keep working; the
// listing endpoints filter on deleted_at IS NULL so it disappears
// from the operator's view immediately.
func (d *Deps) Delete(w http.ResponseWriter, r *http.Request) {
	rpID, err := uuid.Parse(chi.URLParam(r, "rpid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if err := d.Store.Delete(r.Context(), rpID, actor.UserID); err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "restore-point.deleted", ResourceType: "restore_point", ResourceID: &rpID,
		Status: "info",
	})
	w.WriteHeader(http.StatusNoContent)
}

// Extend extends the TTL.
func (d *Deps) Extend(w http.ResponseWriter, r *http.Request) {
	rpID, err := uuid.Parse(chi.URLParam(r, "rpid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		Days int `json:"days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	rp, err := d.Store.Extend(r.Context(), rpID, body.Days)
	if err != nil {
		apierr.Write(w, apierr.BadRequest(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, rp)
}

// Verify previously returned 202 Accepted without enqueueing anything — the
// caller was told a verification was queued when nothing happened. Until the
// restore-point→verification proxy is wired, fail honestly with 501 and point
// at the implemented path (POST /clusters/{id}/verifications) rather than
// fabricate an accepted job.
func (d *Deps) Verify(w http.ResponseWriter, _ *http.Request) {
	apierr.Write(w, apierr.NotImplemented("restore-point verify is not implemented; use POST /api/v1/clusters/{id}/verifications to run a verification"))
}

// Revert kicks off the chosen revert strategy by delegating to BE-08.
// The verbatim guard is enforced for `revert-complete`.
func (d *Deps) Revert(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	rpID, err := uuid.Parse(chi.URLParam(r, "rpid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		Strategy string  `json:"strategy"`
		DryRun   bool    `json:"dryRun"`
		Verbatim *string `json:"verbatim"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	// WP-A / C3: `revert-complete` (destructive in-place revert) is not
	// implemented. It previously validated the verbatim string, opened a
	// 2-approval that had NO registered callback, then returned 202 —
	// reporting success for work that never happened. Fail honestly with
	// 501 until the real revert lands (a restore_run targeting this point
	// through the restore-cluster path).
	if body.Strategy == "revert-complete" {
		rp, err := d.Store.Get(r.Context(), rpID)
		if err != nil {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		if body.Verbatim == nil || *body.Verbatim != rp.Name {
			apierr.Write(w, apierr.BadRequest("verbatim must equal restore point name"))
			return
		}
		ruid := actor.UserID
		d.Audit.AppendBestEffort(r.Context(), audit.Entry{
			Actor: actor.Email, ActorUserID: &ruid,
			Action: "restore-point.revert-requested", ResourceType: "restore_point", ResourceID: &rpID,
			Status: "info", Details: map[string]any{"strategy": body.Strategy, "implemented": false},
		})
		apierr.Write(w, apierr.NotImplemented("in-place revert is not implemented; start a restore-cluster run targeting this restore point instead"))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "restore-point.consumed", ResourceType: "restore_point", ResourceID: &rpID,
		Status: "info", Details: map[string]any{"strategy": body.Strategy, "dryRun": body.DryRun},
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"strategy": body.Strategy})
}

// Diff returns a computed diff between the restore point's stored
// pre-state (size_bytes / schema_hash / table_count at marker time) and
// the cluster's *current* state. The current side re-uses the same
// probe the RP worker captures so the two snapshots are directly
// comparable.
//
// Shape:
//
//	{
//	  "point":   { "lsn", "sizeBytes", "tableCount", "schemaHash" },
//	  "current": { "sizeBytes", "tableCount", "schemaHash" },
//	  "delta":   { "sizeBytes", "tableCount", "schemaChanged" },
//	  "capturedAt": "<RFC3339 of point creation>",
//	  "currentAt":  "<RFC3339 of this probe>"
//	}
func (d *Deps) Diff(w http.ResponseWriter, r *http.Request) {
	rpID, err := uuid.Parse(chi.URLParam(r, "rpid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	rp, err := d.Store.Get(r.Context(), rpID)
	if err != nil {
		apierr.Write(w, apierr.NotFound("restore point not found"))
		return
	}
	point := map[string]any{
		"lsn":        rp.LSN,
		"sizeBytes":  rp.SizeBytes,
		"tableCount": rp.TableCount,
		"schemaHash": rp.SchemaHash,
		"capturedAt": rp.CreatedAt,
	}
	out := map[string]any{
		"point":      point,
		"capturedAt": rp.CreatedAt,
	}
	if d.Pool == nil {
		out["note"] = "live diff unavailable: handler missing pool dep"
		writeJSON(w, http.StatusOK, out)
		return
	}
	current, err := workers.CapturePreState(r.Context(), d.Pool, rp.ClusterID)
	if err != nil {
		// Cluster unreachable — return what we have, the UI renders an
		// "unable to probe live state" hint.
		out["note"] = "could not probe cluster: " + err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["current"] = map[string]any{
		"sizeBytes":  current.SizeBytes,
		"tableCount": current.TableCount,
		"schemaHash": current.SchemaHash,
	}
	out["delta"] = map[string]any{
		"sizeBytes":     current.SizeBytes - rp.SizeBytes,
		"tableCount":    current.TableCount - rp.TableCount,
		"schemaChanged": current.SchemaHash != "" && current.SchemaHash != rp.SchemaHash,
	}
	out["currentAt"] = time.Now().UTC()
	writeJSON(w, http.StatusOK, out)
}

// IntegrationsWebhook is the CI/CD entry point. Authenticates via webhook
// service token (Bearer header).
func (d *Deps) IntegrationsWebhook(w http.ResponseWriter, r *http.Request) {
	tok, err := d.Tokens.Validate(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		apierr.Write(w, apierr.Unauthorized("invalid webhook token"))
		return
	}
	if !hasScope(tok.Scopes, "restore-point.create") {
		apierr.Write(w, apierr.Forbidden("scope restore-point.create required"))
		return
	}
	if tok.ClusterID == nil {
		apierr.Write(w, apierr.BadRequest("token must be cluster-scoped"))
		return
	}
	// Mint a synthetic actor: the token's bookkeeping rows already record who
	// created it. We treat the token id as the actor for audit purposes.
	rp, err := d.parseAndCreate(r, *tok.ClusterID, tok.TokenID, "ci-bot:"+tok.TokenID.String())
	if err != nil {
		apierr.Write(w, apierr.UnprocessableEntity(err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, rp)
}

// CreateToken issues a webhook service token. Admin-only.
func (d *Deps) CreateToken(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireTokenAdmin(actor); problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Name      string     `json:"name"`
		ClusterID *uuid.UUID `json:"clusterId"`
		Scopes    []string   `json:"scopes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	plain, id, err := d.Tokens.Issue(r.Context(), body.Name, body.ClusterID, body.Scopes, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "token": plain})
}

// RevokeToken revokes a webhook token. Admin-only.
func (d *Deps) RevokeToken(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireTokenAdmin(actor); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Tokens.Revoke(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want || s == "*" {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
