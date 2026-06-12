// SPDX-License-Identifier: AGPL-3.0-or-later
package configadvisor

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// boolSetting reads a boolean capability flag from a snapshot map. A
// JSON snapshot that has been round-tripped through a stringifying path
// (e.g. proto string maps) carries "true"/"false" rather than a native
// bool, so accepting both prevents a stringified snapshot from silently
// defeating the capability rules (which would otherwise always fire).
//
// Returns (value, present). `present` is false when the key is absent so
// callers can distinguish "unset" from "explicitly false".
func boolSetting(m map[string]any, key string) (bool, bool) {
	v, ok := m[key]
	if !ok {
		return false, false
	}
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "on", "yes", "1":
			return true, true
		case "false", "off", "no", "0", "":
			return false, true
		}
	}
	return false, false
}

// Rule is a declarative finding-detection rule.
type Rule struct {
	Code           string
	Severity       string // critical, important, suggestion, info
	Title          string
	Description    string
	Impact         string
	Recommendation string
	Predicate      func(snap Snapshot) bool
}

// Snapshot is the input fed to every Rule.Predicate.
type Snapshot struct {
	WalgEnv          map[string]any
	WalgFile         string
	PostgresSettings map[string]any
	WalgVersion      string
	// ArchiverFailedRecently mirrors `pg_stat_archiver.last_failed_time`
	// > now() - 24h. Populated by the snapshot builder; cluster-scoped
	// rules use it for archiving-health checks (WALG-C003).
	ArchiverFailedRecently bool
}

// builtinRules covers the catalogue from the spec addendum §11.4.2,
// fleshed out with checks pulled from the official PostgreSQL continuous-
// archiving docs (postgresql.org/docs/current/continuous-archiving.html)
// and the wal-g configuration reference (github.com/wal-g/wal-g/docs).
//
// Codes follow WALG-{C|W|N|I}NNN: critical / important / suggestion / info.
var builtinRules = []Rule{
	{
		Code: "WALG-C001", Severity: "critical", Title: "archive_mode is off",
		Description: "PostgreSQL archive_mode must be `on` for WAL archiving.",
		Impact:      "No PITR possible.", Recommendation: "ALTER SYSTEM SET archive_mode = 'on'; restart required.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["archive_mode"].(string)
			return v != "on"
		},
	},
	{
		Code: "WALG-C002", Severity: "critical", Title: "archive_command not set to wal-push",
		Description:    "archive_command must invoke wal-g for WAL archives to make it to the storage backend.",
		Impact:         "WAL files are dropped → unrecoverable PITR window.",
		Recommendation: "ALTER SYSTEM SET archive_command = 'wal-g wal-push %p'; SELECT pg_reload_conf();",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["archive_command"].(string)
			return v == "" || v == "(disabled)" || (len(v) >= 2 && v[:1] == ":")
		},
	},
	{
		Code: "WALG-C003", Severity: "critical", Title: "WAL archiving has failed in the last 24h",
		Description:    "pg_stat_archiver shows last_failed_time within the last day.",
		Impact:         "RPO at risk; replay window may be incomplete.",
		Recommendation: "Inspect agent logs (`journalctl -u wal-g`) and storage backend connectivity.",
		Predicate: func(s Snapshot) bool {
			return s.ArchiverFailedRecently
		},
	},
	{
		Code: "WALG-C004", Severity: "critical", Title: "full_page_writes is off",
		Description:    "full_page_writes=off makes WAL too sparse for safe crash recovery and PITR.",
		Impact:         "Restored cluster may have torn pages on disk; PITR can fail mid-replay.",
		Recommendation: "ALTER SYSTEM SET full_page_writes = 'on'; reload.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["full_page_writes"].(string)
			return v != "" && v != "on"
		},
	},
	{
		Code: "WALG-C005", Severity: "critical", Title: "archive_command missing %p placeholder",
		Description:    "archive_command must reference %p to receive the WAL file path.",
		Impact:         "Every archive call will fail; WAL is never shipped.",
		Recommendation: "Fix archive_command to include %p, e.g. `wal-g wal-push %p`.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["archive_command"].(string)
			if v == "" || v == "(disabled)" {
				return false // already covered by C002
			}
			return !strings.Contains(v, "%p")
		},
	},
	{
		Code: "WALG-W001", Severity: "important", Title: "wal_level should be 'replica' or higher",
		Description:    "wal_level must be replica or logical for archive shipping.",
		Impact:         "WAL doesn't carry enough information to feed wal-g + downstream readers.",
		Recommendation: "ALTER SYSTEM SET wal_level = 'replica'; restart.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["wal_level"].(string)
			return v == "minimal"
		},
	},
	{
		Code: "WALG-W002", Severity: "important", Title: "archive_timeout outside the recommended window",
		Description:    "archive_timeout=0 disables the safety net; >600s leaves a long PITR gap on idle clusters.",
		Impact:         "RPO drift on idle clusters; archives only ship when WAL fills naturally.",
		Recommendation: "Set archive_timeout to 60s for OLTP, 300s for low-write profiles.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["archive_timeout"].(string)
			if v == "" {
				return true
			}
			secs, ok := pgSeconds(v)
			if !ok {
				return false
			}
			return secs == 0 || secs > 600
		},
	},
	{
		Code: "WALG-W003", Severity: "important", Title: "data_checksums is off",
		Description:    "Without page checksums, on-disk corruption is silent and gets carried into backups.",
		Impact:         "Corrupt pages restore as-is; no early detection.",
		Recommendation: "Enable data_checksums (pg_checksums --enable on PG13+, or initdb --data-checksums).",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["data_checksums"].(string)
			return v == "off"
		},
	},
	{
		Code: "WALG-W004", Severity: "important", Title: "max_wal_senders too low for base backups",
		Description:    "wal-g's basebackup uses the streaming-replication protocol; max_wal_senders < 2 starves it.",
		Impact:         "Concurrent backup + standby replication can deadlock.",
		Recommendation: "ALTER SYSTEM SET max_wal_senders = 10; restart.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["max_wal_senders"].(string)
			return v != "" && atoi(v) < 2
		},
	},
	{
		Code: "WALG-W005", Severity: "important", Title: "Object Lock disabled on backup bucket",
		Description:    "Without S3 Object Lock, backups can be tampered with or deleted by a compromised key.",
		Impact:         "Ransomware/insider risk; immutability guarantee lost.",
		Recommendation: "Enable Object Lock with a governance retention period matching your retention policy.",
		Predicate: func(s Snapshot) bool {
			locked, _ := boolSetting(s.WalgEnv, "S3_OBJECT_LOCK")
			return !locked
		},
	},
	{
		Code: "WALG-N001", Severity: "suggestion", Title: "Compression set to 'none'",
		Description:    "Disabled compression inflates S3 cost with no perf benefit.",
		Recommendation: "Use 'zstd' for typical workloads, 'lz4' for very large bases.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.WalgEnv["WALG_COMPRESSION_METHOD"].(string)
			return v == "" || v == "none"
		},
	},
	{
		Code: "WALG-N002", Severity: "suggestion", Title: "wal_compression is off",
		Description:    "PostgreSQL-side WAL compression reduces archive volume and S3 cost.",
		Impact:         "Larger WAL archives, higher object-storage bill.",
		Recommendation: "ALTER SYSTEM SET wal_compression = 'on' (PG14+: 'zstd' or 'lz4' for faster encode).",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["wal_compression"].(string)
			return v == "off"
		},
	},
	{
		Code: "WALG-N003", Severity: "suggestion", Title: "Bucket versioning disabled",
		Description:    "Without versioning, accidental deletes are not recoverable.",
		Recommendation: "Enable versioning at the bucket level (this is usually a one-click toggle).",
		Predicate: func(s Snapshot) bool {
			versioned, _ := boolSetting(s.WalgEnv, "S3_VERSIONING")
			return !versioned
		},
	},
	{
		Code: "WALG-N004", Severity: "suggestion", Title: "checkpoint_timeout left at default 5min",
		Description:    "Frequent checkpoints inflate full-page writes; production deployments use 15-30 min.",
		Impact:         "Higher WAL volume than necessary; backup windows take longer.",
		Recommendation: "ALTER SYSTEM SET checkpoint_timeout = '15min' (or 30min); reload.",
		Predicate: func(s Snapshot) bool {
			v, _ := s.PostgresSettings["checkpoint_timeout"].(string)
			n, ok := pgSeconds(v)
			if !ok {
				return false
			}
			return n > 0 && n <= 300 // ≤ 5 minutes
		},
	},
	{
		Code: "WALG-I001", Severity: "info", Title: "WAL-G version is more than 1 minor behind",
		Description:    "An old wal-g may miss perf improvements and bug fixes.",
		Recommendation: "Upgrade wal-g; see release notes for breaking changes.",
		Predicate: func(s Snapshot) bool {
			// Heuristic only — full semver comparison would live in a versions package.
			return s.WalgVersion != "" && s.WalgVersion[0] < '1'
		},
	},
}

// RuleInfo is the JSON-friendly projection of a Rule (predicate stripped).
// Returned by the /configuration/advisor/rules endpoint that backs the
// help modal in the Findings UI.
type RuleInfo struct {
	Code           string `json:"code"`
	Severity       string `json:"severity"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	Impact         string `json:"impact"`
	Recommendation string `json:"recommendation"`
}

// Rules returns every rule in the registry as serializable metadata.
// Order is preserved so the UI can group by code prefix (C → critical,
// W → important, N → suggestion, I → info) without re-sorting.
func Rules() []RuleInfo {
	out := make([]RuleInfo, 0, len(builtinRules))
	for _, r := range builtinRules {
		out = append(out, RuleInfo{
			Code: r.Code, Severity: r.Severity, Title: r.Title,
			Description: r.Description, Impact: r.Impact,
			Recommendation: r.Recommendation,
		})
	}
	return out
}

// Engine is the rule runner — it persists findings to config_findings, with
// idempotent upsert keyed by (cluster_id, code).
type Engine struct{ pool *pgxpool.Pool }

func NewEngine(pool *pgxpool.Pool) *Engine { return &Engine{pool: pool} }

// Evaluate runs every rule and persists results.
func (e *Engine) Evaluate(ctx context.Context, clusterID uuid.UUID, snap Snapshot) error {
	for _, rule := range builtinRules {
		if rule.Predicate(snap) {
			const upsert = `
				INSERT INTO config_findings
					(cluster_id, code, severity, title, description, impact, recommendation, status)
				VALUES ($1, $2, $3::finding_severity_kind, $4, $5, $6, $7, 'open')
				ON CONFLICT (cluster_id, code) DO UPDATE SET
					severity = EXCLUDED.severity, title = EXCLUDED.title,
					description = EXCLUDED.description, impact = EXCLUDED.impact,
					recommendation = EXCLUDED.recommendation,
					status = CASE WHEN config_findings.status = 'ignored' THEN 'ignored' ELSE 'open' END,
					detected_at = now()
			`
			if _, err := e.pool.Exec(ctx, upsert,
				clusterID, rule.Code, rule.Severity, rule.Title,
				rule.Description, rule.Impact, rule.Recommendation,
			); err != nil {
				return err
			}
		} else {
			// Auto-resolve: if a previously-open finding no longer applies.
			const resolve = `
				UPDATE config_findings SET status = 'resolved', resolved_at = now()
				WHERE cluster_id = $1 AND code = $2 AND status = 'open'
			`
			if _, err := e.pool.Exec(ctx, resolve, clusterID, rule.Code); err != nil {
				return err
			}
		}
	}
	return nil
}

// HealthScore aggregates findings into a 0-100 score per cluster. Weighted:
// critical = -25, important = -10, suggestion = -3, info = -1.
func (e *Engine) HealthScore(ctx context.Context, clusterID uuid.UUID) (int, map[string]int, error) {
	const q = `
		SELECT severity, COUNT(*) FROM config_findings
		WHERE cluster_id = $1 AND status = 'open'
		GROUP BY severity
	`
	rows, err := e.pool.Query(ctx, q, clusterID)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var sev string
		var n int
		if err := rows.Scan(&sev, &n); err != nil {
			return 0, nil, err
		}
		counts[sev] = n
	}
	score := 100
	score -= 25 * counts["critical"]
	score -= 10 * counts["important"]
	score -= 3 * counts["suggestion"]
	score -= 1 * counts["info"]
	if score < 0 {
		score = 0
	}
	return score, counts, nil
}

// SnapshotFromBytes parses a JSON snapshot payload.
func SnapshotFromBytes(walgEnv, postgresSettings []byte) Snapshot {
	s := Snapshot{}
	_ = json.Unmarshal(walgEnv, &s.WalgEnv)
	_ = json.Unmarshal(postgresSettings, &s.PostgresSettings)
	return s
}

// leadingInt parses the leading run of digits (with optional sign) from s
// and returns the integer plus the remaining (trimmed) unit suffix. Unlike
// the old atoi, it does NOT bail to 0 on the first non-digit — so a
// unit-suffixed PG setting like "60s" or "15min" yields (60, "s") /
// (15, "min") instead of silently becoming 0 and defeating numeric rules.
func leadingInt(s string) (int, string, bool) {
	s = strings.TrimSpace(s)
	i := 0
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	start := i
	n := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		n = n*10 + int(s[i]-'0')
		i++
	}
	if i == start {
		return 0, "", false // no digits at all
	}
	if neg {
		n = -n
	}
	return n, strings.TrimSpace(s[i:]), true
}

// atoi parses a unitless integer, tolerating a trailing unit it then
// ignores. Kept for count-style settings (e.g. max_wal_senders) where the
// raw value has no unit but we still want robust leading-int parsing.
func atoi(s string) int {
	n, _, ok := leadingInt(s)
	if !ok {
		return 0
	}
	return n
}

// pgSeconds parses a PostgreSQL time-valued setting into seconds. PG time
// GUCs may carry a unit suffix (ms/s/min/h/d); a bare number uses the
// GUC's native unit, which for archive_timeout / checkpoint_timeout is
// seconds. Returns (seconds, ok); ok is false when the value is empty or
// unparseable. Fractional results round down (sub-second granularity does
// not matter for the thresholds these rules check).
func pgSeconds(s string) (int, bool) {
	n, unit, ok := leadingInt(s)
	if !ok {
		return 0, false
	}
	switch strings.ToLower(unit) {
	case "", "s":
		return n, true
	case "ms":
		return n / 1000, true
	case "min":
		return n * 60, true
	case "h":
		return n * 3600, true
	case "d":
		return n * 86400, true
	default:
		return 0, false
	}
}
