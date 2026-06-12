// SPDX-License-Identifier: AGPL-3.0-or-later
package clusters

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/pgadmin"
)

// sizeCollectorConcurrency bounds how many primaries are probed in parallel
// per RefreshAll tick so a large fleet doesn't open an unbounded burst of
// outbound TCP+TLS connections.
const sizeCollectorConcurrency = 8

// SizeCollector polls each managed cluster's primary for its current
// SUM(pg_database_size(datname)) and persists it to clusters.live_size_bytes.
// Without this, the cluster overview's `sizeBytes` is frozen at the value
// recorded by the last successful backup_run, so growth between backups
// (seed scripts, normal workload writes) never shows up in the UI.
//
// The collector reuses the validation harness's hostname shortcut
// (`agent-X-primary` → `pg-X-primary`) shared by the backup/restore-point
// workers — production deployments will swap this for a routed DSN.
type SizeCollector struct {
	pool *pgxpool.Pool
	bus  events.Bus
}

func NewSizeCollector(pool *pgxpool.Pool, bus events.Bus) *SizeCollector {
	return &SizeCollector{pool: pool, bus: bus}
}

// RefreshAll walks every non-deleted cluster with an enrolled, non-revoked
// primary and updates its live_size_bytes. Errors per cluster are swallowed
// (an unreachable primary shouldn't blank a previously good reading); only
// the outer cluster-list query failure is bubbled up.
//
// `cluster.updated` is published on the bus only when the value actually
// changes, so SSE subscribers (UI store) reload at the cadence the data
// is moving — not on every tick.
func (s *SizeCollector) RefreshAll(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT c.id, a.hostname
		  FROM clusters c
		  JOIN agents a ON a.cluster_id = c.id
		 WHERE c.deleted_at IS NULL
		   AND a.role = 'primary'
		   AND a.revoked_at IS NULL
	`)
	if err != nil {
		return err
	}
	type target struct {
		id       uuid.UUID
		hostname string
	}
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.hostname); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, t)
	}
	rows.Close()

	// [H6] Bounded-concurrency fan-out: probe primaries in parallel with a
	// semaphore instead of serially `pgx.Connect`ing one cluster at a time.
	// Per-cluster errors stay swallowed in refreshOne, so the group never
	// returns an error — we only use it for the bounded worker pool + Wait.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(sizeCollectorConcurrency)
	for _, t := range targets {
		t := t
		g.Go(func() error {
			s.refreshOne(gctx, t.id, t.hostname)
			return nil
		})
	}
	_ = g.Wait()
	return nil
}

func (s *SizeCollector) refreshOne(ctx context.Context, clusterID uuid.UUID, pgHost string) {
	dsn, err := pgadmin.DSN(pgHost, "5432", "postgres", "connect_timeout=2")
	if err != nil {
		return
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return
	}
	defer conn.Close(context.Background()) //nolint:errcheck

	var size int64
	if err := conn.QueryRow(ctx, `
		SELECT COALESCE(SUM(pg_database_size(datname)), 0)::bigint
		  FROM pg_database WHERE datistemplate = false
	`).Scan(&size); err != nil {
		return
	}

	// Only emit `cluster.updated` when the value actually moves. The
	// IS DISTINCT FROM clause ensures the UPDATE is skipped on no-change.
	var changed bool
	if err := s.pool.QueryRow(ctx, `
		UPDATE clusters
		   SET live_size_bytes = $2,
		       live_size_collected_at = now()
		 WHERE id = $1
		   AND deleted_at IS NULL
		   AND live_size_bytes IS DISTINCT FROM $2
		RETURNING true
	`, clusterID, size).Scan(&changed); err != nil {
		// pgx.ErrNoRows just means "nothing to update" — no change.
		return
	}
	if !changed || s.bus == nil {
		return
	}
	_ = s.bus.Publish(ctx, events.Event{
		Type:      "cluster.updated",
		ClusterID: clusterID.String(),
		Payload: map[string]any{
			"id":        clusterID.String(),
			"sizeBytes": size,
		},
	})
}
