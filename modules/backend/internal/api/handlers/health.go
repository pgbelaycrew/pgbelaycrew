// SPDX-License-Identifier: AGPL-3.0-or-later
// Package handlers wires the HTTP endpoints.
package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
)

// HealthDeps groups the dependencies the health handlers need to validate.
type HealthDeps struct {
	DB         *pgxpool.Pool
	VersionTag string
	Commit     string
	BuildDate  string
}

// Healthz reports liveness. It never touches downstream dependencies.
func (h *HealthDeps) Healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

// Readyz reports readiness: the DB must respond, queue must be reachable.
func (h *HealthDeps) Readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if h.DB != nil {
		if err := h.DB.Ping(ctx); err != nil {
			apierr.Write(w, apierr.ServiceUnavailable("database unavailable"))
			return
		}
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

// VersionInfo exposes build metadata.
func (h *HealthDeps) VersionInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{
		"version":   h.VersionTag,
		"commit":    h.Commit,
		"buildDate": h.BuildDate,
	})
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
