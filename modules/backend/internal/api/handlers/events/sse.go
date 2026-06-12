// SPDX-License-Identifier: AGPL-3.0-or-later
// Package events implements the SSE endpoint that streams events to
// connected UI clients. RBAC filtering happens HERE, per-event: the bus
// fans out every event to every subscriber, so the stream must drop any
// event for a cluster the requesting actor cannot read. (The package
// comment previously claimed the bus filtered by RBAC — it does not.)
package events

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbcevents "github.com/pgbelaycrew/console/internal/events"
)

type Deps struct {
	Bus *pgbcevents.Memory
	// RBAC scopes the stream to clusters the actor may read. Events with a
	// cluster_id the actor cannot read are dropped before they're written.
	RBAC *rbac.Engine
}

// Stream is the SSE handler.
func (d *Deps) Stream(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		apierr.Write(w, apierr.InternalServerError("flusher not supported"))
		return
	}
	// Clear the server's WriteTimeout for this connection: SSE is a
	// long-lived stream, and the http.Server write deadline (60s) is a
	// per-connection deadline that isn't reset per write, so without this
	// the stream would be killed ~every minute even though SSE is on the
	// no-Timeout sub-router (WP-G).
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Time{})
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, cancel := d.Bus.Subscribe(r.Context(), pgbcevents.Filter{})
	defer cancel()

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	_, _ = fmt.Fprintf(w, ": connected at %s\n\n", time.Now().UTC().Format(time.RFC3339))
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprintf(w, ": ping %s\n\n", time.Now().UTC().Format(time.RFC3339))
			flusher.Flush()
		case ev, alive := <-ch:
			if !alive {
				return
			}
			// Per-event RBAC: drop cluster-scoped events the actor cannot
			// read. Events with no cluster_id are global/system events
			// (visible to any authenticated user). A nil RBAC engine
			// (shouldn't happen in prod) fails closed for scoped events.
			if ev.ClusterID != "" {
				cid, perr := uuid.Parse(ev.ClusterID)
				if perr != nil {
					continue
				}
				if d.RBAC == nil || d.RBAC.Authorize(actor, "cluster", "read", &cid) != nil {
					continue
				}
			}
			body, err := json.Marshal(ev.Payload)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, body)
			flusher.Flush()
		}
	}
}
