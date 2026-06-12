// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/dockerapi"
)

// pgbcKindLabel marks every docker container/volume the restore worker
// creates; the GC sweeper keys off it.
const pgbcKindLabel = "pgbc.kind"

// staleRunningTimeout bounds how long a restore run may sit in 'running'
// before its docker resources are considered leaked. It is sized a hair
// above the river RestoreWorker.Timeout (15m): if the console crashed
// mid-run the row is stuck 'running' with expires_at=NULL and would never
// otherwise be reclaimed (workers I3), so a run older than the job timeout
// can no longer have a live worker and its containers/volumes are orphans.
const staleRunningTimeout = 20 * time.Minute

// verifyStaleRunningTimeout is the same idea for verification runs, sized a
// hair above VerificationWorker.Timeout (20m) so a legitimately slow verify
// never has its sandbox reclaimed from under a live worker.
const verifyStaleRunningTimeout = 25 * time.Minute

// SandboxGC removes leaked sandbox/restore docker resources. Every restore
// run labels its containers and volumes with pgbc.kind + pgbc.run_id and the
// run carries an expires_at TTL — but nothing ever swept them, so each
// sandbox/drill/upgrade run leaked a container + volume FOREVER (workers D2),
// eventually exhausting the validation host's disk. SandboxGC closes that.
type SandboxGC struct {
	Pool   *pgxpool.Pool
	Docker *dockerapi.Client
	Logger *slog.Logger
}

// Sweep removes containers and volumes whose owning restore run has expired
// (expires_at < now()), is terminal, or no longer exists. It is safe to run
// on every replica concurrently (RemoveContainer/RemoveVolume are idempotent),
// though callers should still guard it with a leader lock to avoid redundant
// docker calls.
func (g *SandboxGC) Sweep(ctx context.Context) error {
	if g.Docker == nil {
		return nil
	}
	log := g.Logger
	if log == nil {
		log = slog.Default()
	}

	containers, err := g.Docker.ListContainersByLabel(ctx, pgbcKindLabel)
	if err != nil {
		return err
	}
	for _, c := range containers {
		runID := c.Labels["pgbc.run_id"]
		if !g.reclaimable(ctx, c.Labels[pgbcKindLabel], runID) {
			continue
		}
		if err := g.Docker.RemoveContainer(context.WithoutCancel(ctx), c.ID, true); err != nil {
			log.Warn("sandbox gc: remove container", "id", c.ID, "run_id", runID, "err", err)
			continue
		}
		log.Info("sandbox gc: removed leaked container", "id", c.ID, "run_id", runID, "kind", c.Labels[pgbcKindLabel])
	}

	volumes, err := g.Docker.ListVolumesByLabel(ctx, pgbcKindLabel)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		runID := v.Labels["pgbc.run_id"]
		if !g.reclaimable(ctx, v.Labels[pgbcKindLabel], runID) {
			continue
		}
		if err := g.Docker.RemoveVolume(context.WithoutCancel(ctx), v.Name, true); err != nil {
			log.Warn("sandbox gc: remove volume", "name", v.Name, "run_id", runID, "err", err)
			continue
		}
		log.Info("sandbox gc: removed leaked volume", "name", v.Name, "run_id", runID, "kind", v.Labels[pgbcKindLabel])
	}
	return nil
}

// reclaimable routes a labeled resource to the owning table's reclaim
// check: verification-pipeline resources (pgbc.kind=verify-*) belong to
// verification_runs, everything else to restore_runs. Without the split a
// verify sandbox would be reclaimed MID-RUN — its run id matches no
// restore_runs row, which the restore check treats as orphaned.
func (g *SandboxGC) reclaimable(ctx context.Context, kind, runID string) bool {
	if strings.HasPrefix(kind, "verify-") {
		return g.verifyRunReclaimable(ctx, runID)
	}
	return g.runReclaimable(ctx, runID)
}

// verifyRunReclaimable reports whether a verification run's docker
// resources may be destroyed. Verification sandboxes are ephemeral — the
// pipeline removes them itself at the end of the run (success or failure),
// so the GC only mops up after a crashed console: anything whose run is
// terminal, missing, or stuck 'running' past the job timeout.
func (g *SandboxGC) verifyRunReclaimable(ctx context.Context, runID string) bool {
	id, err := uuid.Parse(runID)
	if err != nil {
		return true
	}
	var inFlight bool
	err = g.Pool.QueryRow(ctx, `
		SELECT status IN ('queued','running')
		       AND COALESCE(started_at, now()) > now() - $2::interval
		FROM verification_runs WHERE id = $1`, id, verifyStaleRunningTimeout.String(),
	).Scan(&inFlight)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return true // run row gone → orphaned resources
		}
		return false // transient DB error → keep, retry next sweep
	}
	return !inFlight
}

// runReclaimable reports whether the docker resources for runID may be
// destroyed: the run is gone, past its TTL, or in a terminal state. An
// unparseable/empty run_id label is treated as reclaimable (orphaned).
func (g *SandboxGC) runReclaimable(ctx context.Context, runID string) bool {
	id, err := uuid.Parse(runID)
	if err != nil {
		return true
	}
	var (
		status   string
		expired  *bool
		runStale *bool
	)
	err = g.Pool.QueryRow(ctx, `
		SELECT status,
		       (expires_at IS NOT NULL AND expires_at < now()),
		       (status = 'running' AND started_at < now() - $2::interval)
		FROM restore_runs WHERE id = $1`, id, staleRunningTimeout.String(),
	).Scan(&status, &expired, &runStale)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return true // run row gone → orphaned resources
		}
		return false // transient DB error → keep, retry next sweep
	}
	if expired != nil && *expired {
		return true
	}
	// A run stuck in 'running' past the river job timeout can no longer have
	// a live worker (the console crashed mid-run before SetSandbox stamped
	// expires_at) — its containers/volumes are orphaned leaks. [I3]
	if runStale != nil && *runStale {
		return true
	}
	// NOTE: do NOT reclaim on status='success' — a successful *sandbox*
	// restore is still live and usable until its expires_at TTL passes
	// (handled above). Only failed/aborted/expired runs have no usable
	// sandbox and are safe to reap before TTL.
	switch status {
	case "failed", "aborted", "expired":
		return true
	}
	return false
}
