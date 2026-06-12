// SPDX-License-Identifier: AGPL-3.0-or-later
// Package clusters wires the REST endpoints for /clusters.
package clusters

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

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	"github.com/pgbelaycrew/console/internal/auth/pki"
	pgbcclusters "github.com/pgbelaycrew/console/internal/clusters"
	"github.com/pgbelaycrew/console/internal/domain"
	pgbcevents "github.com/pgbelaycrew/console/internal/events"
)

// Deps groups the cluster handler dependencies.
type Deps struct {
	Store            *pgbcclusters.Store
	EnrollmentTokens *pki.EnrollmentTokenManager
	Approvals        *approvals.Engine
	Audit            *audit.Logger
	Bus              *pgbcevents.Memory
	// AgentEnrollURL is baked into the self-describing enrollment
	// token so the operator only has to copy/paste a single
	// `pgbelaycrew enroll --token=pgbcv1.…` line. Empty value
	// disables the compound form and the response degrades to the
	// legacy `token` field only.
	AgentEnrollURL string
	// CA holds the active *pki.CA. Read at request time (rather than
	// at router-build time) so a fresh boot — where the CA is loaded
	// later by the seal manager's OnUnseal hook — still produces a
	// valid CASPKI fingerprint when EnrollToken finally runs.
	CA *pki.Holder
}

// List handles GET /api/v1/clusters.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// D11: honor the `limit` query param. It was previously parsed as a
	// time.Duration and discarded, silently pinning pagination at 50. Parse it
	// as an integer and clamp to a sane range.
	limit := 50
	if v := q.Get("limit"); v != "" {
		if l, err := strconv.Atoi(v); err == nil && l > 0 {
			if l > 200 {
				l = 200
			}
			limit = l
		}
	}
	clusters, err := d.Store.List(r.Context(), nil, nil, limit, q.Get("criticality"), q.Get("health"), q.Get("q"))
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": clusters, "next_cursor": nil})
}

// Create handles POST /api/v1/clusters.
func (d *Deps) Create(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Name             string     `json:"name"`
		Description      string     `json:"description"`
		Criticality      string     `json:"criticality"`
		RtoTargetSeconds int        `json:"rtoTargetSeconds"`
		RpoTargetSeconds int        `json:"rpoTargetSeconds"`
		StorageBackendID *uuid.UUID `json:"storageBackendId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	c, err := d.Store.Create(r.Context(), pgbcclusters.CreateInput{
		Name: body.Name, Description: body.Description, Criticality: body.Criticality,
		RtoTargetSeconds: body.RtoTargetSeconds, RpoTargetSeconds: body.RpoTargetSeconds,
		StorageBackendID: body.StorageBackendID,
	})
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "cluster.created", ResourceType: "cluster", ResourceID: &c.ID, Status: "success",
		Details: map[string]any{"name": c.Name, "criticality": c.Criticality},
	})
	d.publish(r.Context(), "cluster.created", c.ID.String(), map[string]any{
		"id":          c.ID,
		"name":        c.Name,
		"criticality": c.Criticality,
		"actor":       actor.Email,
	})
	writeJSON(w, http.StatusCreated, c)
}

// Get handles GET /api/v1/clusters/{id}.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	c, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcclusters.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("cluster not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// Update handles PATCH /api/v1/clusters/{id}.
func (d *Deps) Update(w http.ResponseWriter, r *http.Request) {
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
	var body pgbcclusters.UpdateInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	c, err := d.Store.Update(r.Context(), id, body)
	if err != nil {
		if errors.Is(err, pgbcclusters.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("cluster not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "cluster.updated", ResourceType: "cluster", ResourceID: &c.ID, Status: "success",
	})
	d.publish(r.Context(), "cluster.updated", c.ID.String(), map[string]any{
		"id":    c.ID,
		"name":  c.Name,
		"actor": actor.Email,
	})
	writeJSON(w, http.StatusOK, c)
}

// Delete handles DELETE /api/v1/clusters/{id}.
// 409 unless the approval request is granted (handler does NOT trigger the
// callback here; the approvals.Engine does that synchronously).
func (d *Deps) Delete(w http.ResponseWriter, r *http.Request) {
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
	c, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("cluster not found"))
		return
	}
	if c.PendingDeletion == nil {
		apierr.Write(w, apierr.Conflict("must request deletion first via /deletion-request"))
		return
	}
	// The approvals engine calls SoftDelete via its callback; if we got here
	// without the callback firing, approvals are still pending.
	apierr.Write(w, apierr.Conflict("approvals pending"))
	_ = actor // audit on the actual delete is performed by the callback
}

// RequestDeletion opens an approval request and stores pending_deletion.
func (d *Deps) RequestDeletion(w http.ResponseWriter, r *http.Request) {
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
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Reason == "" {
		apierr.Write(w, apierr.UnprocessableEntity("reason required"))
		return
	}
	if _, err := d.Store.Get(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("cluster not found"))
		return
	}
	pd := &domain.ClusterDeletionRequest{
		RequestedBy: actor.Email, RequestedAt: time.Now().UTC(), Reason: &body.Reason,
	}
	if err := d.Store.SetPendingDeletion(r.Context(), id, pd); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// 4-eyes: the requester opens the deletion (without auto-approving
	// themselves), one other admin must approve. Setting required=2 here
	// would mean the requester plus *two* additional approvers — that
	// contradicts the UI copy ("A second administrator must approve")
	// and made the second-account "Approve & delete" click silently
	// fall short of the threshold.
	if _, err := d.Approvals.Open(r.Context(), "cluster.delete", id, actor.UserID, 1, nil); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	c, _ := d.Store.Get(r.Context(), id)
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "cluster.deletion-requested", ResourceType: "cluster", ResourceID: &id, Status: "info",
		Details: map[string]any{"reason": body.Reason},
	})
	writeJSON(w, http.StatusAccepted, c)
}

// CancelDeletion drops a pending deletion request.
func (d *Deps) CancelDeletion(w http.ResponseWriter, r *http.Request) {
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
	if err := d.Store.SetPendingDeletion(r.Context(), id, nil); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// Also move the open approval request to 'cancelled'. Clearing only
	// pending_deletion used to leave the approval 'pending', so a second
	// admin could later approve a deletion that was already called off, and a
	// re-request would dedupe onto this requester's stale row (defeating
	// separation of duty). Transitioning it out of 'pending' fixes both (#5).
	if d.Approvals != nil {
		if err := d.Approvals.Cancel(r.Context(), "cluster.delete", id); err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
	}
	c, _ := d.Store.Get(r.Context(), id)
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "cluster.cancel-deletion", ResourceType: "cluster", ResourceID: &id, Status: "info",
	})
	writeJSON(w, http.StatusOK, c)
}

// EnrollToken is the admin-facing endpoint that returns a one-shot token.
func (d *Deps) EnrollToken(w http.ResponseWriter, r *http.Request) {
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
	if _, err := d.Store.Get(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("cluster not found"))
		return
	}
	tok, err := d.EnrollmentTokens.Issue(r.Context(), id, actor.UserID, time.Hour)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// The CA fingerprint is intentionally left empty: typical deployments
	// front the enrollment endpoint with a public CA (Let's Encrypt) so
	// pinning to the internal CA's SPKI can't match the chain the agent
	// sees. The bootstrap hop's trust = system trust + DNS + one-shot
	// secret; the internal CA is delivered in the enrollment response and
	// used for every subsequent gRPC connection.
	compound, _ := pki.BuildCompoundToken(pki.CompoundClaims{
		URL:         d.AgentEnrollURL,
		Secret:      tok.Token,
		ExpiresUnix: tok.ExpiresAt.Unix(),
		ClusterID:   tok.ClusterID.String(),
	})
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":         tok.Token,
		"compoundToken": compound,
		"consoleUrl":    d.AgentEnrollURL,
		"expiresAt":     tok.ExpiresAt,
	})
}

// Health is a quick KPI snapshot — RTO/RPO derived.
func (d *Deps) Health(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	c, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("cluster not found"))
		return
	}
	rpoOk := c.RpoMeasuredSeconds == nil || *c.RpoMeasuredSeconds <= c.RpoTargetSeconds
	rtoOk := c.RtoMeasuredSeconds == nil || *c.RtoMeasuredSeconds <= c.RtoTargetSeconds
	writeJSON(w, http.StatusOK, map[string]any{
		"rpo": map[string]any{"value": c.RpoMeasuredSeconds, "ok": rpoOk},
		"rto": map[string]any{"value": c.RtoMeasuredSeconds, "ok": rtoOk},
	})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// publish is a thin convenience wrapper over the events bus. Best-effort:
// publish failures should never break the request, so the error is dropped.
// The bus is also optional in tests where the handler is constructed without
// one — the nil check keeps existing tests green.
func (d *Deps) publish(ctx context.Context, evtType, clusterID string, payload map[string]any) {
	if d.Bus == nil {
		return
	}
	_ = d.Bus.Publish(ctx, pgbcevents.Event{
		Type: evtType, ClusterID: clusterID, Payload: payload,
	})
}
