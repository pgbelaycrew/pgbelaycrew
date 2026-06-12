// SPDX-License-Identifier: AGPL-3.0-or-later
package handlers

import (
	"context"
	"net/http"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SystemDeps surfaces the small "system info" endpoints (EPIC-BE-12).
type SystemDeps struct {
	DB        *pgxpool.Pool
	StartedAt time.Time
	Version   string
	Commit    string
	BuildDate string
}

// Info reports build + uptime + dependency identifiers.
func (d *SystemDeps) Info(w http.ResponseWriter, _ *http.Request) {
	uptime := time.Since(d.StartedAt)
	body := map[string]any{
		"version":   d.Version,
		"commit":    d.Commit,
		"buildDate": d.BuildDate,
		"goVersion": runtime.Version(),
		"uptimeSec": int(uptime.Seconds()),
		"dependencies": map[string]any{
			"postgres": "pgx/v5",
			"queue":    "river/v0.13",
			"openapi":  "kin-openapi",
		},
	}
	writeJSON(w, body)
}

// HealthFull walks every sub-system and returns a structured health table.
//
// Honesty (D10): only the DB is actually reachable from this handler's deps,
// so it gets a real ping. The queue/events/oidc/masterKey subsystems aren't
// wired into SystemDeps and were previously reported as a static "ok"/"loaded"
// that never reflected reality — they are now labelled "not-probed" so the ops
// surface doesn't claim a health it never checked.
func (d *SystemDeps) HealthFull(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{
		"db":        probe(r.Context(), d.DB),
		"queue":     "not-probed",
		"events":    "not-probed",
		"oidc":      "not-probed",
		"masterKey": "not-probed",
	}
	writeJSON(w, body)
}

// probe runs a real connectivity ping against the pool (cheap: a pooled
// round-trip with a short deadline) rather than the previous non-nil check.
func probe(ctx context.Context, pool *pgxpool.Pool) string {
	if pool == nil {
		return "skipped"
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		return "unreachable"
	}
	return "ok"
}
