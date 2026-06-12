// SPDX-License-Identifier: AGPL-3.0-or-later
// Package agentevents exposes the gRPC control-plane event log
// (agent connect/disconnect, auth failures, command dispatch outcomes)
// recorded by the gRPC server into event_log. Backs the UI's
// "Agent events" page so operators can debug agent↔console issues
// without shelling into the console host for journald.
package agentevents

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

type Deps struct {
	Pool *pgxpool.Pool
	RBAC *rbac.Engine
}

// maxLimit caps a single page; same rationale as the audit log's cap —
// payload is JSONB of arbitrary shape, keep worst-case response bounded.
const maxLimit = 500

// Entry is one control-plane event, shaped for the UI.
type Entry struct {
	ID         uuid.UUID      `json:"id"`
	Type       string         `json:"type"`
	ClusterID  *uuid.UUID     `json:"clusterId"`
	OccurredAt time.Time      `json:"occurredAt"`
	Payload    map[string]any `json:"payload"`
}

// List returns recent agent.grpc.* events, newest first. Optional filters:
// ?clusterId=<uuid> and ?limit=<n>. Gated on audit:read — it's an
// operational/forensic log, same audience as the audit trail.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	if d.RBAC != nil {
		actor, problem := apimw.RequireActor(r.Context())
		if problem != nil {
			apierr.Write(w, problem)
			return
		}
		if err := d.RBAC.Authorize(actor, "audit", "read", nil); err != nil {
			apierr.Write(w, apierr.Forbidden("insufficient permissions"))
			return
		}
	}

	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > maxLimit {
		limit = maxLimit
	}

	q := `
		SELECT id, type, cluster_id, occurred_at, payload
		  FROM event_log
		 WHERE type LIKE 'agent.grpc.%'`
	args := []any{}
	if v := r.URL.Query().Get("clusterId"); v != "" {
		cid, err := uuid.Parse(v)
		if err != nil {
			apierr.Write(w, apierr.BadRequest("invalid clusterId"))
			return
		}
		args = append(args, cid)
		q += " AND cluster_id = $1"
	}
	args = append(args, limit)
	q += " ORDER BY occurred_at DESC LIMIT $" + strconv.Itoa(len(args))

	rows, err := d.Pool.Query(r.Context(), q, args...)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		var payload []byte
		if err := rows.Scan(&e.ID, &e.Type, &e.ClusterID, &e.OccurredAt, &payload); err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
		e.Payload = map[string]any{}
		_ = json.Unmarshal(payload, &e.Payload)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
