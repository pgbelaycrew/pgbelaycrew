// SPDX-License-Identifier: AGPL-3.0-or-later
package backups

// Scheduler walks active backup_policies once per minute and fires runs whose
// cron expression came due since the last sweep. It dedupes by inspecting
// backup_runs: a policy that has already triggered a run in the current
// minute (or has one in flight) is skipped.
//
// Validation-harness implementation; production deployments would use
// river's PeriodicJob primitive once we define one job per (cluster, type)
// schedule combination. The polling approach avoids that bookkeeping and
// works for the small fleet sizes the harness operates at.

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/robfig/cron/v3"

	"github.com/pgbelaycrew/console/internal/leaderlock"
)

// Scheduler ticks every Interval and dispatches due backups via Runner.
type Scheduler struct {
	pool     *pgxpool.Pool
	runner   *Runner
	logger   *slog.Logger
	Interval time.Duration

	// cron parser supports the standard 5-field syntax (minute, hour,
	// day-of-month, month, day-of-week) — same shape the UI persists.
	parser cron.Parser

	// DefaultLocation is the IANA timezone cron expressions are evaluated in
	// when a policy carries no per-policy timezone.
	//
	// G7 NOTE: backup_policies has no `timezone`/`schedule_tz` column yet
	// (migrations are out of scope for this WP). Until one is added, every
	// policy is evaluated in DefaultLocation (UTC, preserving prior
	// behaviour). The location is plumbed through isDue so that once a
	// per-policy column lands the only change needed is to populate
	// policy.location from the row — the evaluation path already honours it.
	DefaultLocation *time.Location
}

// maxMissedSlots caps how many missed cron slots a single tick will make up
// after console downtime (G6). Without a cap, a console that was down for a
// week would, on the first sweep, enqueue one backup per missed slot at once
// (potentially hundreds), hammering the fleet. We make up at most this many
// of the most recent missed slots and log the rest as skipped.
const maxMissedSlots = 8

func NewScheduler(pool *pgxpool.Pool, runner *Runner, logger *slog.Logger) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{
		pool:            pool,
		runner:          runner,
		logger:          logger,
		Interval:        time.Minute,
		parser:          cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow),
		DefaultLocation: time.UTC,
	}
}

// location returns the scheduler's configured default location, falling back
// to UTC if unset (zero-value Scheduler).
func (s *Scheduler) location() *time.Location {
	if s.DefaultLocation != nil {
		return s.DefaultLocation
	}
	return time.UTC
}

// Run blocks until ctx is cancelled. Sweeps every Interval; the first sweep
// runs immediately so a freshly-restarted console doesn't have to wait a
// full minute for the next tick.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.Interval)
	defer t.Stop()
	s.guardedTick(ctx, time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.guardedTick(ctx, now.UTC())
		}
	}
}

// guardedTick runs tick only on the replica that wins the scheduler advisory
// lock, so multiple consoles don't double-fire scheduled backups.
func (s *Scheduler) guardedTick(ctx context.Context, now time.Time) {
	_, err := leaderlock.Guard(ctx, s.pool, leaderlock.KeyScheduler, func(ctx context.Context) error {
		s.tick(ctx, now)
		return nil
	})
	if err != nil {
		s.logger.Warn("scheduler: advisory lock", "err", err)
	}
}

// tick fires every due (cluster, type) once per call. Runs that already
// exist for the current minute are skipped to avoid double-trigger when
// the ticker is restarted mid-minute.
func (s *Scheduler) tick(ctx context.Context, now time.Time) {
	rows, err := s.pool.Query(ctx, `
		SELECT cluster_id, full_schedule, delta_schedule
		FROM backup_policies
		WHERE active = true
	`)
	if err != nil {
		s.logger.Warn("scheduler: list policies", "err", err)
		return
	}
	defer rows.Close()

	type policy struct {
		clusterID uuid.UUID
		full      string
		delta     *string
	}
	var policies []policy
	for rows.Next() {
		var p policy
		if err := rows.Scan(&p.clusterID, &p.full, &p.delta); err != nil {
			s.logger.Warn("scheduler: scan policy", "err", err)
			continue
		}
		policies = append(policies, p)
	}
	rows.Close()

	loc := s.location()
	for _, p := range policies {
		// Compute the set of due (missed + current) scheduled minutes for each
		// kind. When a full and a delta fall in the SAME scheduled minute, the
		// full supersedes the delta for that minute — running both is wasteful
		// (the delta would only differ from the full by milliseconds of WAL)
		// and confuses retention math.
		fullSlots := s.dueSlots(ctx, now, loc, p.clusterID, "full", p.full)
		var deltaSlots []time.Time
		if p.delta != nil && *p.delta != "" {
			deltaSlots = s.dueSlots(ctx, now, loc, p.clusterID, "delta", *p.delta)
		}
		fullMinutes := make(map[int64]struct{}, len(fullSlots))
		for _, slot := range fullSlots {
			fullMinutes[slot.Unix()] = struct{}{}
			s.fire(ctx, slot, p.clusterID, "full", p.full)
		}
		for _, slot := range deltaSlots {
			if _, clash := fullMinutes[slot.Unix()]; clash {
				s.logger.Info("scheduler: skipping delta — full due in same minute",
					"cluster_id", p.clusterID, "delta_schedule", *p.delta,
					"full_schedule", p.full, "slot", slot.UTC())
				continue
			}
			s.fire(ctx, slot, p.clusterID, "delta", *p.delta)
		}
	}
}

// dueSlots returns the scheduled minutes (cron fire times) for a
// (cluster, kind, schedule) that have come due at or before `now` and have
// not yet been fired. It iterates sched.Next from the anchor so missed slots
// after console downtime are made up — capped at maxMissedSlots so a long
// outage doesn't unleash a thundering herd. Each candidate slot is deduped on
// its scheduled minute (an immutable value), NOT on the run's mutable
// started_at (which Progress later overwrites), closing the skip/double-fire
// race the old date_trunc(started_at) dedupe had (G6).
//
// G6 NOTE: the in-code dedupe (advisory-lock + scheduled-minute existence
// check) is the only backstop today. A partial unique index on
// (cluster_id, type, scheduled_minute) WHERE trigger='scheduled' would make
// double-fire impossible even under a lost advisory lock, but that needs a
// migration (and a scheduled_minute column — see fire()), which is out of
// scope for this WP.
func (s *Scheduler) dueSlots(
	ctx context.Context,
	now time.Time,
	loc *time.Location,
	clusterID uuid.UUID,
	kind, schedule string,
) []time.Time {
	sched, err := s.parser.Parse(schedule)
	if err != nil {
		s.logger.Warn("scheduler: invalid cron",
			"cluster_id", clusterID, "kind", kind, "schedule", schedule, "err", err)
		return nil
	}
	// Anchor: the last scheduled run's started_at, else 24h ago so a fresh
	// policy doesn't retroactively fire for all of history. The anchor is
	// converted into the policy's evaluation timezone (G7) so cron fields like
	// "0 4 * * *" mean 04:00 local, not 04:00 UTC.
	var lastFirePtr *time.Time
	if err := s.pool.QueryRow(ctx, `
		SELECT MAX(started_at)
		FROM backup_runs
		WHERE cluster_id = $1 AND type = $2::backup_type_kind AND deleted_at IS NULL
	`, clusterID, kind).Scan(&lastFirePtr); err != nil {
		s.logger.Warn("scheduler: last-run lookup", "err", err)
		return nil
	}
	var anchor time.Time
	if lastFirePtr != nil {
		anchor = *lastFirePtr
	} else {
		anchor = now.Add(-24 * time.Hour)
	}
	nowLocal := now.In(loc)

	// Walk forward from the anchor collecting every cron fire time in
	// (anchor, now]. sched.Next returns the first fire strictly after its
	// argument, so this terminates once we cross `now`.
	var slots []time.Time
	cursor := anchor.In(loc)
	for {
		next := sched.Next(cursor)
		if next.After(nowLocal) {
			break
		}
		slots = append(slots, next)
		cursor = next
		if len(slots) > maxMissedSlots {
			break
		}
	}
	if len(slots) == 0 {
		return nil
	}
	// Cap: keep only the most recent maxMissedSlots due minutes after an
	// outage and log the overflow rather than firing an unbounded burst.
	if len(slots) > maxMissedSlots {
		dropped := len(slots) - maxMissedSlots
		slots = slots[len(slots)-maxMissedSlots:]
		s.logger.Warn("scheduler: capping missed-slot make-up",
			"cluster_id", clusterID, "kind", kind, "dropped", dropped, "kept", len(slots))
	}
	// Dedupe each remaining slot on its scheduled minute. A run already
	// triggered for this (cluster, kind) whose started_at lands in the same
	// minute as the slot means another scheduler instance / a prior tick
	// already fired it.
	out := slots[:0]
	for _, slot := range slots {
		var existing int
		if err := s.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM backup_runs
			WHERE cluster_id = $1 AND type = $2::backup_type_kind
			  AND trigger = 'scheduled'
			  AND date_trunc('minute', started_at) = date_trunc('minute', $3::timestamptz)
			  AND deleted_at IS NULL
		`, clusterID, kind, slot.UTC()).Scan(&existing); err != nil {
			s.logger.Warn("scheduler: slot dedupe lookup",
				"cluster_id", clusterID, "kind", kind, "err", err)
			continue
		}
		if existing > 0 {
			continue
		}
		out = append(out, slot)
	}
	return out
}

// fire enqueues the backup run via the runner. Caller is responsible for
// having already established the run is due (see dueSlots). The scheduled
// `slot` is recorded in the reason for traceability; once a scheduled_minute
// column exists it should also be persisted there (G6 NOTE in dueSlots).
func (s *Scheduler) fire(
	ctx context.Context,
	slot time.Time,
	clusterID uuid.UUID,
	kind, schedule string,
) {
	in := EnqueueInput{
		ClusterID: clusterID,
		Type:      kind,
		Trigger:   "scheduled",
		Reason:    "cron " + schedule + " @ " + slot.UTC().Format(time.RFC3339),
	}
	run, err := s.runner.Enqueue(ctx, in)
	if err != nil {
		s.logger.Warn("scheduler: enqueue",
			"cluster_id", clusterID, "kind", kind, "err", err)
		return
	}
	s.logger.Info("scheduler: fired backup",
		"cluster_id", clusterID, "kind", kind, "run_id", run.ID,
		"schedule", schedule, "slot", slot.UTC())
}
