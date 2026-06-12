// SPDX-License-Identifier: AGPL-3.0-or-later
package agents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	pgbcevents "github.com/pgbelaycrew/console/internal/events"
)

// Watchdog scans the `agents` table on a schedule. Agents whose last
// heartbeat is older than the degraded threshold are flagged; older than
// the offline threshold are flagged offline. EPIC-BE-11 turns these
// transitions into SSE events.
type Watchdog struct {
	pool           *pgxpool.Pool
	bus            *pgbcevents.Memory
	DegradedThresh time.Duration
	OfflineThresh  time.Duration
}

func NewWatchdog(pool *pgxpool.Pool) *Watchdog {
	return &Watchdog{pool: pool, DegradedThresh: 30 * time.Second, OfflineThresh: 90 * time.Second}
}

// WithBus attaches the in-memory event bus so HealthRoll can announce
// transitions over SSE. Without it, the rollup still updates the DB but
// the UI keeps showing stale `cluster.health` until the operator hard-
// refreshes the page (the cluster store only reloads on cluster.* SSE
// events). Optional — call sites that don't need eventing can skip it.
func (w *Watchdog) WithBus(bus *pgbcevents.Memory) *Watchdog {
	w.bus = bus
	return w
}

// Tick is called by a river cron job. It runs idempotently against the
// `agents` table.
func (w *Watchdog) Tick(ctx context.Context) error {
	const q = `
		UPDATE agents SET status = CASE
			WHEN last_seen_at IS NULL THEN status
			WHEN now() - last_seen_at > $2 THEN 'offline'::agent_status_kind
			WHEN now() - last_seen_at > $1 THEN 'degraded'::agent_status_kind
			ELSE status
		END
		WHERE revoked_at IS NULL
	`
	_, err := w.pool.Exec(ctx, q, w.DegradedThresh, w.OfflineThresh)
	return err
}

// HealthRoll updates clusters.health based on the worst *active*
// agent's status. Revoked rows (left behind by re-enrollment) keep
// their last status forever, so we must scope every EXISTS subquery
// to `revoked_at IS NULL` — otherwise a historical offline row pins
// the cluster on `critical` indefinitely.
//
// Returns the IDs of clusters whose health column actually changed
// (caller publishes `cluster.updated` for each so the UI store reloads
// without a hard refresh).
func (w *Watchdog) HealthRoll(ctx context.Context) error {
	const q = `
		UPDATE clusters c SET health = next.health
		  FROM (
			SELECT id, CASE
				WHEN NOT EXISTS (
					SELECT 1 FROM agents WHERE cluster_id = c.id AND revoked_at IS NULL
				) THEN 'unknown'::cluster_health
				WHEN EXISTS (
					SELECT 1 FROM agents
					 WHERE cluster_id = c.id AND revoked_at IS NULL AND status = 'offline'
				) THEN 'critical'::cluster_health
				WHEN EXISTS (
					SELECT 1 FROM agents
					 WHERE cluster_id = c.id AND revoked_at IS NULL AND status = 'degraded'
				) THEN 'warning'::cluster_health
				ELSE 'healthy'::cluster_health
			END AS health
			FROM clusters c
			WHERE c.deleted_at IS NULL
		  ) AS next
		WHERE c.id = next.id AND c.health <> next.health
		RETURNING c.id, c.health
	`
	rows, err := w.pool.Query(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	type changed struct {
		id     uuid.UUID
		health string
	}
	var changes []changed
	for rows.Next() {
		var ch changed
		if err := rows.Scan(&ch.id, &ch.health); err != nil {
			return err
		}
		changes = append(changes, ch)
	}
	if w.bus != nil {
		for _, ch := range changes {
			_ = w.bus.Publish(ctx, pgbcevents.Event{
				Type:      "cluster.updated",
				ClusterID: ch.id.String(),
				Payload:   map[string]any{"id": ch.id.String(), "health": ch.health},
			})
		}
	}
	return nil
}
