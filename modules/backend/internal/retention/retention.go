// SPDX-License-Identifier: AGPL-3.0-or-later
// Package retention runs the periodic purge job that keeps unbounded
// time-series tables from growing forever.
//
// Three tables are pruned: audit_log, restore_logs, event_log. The
// pre-release audit flagged that none of them had a retention story
// — at one operation per minute the audit table would reach hundreds
// of millions of rows in a couple of years. The idempotency_keys
// table also has expires_at; it's purged here too so the operator
// only has to worry about one cleanup loop.
//
// Pruning is intentionally cautious:
//
//   - DELETEs run in a single transaction with a row cap (BatchSize)
//     so a backlog doesn't lock the table for minutes.
//   - The loop sleeps between batches so other workload sees fair
//     access to the indexes.
//   - audit_log retention is deliberately the longest (compliance
//     frameworks set 1y/3y/6y horizons; we ship 1y as a safe default
//     and let the operator extend via PGBC_AUDIT_RETENTION_DAYS).
package retention

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Config governs how aggressively the retention worker prunes. Zero
// values fall back to defaults that match the operational docs.
type Config struct {
	// Interval is the wake-up cadence between full sweep passes.
	// Default: 24h. Pruning a year-old table once a day is plenty;
	// the index scan to find the oldest rows is the cheap part.
	Interval time.Duration

	// BatchSize caps each DELETE so a long-stale table doesn't lock
	// the page cache for minutes. Default: 5000. Each iteration
	// inside a sweep deletes BatchSize rows then sleeps BatchSleep.
	BatchSize int

	// BatchSleep is the pause between batches inside a single sweep,
	// so concurrent SELECTs see fair access.
	BatchSleep time.Duration

	// AuditRetention is how long audit_log entries are kept. Default
	// 1y. Compliance frameworks vary (HIPAA = 6y, GDPR = "as long
	// as needed"); set via PGBC_AUDIT_RETENTION_DAYS.
	AuditRetention time.Duration

	// RestoreLogsRetention is how long per-line restore output is
	// kept. Default 1y. wal-g chatty runs (100k+ lines) make this
	// the largest cardinality table.
	RestoreLogsRetention time.Duration

	// EventLogRetention is how long persistent=true rows are kept.
	// Non-persistent rows are deleted on the same schedule (they're
	// pure cache for SSE catch-up after a UI disconnect).
	EventLogRetention time.Duration

	// --- WP11 / J3: additional unbounded tables ---------------------------
	//
	// These are conservative defaults. config_snapshots is written once per
	// minute per cluster, so it dwarfs everything else; it gets the shortest
	// window. The rest are queue/event tables whose terminal rows accrue
	// without bound but carry little long-term value.

	// ConfigSnapshotsRetention is how long per-minute config_snapshots rows
	// are kept (the fastest-growing table). Default 30d.
	ConfigSnapshotsRetention time.Duration

	// DriftEventsRetention is how long *resolved* config_drift_events rows
	// are kept. Open (pending/reported) rows are never swept. Default 90d.
	DriftEventsRetention time.Duration

	// AgentCommandsRetention is how long *terminal* agent_commands rows
	// (acked/failed/timeout) are kept. In-flight (queued/sent) rows are
	// never swept. Default 30d.
	AgentCommandsRetention time.Duration

	// ComplianceEvaluationsRetention is how long compliance_evaluations
	// history is kept. Default 365d (compliance evidence horizon).
	ComplianceEvaluationsRetention time.Duration

	// WebhookDeliveriesRetention is how long *finished* webhook_deliveries
	// (delivered or abandoned) are kept. Pending/retrying rows are never
	// swept. Default 30d.
	WebhookDeliveriesRetention time.Duration

	// EnrollmentTokensRetention is how long *consumed or expired*
	// enrollment_tokens rows are kept. Default 30d.
	EnrollmentTokensRetention time.Duration

	// TeamInvitesRetention is how long *expired* team_invites rows are kept
	// (status='expired' OR past expires_at). Default 90d.
	TeamInvitesRetention time.Duration
}

// Default returns a Config sized for the documented "≤ 50 clusters"
// target. Operators with longer compliance horizons should override
// AuditRetention via env.
func Default() Config {
	const day = 24 * time.Hour
	return Config{
		Interval:                       24 * time.Hour,
		BatchSize:                      5000,
		BatchSleep:                     250 * time.Millisecond,
		AuditRetention:                 365 * day,
		RestoreLogsRetention:           365 * day,
		EventLogRetention:              365 * day,
		ConfigSnapshotsRetention:       30 * day,
		DriftEventsRetention:           90 * day,
		AgentCommandsRetention:         30 * day,
		ComplianceEvaluationsRetention: 365 * day,
		WebhookDeliveriesRetention:     30 * day,
		EnrollmentTokensRetention:      30 * day,
		TeamInvitesRetention:           90 * day,
	}
}

// Run starts the retention loop. The first sweep happens after one
// Interval (not at boot) so the system has a chance to settle and so
// a flapping pod can't accidentally kick off back-to-back deletes.
//
// On ctx cancellation the loop returns; in-flight DELETEs commit
// before exit (the ctx is plumbed into Exec so a hard kill is also
// safe — pgx aborts the transaction).
func Run(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, cfg Config) {
	def := Default()
	if cfg.Interval <= 0 {
		cfg.Interval = def.Interval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = def.BatchSize
	}
	if cfg.BatchSleep <= 0 {
		cfg.BatchSleep = def.BatchSleep
	}
	if cfg.AuditRetention <= 0 {
		cfg.AuditRetention = def.AuditRetention
	}
	if cfg.RestoreLogsRetention <= 0 {
		cfg.RestoreLogsRetention = def.RestoreLogsRetention
	}
	if cfg.EventLogRetention <= 0 {
		cfg.EventLogRetention = def.EventLogRetention
	}
	if cfg.ConfigSnapshotsRetention <= 0 {
		cfg.ConfigSnapshotsRetention = def.ConfigSnapshotsRetention
	}
	if cfg.DriftEventsRetention <= 0 {
		cfg.DriftEventsRetention = def.DriftEventsRetention
	}
	if cfg.AgentCommandsRetention <= 0 {
		cfg.AgentCommandsRetention = def.AgentCommandsRetention
	}
	if cfg.ComplianceEvaluationsRetention <= 0 {
		cfg.ComplianceEvaluationsRetention = def.ComplianceEvaluationsRetention
	}
	if cfg.WebhookDeliveriesRetention <= 0 {
		cfg.WebhookDeliveriesRetention = def.WebhookDeliveriesRetention
	}
	if cfg.EnrollmentTokensRetention <= 0 {
		cfg.EnrollmentTokensRetention = def.EnrollmentTokensRetention
	}
	if cfg.TeamInvitesRetention <= 0 {
		cfg.TeamInvitesRetention = def.TeamInvitesRetention
	}

	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	logger.Info("retention worker started",
		"interval", cfg.Interval,
		"audit_days", int(cfg.AuditRetention.Hours()/24),
		"restore_logs_days", int(cfg.RestoreLogsRetention.Hours()/24),
		"event_log_days", int(cfg.EventLogRetention.Hours()/24))

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			runSweep(ctx, pool, logger, cfg)
		}
	}
}

// runSweep is the body of one wake-up. It prunes each table in turn,
// logging row counts. We never abort on a single-table failure: a
// transient lock contention on audit_log shouldn't prevent the next
// table from being pruned.
func runSweep(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, cfg Config) {
	pruneByTimestamp(ctx, pool, logger, cfg, "audit_log",
		`DELETE FROM audit_log
		   WHERE id IN (
		       SELECT id FROM audit_log
		        WHERE timestamp < $1
		        ORDER BY id LIMIT $2
		   )`,
		cfg.AuditRetention)
	pruneByTimestamp(ctx, pool, logger, cfg, "restore_logs",
		`DELETE FROM restore_logs
		   WHERE id IN (
		       SELECT id FROM restore_logs
		        WHERE ts < $1
		        ORDER BY ts LIMIT $2
		   )`,
		cfg.RestoreLogsRetention)
	pruneByTimestamp(ctx, pool, logger, cfg, "event_log",
		`DELETE FROM event_log
		   WHERE id IN (
		       SELECT id FROM event_log
		        WHERE occurred_at < $1
		        ORDER BY occurred_at LIMIT $2
		   )`,
		cfg.EventLogRetention)
	// idempotency_keys: expiration is row-local (24h default) so we
	// just walk expires_at < now() and don't need a TTL parameter.
	pruneIdempotencyKeys(ctx, pool, logger, cfg)

	// --- WP11 / J3: additional unbounded tables ---------------------------

	// config_snapshots: per-minute-per-cluster, the fastest-growing table.
	// Pure TTL sweep on captured_at. (Index idx_config_snapshots_history
	// leads with cluster_id; the cutoff scan still benefits, and the short
	// window keeps the swept set small.)
	pruneByTimestamp(ctx, pool, logger, cfg, "config_snapshots",
		`DELETE FROM config_snapshots
		   WHERE id IN (
		       SELECT id FROM config_snapshots
		        WHERE captured_at < $1
		        ORDER BY captured_at LIMIT $2
		   )`,
		cfg.ConfigSnapshotsRetention)

	// config_drift_events: only sweep *resolved* rows; open ones
	// (pending/reported) are still actionable.
	pruneByTimestamp(ctx, pool, logger, cfg, "config_drift_events",
		`DELETE FROM config_drift_events
		   WHERE id IN (
		       SELECT id FROM config_drift_events
		        WHERE status = 'resolved' AND detected_at < $1
		        ORDER BY detected_at LIMIT $2
		   )`,
		cfg.DriftEventsRetention)

	// agent_commands: only sweep terminal rows (acked/failed/timeout);
	// in-flight queued/sent rows are still being delivered.
	pruneByTimestamp(ctx, pool, logger, cfg, "agent_commands",
		`DELETE FROM agent_commands
		   WHERE id IN (
		       SELECT id FROM agent_commands
		        WHERE status IN ('acked','failed','timeout') AND queued_at < $1
		        ORDER BY queued_at LIMIT $2
		   )`,
		cfg.AgentCommandsRetention)

	// compliance_evaluations: history rows by evaluated_at.
	pruneByTimestamp(ctx, pool, logger, cfg, "compliance_evaluations",
		`DELETE FROM compliance_evaluations
		   WHERE id IN (
		       SELECT id FROM compliance_evaluations
		        WHERE evaluated_at < $1
		        ORDER BY evaluated_at LIMIT $2
		   )`,
		cfg.ComplianceEvaluationsRetention)

	// webhook_deliveries: only sweep finished rows (delivered or abandoned);
	// pending/retrying rows have delivered_at IS NULL AND abandoned_at IS NULL.
	// COALESCE picks whichever terminal timestamp is set for the cutoff.
	pruneByTimestamp(ctx, pool, logger, cfg, "webhook_deliveries",
		`DELETE FROM webhook_deliveries
		   WHERE id IN (
		       SELECT id FROM webhook_deliveries
		        WHERE (delivered_at IS NOT NULL OR abandoned_at IS NOT NULL)
		          AND COALESCE(delivered_at, abandoned_at) < $1
		        ORDER BY COALESCE(delivered_at, abandoned_at) LIMIT $2
		   )`,
		cfg.WebhookDeliveriesRetention)

	// enrollment_tokens: keyed by token_hash (no surrogate id). Sweep rows
	// that are consumed or already expired, by the later of the two.
	pruneByTimestamp(ctx, pool, logger, cfg, "enrollment_tokens",
		`DELETE FROM enrollment_tokens
		   WHERE token_hash IN (
		       SELECT token_hash FROM enrollment_tokens
		        WHERE (consumed_at IS NOT NULL OR expires_at < now())
		          AND COALESCE(consumed_at, expires_at) < $1
		        ORDER BY COALESCE(consumed_at, expires_at) LIMIT $2
		   )`,
		cfg.EnrollmentTokensRetention)

	// team_invites: sweep invites that are past their expiry (status
	// 'expired' or simply past expires_at), by expires_at.
	pruneByTimestamp(ctx, pool, logger, cfg, "team_invites",
		`DELETE FROM team_invites
		   WHERE id IN (
		       SELECT id FROM team_invites
		        WHERE (status = 'expired' OR expires_at < now())
		          AND expires_at < $1
		        ORDER BY expires_at LIMIT $2
		   )`,
		cfg.TeamInvitesRetention)
}

// pruneByTimestamp walks a table whose retention is governed by a
// fixed TTL and a timestamp column. The DELETE is batched so a
// long-stale table doesn't lock everything for minutes.
func pruneByTimestamp(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, cfg Config, table, sql string, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-ttl)
	var totalDeleted int64
	for batchIdx := 0; ; batchIdx++ {
		tag, err := pool.Exec(ctx, sql, cutoff, cfg.BatchSize)
		if err != nil {
			logger.Warn("retention sweep failed",
				"table", table, "batch", batchIdx, "err", err)
			return
		}
		deleted := tag.RowsAffected()
		totalDeleted += deleted
		if deleted < int64(cfg.BatchSize) {
			break
		}
		select {
		case <-ctx.Done():
			logger.Info("retention sweep interrupted",
				"table", table, "deleted", totalDeleted)
			return
		case <-time.After(cfg.BatchSleep):
		}
	}
	if totalDeleted > 0 {
		logger.Info("retention sweep pruned rows",
			"table", table, "deleted", totalDeleted)
	}
}

func pruneIdempotencyKeys(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, cfg Config) {
	const sql = `DELETE FROM idempotency_keys
	             WHERE key IN (
	                 SELECT key FROM idempotency_keys
	                  WHERE expires_at < now()
	                  LIMIT $1
	             )`
	var totalDeleted int64
	for batchIdx := 0; ; batchIdx++ {
		tag, err := pool.Exec(ctx, sql, cfg.BatchSize)
		if err != nil {
			logger.Warn("retention sweep failed",
				"table", "idempotency_keys", "batch", batchIdx, "err", err)
			return
		}
		deleted := tag.RowsAffected()
		totalDeleted += deleted
		if deleted < int64(cfg.BatchSize) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.BatchSleep):
		}
	}
	if totalDeleted > 0 {
		logger.Info("retention sweep pruned rows",
			"table", "idempotency_keys", "deleted", totalDeleted)
	}
}
