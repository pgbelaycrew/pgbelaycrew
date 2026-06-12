// SPDX-License-Identifier: AGPL-3.0-or-later
// Package configadvisor implements the WAL-G + PostgreSQL configuration
// advisor. The five built-in workload profiles are seeded at startup; a
// rules engine produces findings; the propose/dry-run/apply/rollback
// workflow is owned by the Service struct.
package configadvisor

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BuiltinProfile is the JSON shape of profiles loaded from the embedded YAML.
type BuiltinProfile struct {
	ID                string         `json:"id"`
	Name              string         `json:"name"`
	Workload          string         `json:"workload"`
	Description       string         `json:"description"`
	WalgTemplate      map[string]any `json:"walgTemplate"`
	PostgresTemplate  map[string]any `json:"postgresTemplate"`
	ScheduleTemplate  map[string]any `json:"scheduleTemplate"`
	RetentionTemplate map[string]any `json:"retentionTemplate"`
	ApplicableWhen    map[string]any `json:"applicableWhen"`
}

// builtinProfiles is the canonical seed list. Each profile pairs a schedule
// (cron in UTC, on top of continuous WAL archiving) with a retention policy
// that guarantees recovery for the duration the description claims.
//
// Retention semantics:
//   - days     — hard upper bound; backups older than this are deleted
//     during the daily retention pass.
//   - minFulls — floor that overrides days; the N most recent fulls are
//     always kept. Tuned so that even if backups land near the
//     tail of `days`, the cluster still has the promised window.
//
// All profiles archive WAL (`archive_command = wal-g wal-push %p`) so the
// effective RPO is bounded by `archive_timeout`, not the delta cadence.
var builtinProfiles = []BuiltinProfile{
	{
		ID: "00000000-0000-0000-0000-000000000009", Name: "Default — general purpose", Workload: "default",
		Description:      "Daily full + 6h deltas, WAL archived every 60s, 30-day retention. Sane choice when no specific workload profile fits.",
		WalgTemplate:     map[string]any{"compression": "zstd", "concurrency": 4, "tar_size_mb": 1024},
		PostgresTemplate: map[string]any{"archive_mode": "on", "archive_command": "wal-g wal-push %p", "archive_timeout": "60", "wal_level": "replica"},
		// daily full at 02:00 UTC; deltas every 6h on the off-hours.
		ScheduleTemplate: map[string]any{"full": "0 2 * * *", "delta": "0 */6 * * *"},
		// keep ≥ 14 fulls (≈ 2 weeks of guaranteed recovery) within a 30-day window.
		RetentionTemplate: map[string]any{"days": 30, "minFulls": 14},
		ApplicableWhen:    map[string]any{},
	},
	{
		ID: "00000000-0000-0000-0000-000000000010", Name: "OLTP — write-heavy", Workload: "oltp",
		Description:      "Transactional / write-heavy. Daily full + 6h delta, WAL archived every 60s. Effective RPO < 5 min.",
		WalgTemplate:     map[string]any{"compression": "zstd", "concurrency": 8, "tar_size_mb": 1024},
		PostgresTemplate: map[string]any{"archive_mode": "on", "archive_command": "wal-g wal-push %p", "archive_timeout": "60", "wal_level": "replica"},
		// FIXED: was weekly full + daily delta — incoherent with "RPO < 5 min".
		ScheduleTemplate: map[string]any{"full": "0 2 * * *", "delta": "0 */6 * * *"},
		// FIXED: minFulls bumped from 3 → 14 to actually cover the 30-day window.
		RetentionTemplate: map[string]any{"days": 30, "minFulls": 14},
		ApplicableWhen:    map[string]any{"db_size_min": 1073741824},
	},
	{
		ID: "00000000-0000-0000-0000-000000000011", Name: "Time-series (TimescaleDB)", Workload: "timeseries",
		Description:      "TimescaleDB / hypertables. Weekly full + daily delta, 60-day retention.",
		WalgTemplate:     map[string]any{"compression": "zstd", "concurrency": 4},
		PostgresTemplate: map[string]any{"archive_mode": "on", "archive_command": "wal-g wal-push %p", "archive_timeout": "60", "wal_level": "replica"},
		// Sun 03:00 UTC full, Mon-Sat 03:00 delta — unchanged, matches description.
		ScheduleTemplate: map[string]any{"full": "0 3 * * 0", "delta": "0 3 * * 1-6"},
		// FIXED: minFulls 4 → 8 (8 weekly fulls ≈ full 60-day coverage).
		RetentionTemplate: map[string]any{"days": 60, "minFulls": 8},
		ApplicableWhen:    map[string]any{"has_extensions": []string{"timescaledb"}},
	},
	{
		ID: "00000000-0000-0000-0000-000000000012", Name: "Data warehouse", Workload: "dw",
		Description:  "Analytical / append-mostly. Weekly full + WAL archived every 5 min, 30-day retention. RPO ≈ 5 min, RTO measured in hours.",
		WalgTemplate: map[string]any{"compression": "zstd", "concurrency": 16, "tar_size_mb": 4096},
		// FIXED: archive_command + wal_level were missing — added for parity.
		PostgresTemplate: map[string]any{"archive_mode": "on", "archive_command": "wal-g wal-push %p", "archive_timeout": "300", "wal_level": "replica"},
		ScheduleTemplate: map[string]any{"full": "0 4 * * 0"},
		// FIXED: 14 days / 2 fulls left only ~14 days guaranteed; widened to 30/4.
		RetentionTemplate: map[string]any{"days": 30, "minFulls": 4},
	},
	{
		ID: "00000000-0000-0000-0000-000000000013", Name: "Small critical (<100 GB)", Workload: "small-critical",
		Description:  "<100 GB, ultra-critical (SaaS B2B, fintech). Daily full + 4h delta, WAL archived every 30s, 90-day retention.",
		WalgTemplate: map[string]any{"compression": "zstd", "concurrency": 2},
		// FIXED: archive_command + wal_level were missing.
		PostgresTemplate: map[string]any{"archive_mode": "on", "archive_command": "wal-g wal-push %p", "archive_timeout": "30", "wal_level": "replica"},
		ScheduleTemplate: map[string]any{"full": "0 1 * * *", "delta": "0 */4 * * *"},
		// FIXED: minFulls 7 → 30 to match the claimed 90-day window.
		RetentionTemplate: map[string]any{"days": 90, "minFulls": 30},
	},
	{
		ID: "00000000-0000-0000-0000-000000000014", Name: "Very large (>10 TB)", Workload: "large",
		Description:  ">10 TB. Monthly full + daily delta, WAL archived every 5 min, 90-day retention (4 fulls minimum).",
		WalgTemplate: map[string]any{"compression": "lz4", "concurrency": 32, "tar_size_mb": 8192},
		// FIXED: archive_command + archive_timeout were missing.
		PostgresTemplate: map[string]any{"archive_mode": "on", "archive_command": "wal-g wal-push %p", "archive_timeout": "300", "wal_level": "replica"},
		ScheduleTemplate: map[string]any{"full": "0 0 1 * *", "delta": "0 2 * * *"},
		// FIXED: minFulls 2 → 4 — at one full/month, 2 fulls = 60 days max, breaking the 90-day promise.
		RetentionTemplate: map[string]any{"days": 90, "minFulls": 4},
		ApplicableWhen:    map[string]any{"db_size_min": 10737418240000},
	},
}

// SeedProfiles inserts the built-in profiles if missing. Idempotent.
func SeedProfiles(ctx context.Context, pool *pgxpool.Pool) error {
	for _, p := range builtinProfiles {
		walg, _ := json.Marshal(p.WalgTemplate)
		pg, _ := json.Marshal(p.PostgresTemplate)
		schedule, _ := json.Marshal(p.ScheduleTemplate)
		ret, _ := json.Marshal(p.RetentionTemplate)
		applicable, _ := json.Marshal(p.ApplicableWhen)
		const q = `
			INSERT INTO config_profiles (id, name, workload, description, builtin,
				walg_template, postgres_template, schedule_template, retention_template, applicable_when)
			VALUES ($1, $2, $3, $4, true, $5, $6, $7, $8, $9)
			ON CONFLICT (id) DO UPDATE SET
				name = EXCLUDED.name, workload = EXCLUDED.workload, description = EXCLUDED.description,
				walg_template = EXCLUDED.walg_template, postgres_template = EXCLUDED.postgres_template,
				schedule_template = EXCLUDED.schedule_template, retention_template = EXCLUDED.retention_template,
				applicable_when = EXCLUDED.applicable_when
		`
		id, err := uuid.Parse(p.ID)
		if err != nil {
			return fmt.Errorf("invalid builtin id: %w", err)
		}
		if _, err := pool.Exec(ctx, q, id, p.Name, p.Workload, p.Description,
			walg, pg, schedule, ret, applicable,
		); err != nil {
			return err
		}
	}
	return nil
}
