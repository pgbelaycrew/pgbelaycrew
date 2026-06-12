// SPDX-License-Identifier: AGPL-3.0-or-later
// Package notifications wires REST endpoints for webhook destinations,
// deliveries, and email destinations.
package notifications

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbcnotif "github.com/pgbelaycrew/console/internal/notifications"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
)

type Deps struct {
	Pool       *pgxpool.Pool
	Store      *pgbcnotif.Store
	Dispatcher *pgbcnotif.Dispatcher

	// RBAC gates the webhook/email destination write and read-history
	// endpoints. When nil (engine not yet wired by the router WP) authz is
	// skipped and only URL validation + WriteGate apply — see authorize().
	RBAC *rbac.Engine

	// AllowInsecureWebhookURL permits http:// webhook destinations and
	// AllowPrivateWebhookEgress permits private/loopback targets. Both default
	// to false (strict https + public-only), matching production. They mirror
	// the dispatcher's allowPrivate harness flag; wiring them from config is
	// deferred to the router/main WP (NOTE in the WP6 report).
	AllowInsecureWebhookURL   bool
	AllowPrivateWebhookEgress bool
}

// authorizeDestination enforces authz for a destination scoped to clusterID.
// A cluster-scoped destination requires cluster:manage on that cluster; a
// global (nil cluster) destination requires the org-wide notification:manage.
// When RBAC is unwired (nil), it falls back to RequireActor so the endpoint is
// still authenticated and gated by WriteGate; this authz gap is tracked for a
// follow-up.
func (d *Deps) authorizeDestination(r *http.Request, clusterID *uuid.UUID) *apierr.Problem {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		return problem
	}
	if d.RBAC == nil {
		return nil
	}
	var err error
	if clusterID != nil {
		err = d.RBAC.Authorize(actor, "cluster", "manage", clusterID)
	} else {
		err = d.RBAC.Authorize(actor, "notification", "manage", nil)
	}
	if err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			return apierr.Forbidden("insufficient permissions for notification destination")
		}
		return apierr.Internal(slog.Default(), err)
	}
	return nil
}

// authorizeWebhook resolves a webhook destination's owning cluster and
// authorizes the actor against it (D5). A missing destination yields 404 so we
// don't leak existence to an unauthorized caller.
func (d *Deps) authorizeWebhook(r *http.Request, id uuid.UUID) *apierr.Problem {
	dest, err := d.Store.GetWebhook(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcnotif.ErrNotFound) {
			return apierr.NotFound("not found")
		}
		return apierr.Internal(slog.Default(), err)
	}
	return d.authorizeDestination(r, dest.ClusterID)
}

// authorizeDeliveryDest resolves the destination behind a delivery id and
// authorizes against its owning cluster (D5, used by RetryDelivery).
func (d *Deps) authorizeDeliveryDest(r *http.Request, deliveryID uuid.UUID) *apierr.Problem {
	var clusterID *uuid.UUID
	err := d.Pool.QueryRow(r.Context(),
		`SELECT de.cluster_id FROM webhook_deliveries wd
		 JOIN webhook_destinations de ON de.id = wd.destination_id
		 WHERE wd.id = $1`, deliveryID).Scan(&clusterID)
	if err != nil {
		// No row → unknown delivery; report 404 without leaking existence.
		return apierr.NotFound("not found")
	}
	return d.authorizeDestination(r, clusterID)
}

// authorizeEmail resolves an email destination's owning cluster and
// authorizes the actor against it (D5).
func (d *Deps) authorizeEmail(r *http.Request, id uuid.UUID) *apierr.Problem {
	var clusterID *uuid.UUID
	err := d.Pool.QueryRow(r.Context(),
		`SELECT cluster_id FROM email_destinations WHERE id = $1`, id).Scan(&clusterID)
	if err != nil {
		return apierr.NotFound("not found")
	}
	return d.authorizeDestination(r, clusterID)
}

// validateWebhookURL enforces the D1 destination checks (https/no-userinfo/
// host parses) and routes the URL through the SSRF guard (resolve + reject
// private/loopback/link-local/metadata) before it is persisted or tested.
func (d *Deps) validateWebhookURL(r *http.Request, rawURL string) *apierr.Problem {
	if err := pgbcstorage.ValidateEgressURL(r.Context(), rawURL, d.AllowInsecureWebhookURL, d.AllowPrivateWebhookEgress); err != nil {
		return apierr.BadRequest("invalid webhook url: " + err.Error())
	}
	return nil
}

// ListWebhooks returns every webhook destination.
func (d *Deps) ListWebhooks(w http.ResponseWriter, r *http.Request) {
	out, err := d.Store.ListWebhooks(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateWebhook creates a webhook destination.
func (d *Deps) CreateWebhook(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Name        string     `json:"name"`
		ClusterID   *uuid.UUID `json:"clusterId"`
		Type        string     `json:"type"`
		URL         string     `json:"url"`
		Secret      string     `json:"secret"`
		EventFilter []string   `json:"eventFilter"`
		Enabled     bool       `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if problem := d.authorizeDestination(r, body.ClusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.validateWebhookURL(r, body.URL); problem != nil {
		apierr.Write(w, problem)
		return
	}
	out, err := d.Store.CreateWebhook(r.Context(), pgbcnotif.CreateInput{
		Name: body.Name, ClusterID: body.ClusterID, Type: body.Type,
		URL: body.URL, Secret: body.Secret, EventFilter: body.EventFilter,
		Enabled: body.Enabled, CreatedBy: actor.UserID,
	})
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// UpdateWebhook patches a destination.
func (d *Deps) UpdateWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		Name        string   `json:"name"`
		URL         string   `json:"url"`
		EventFilter []string `json:"eventFilter"`
		Enabled     bool     `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if problem := d.authorizeWebhook(r, id); problem != nil {
		apierr.Write(w, problem)
		return
	}
	// URL is optional on update (COALESCE keeps the existing value); only
	// re-validate when the caller supplies a new one.
	if body.URL != "" {
		if problem := d.validateWebhookURL(r, body.URL); problem != nil {
			apierr.Write(w, problem)
			return
		}
	}
	out, err := d.Store.UpdateWebhook(r.Context(), id, pgbcnotif.CreateInput{
		Name: body.Name, URL: body.URL, EventFilter: body.EventFilter, Enabled: body.Enabled,
	})
	if err != nil {
		if errors.Is(err, pgbcnotif.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteWebhook removes a destination.
func (d *Deps) DeleteWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if problem := d.authorizeWebhook(r, id); problem != nil {
		apierr.Write(w, problem)
		return
	}
	if err := d.Store.DeleteWebhook(r.Context(), id); err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// TestWebhook enqueues a test event.
func (d *Deps) TestWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	dest, derr := d.Store.GetWebhook(r.Context(), id)
	if derr != nil {
		if errors.Is(derr, pgbcnotif.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), derr))
		return
	}
	if problem := d.authorizeDestination(r, dest.ClusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	// Re-validate the stored URL through the SSRF guard before queueing a test
	// delivery, in case the row predates create-time validation.
	if problem := d.validateWebhookURL(r, dest.URL); problem != nil {
		apierr.Write(w, problem)
		return
	}
	if _, err := d.Store.EnqueueDelivery(r.Context(), id, "webhook.test", map[string]any{
		"message": "test from pgbelaycrew", "ts": time.Now().UTC(),
	}); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Deliveries returns delivery history.
func (d *Deps) Deliveries(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if problem := d.authorizeWebhook(r, id); problem != nil {
		apierr.Write(w, problem)
		return
	}
	const q = `
		SELECT id, event_type, attempts, last_attempt_at, last_status_code, last_error,
		       delivered_at, next_retry_at, abandoned_at
		FROM webhook_deliveries WHERE destination_id = $1 ORDER BY id DESC LIMIT 100
	`
	rows, err := d.Pool.Query(r.Context(), q, id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		row := map[string]any{}
		var delID uuid.UUID
		var eventType string
		var attempts int
		var lastAttempt, deliveredAt, nextRetry, abandonedAt *string
		var lastCode *int
		var lastError *string
		if err := rows.Scan(&delID, &eventType, &attempts, &lastAttempt, &lastCode, &lastError, &deliveredAt, &nextRetry, &abandonedAt); err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
		row["id"] = delID
		row["eventType"] = eventType
		row["attempts"] = attempts
		row["lastAttemptAt"] = lastAttempt
		row["lastStatusCode"] = lastCode
		row["lastError"] = lastError
		row["deliveredAt"] = deliveredAt
		row["nextRetryAt"] = nextRetry
		row["abandonedAt"] = abandonedAt
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": nil})
}

// RetryDelivery re-queues a delivery.
func (d *Deps) RetryDelivery(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if problem := d.authorizeDeliveryDest(r, id); problem != nil {
		apierr.Write(w, problem)
		return
	}
	_, err = d.Pool.Exec(r.Context(),
		`UPDATE webhook_deliveries SET next_retry_at = now(), abandoned_at = NULL WHERE id = $1`, id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// EmailList returns email destinations.
func (d *Deps) EmailList(w http.ResponseWriter, r *http.Request) {
	const q = `SELECT id, address, cluster_id, event_filter, enabled FROM email_destinations ORDER BY created_at`
	rows, err := d.Pool.Query(r.Context(), q)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var addr string
		var clusterID *uuid.UUID
		var filter []byte
		var enabled bool
		if err := rows.Scan(&id, &addr, &clusterID, &filter, &enabled); err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
		var f []string
		_ = json.Unmarshal(filter, &f)
		out = append(out, map[string]any{
			"id": id, "address": addr, "clusterId": clusterID,
			"eventFilter": f, "enabled": enabled,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// EmailCreate creates an email destination.
func (d *Deps) EmailCreate(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Address     string     `json:"address"`
		ClusterID   *uuid.UUID `json:"clusterId"`
		EventFilter []string   `json:"eventFilter"`
		Enabled     bool       `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if problem := d.authorizeDestination(r, body.ClusterID); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id := uuid.New()
	filter, _ := json.Marshal(body.EventFilter)
	const q = `
		INSERT INTO email_destinations (id, address, cluster_id, event_filter, enabled, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	if _, err := d.Pool.Exec(r.Context(), q, id, body.Address, body.ClusterID, filter, body.Enabled, actor.UserID); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "address": body.Address, "enabled": body.Enabled})
}

// EmailUpdate patches an email destination.
func (d *Deps) EmailUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		EventFilter []string `json:"eventFilter"`
		Enabled     bool     `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if problem := d.authorizeEmail(r, id); problem != nil {
		apierr.Write(w, problem)
		return
	}
	filter, _ := json.Marshal(body.EventFilter)
	if _, err := d.Pool.Exec(r.Context(),
		`UPDATE email_destinations SET event_filter = $2, enabled = $3 WHERE id = $1`,
		id, filter, body.Enabled,
	); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

// EmailDelete removes a destination.
func (d *Deps) EmailDelete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if problem := d.authorizeEmail(r, id); problem != nil {
		apierr.Write(w, problem)
		return
	}
	if _, err := d.Pool.Exec(r.Context(), `DELETE FROM email_destinations WHERE id = $1`, id); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
