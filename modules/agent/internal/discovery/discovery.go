// SPDX-License-Identifier: AGPL-3.0-or-later
// Package discovery interrogates the local PostgreSQL instance and feeds
// the console with the periodic DiscoveryReport + role-change notifications.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/store"
)

// Sender is the small surface the discovery manager needs from the
// controlplane to push DiscoveryReport / RoleChanged frames. Kept narrow
// to keep tests trivial and avoid an import cycle inside the agent.
type Sender interface {
	Send(ctx context.Context, kind string, payload []byte) error
}

// Manager owns the pgx pool, the periodic loop, and the discovery cache.
type Manager struct {
	deps      *runtime.Deps
	pool      *pgxpool.Pool
	sender    Sender
	mu        sync.RWMutex
	role      string
	pgVersion string
	cached    *Report
}

// Report is the discovery payload pushed to the console.
type Report struct {
	CapturedAt      time.Time         `json:"captured_at"`
	PgVersion       string            `json:"pg_version"`
	Role            string            `json:"role"`
	DBSizeBytes     int64             `json:"db_size_bytes"`
	Extensions      []Extension       `json:"extensions"`
	Settings        map[string]string `json:"pg_settings"`
	WALLSN          string            `json:"wal_lsn"`
	LastArchivedAge int               `json:"last_archived_wal_age_seconds"`
	// LastArchivedAgeKnown distinguishes a genuine age of 0 (archiving is
	// caught up) from "the pg_stat_archiver probe failed / no WAL archived
	// yet" (B16). Without it a failed query left LastArchivedAge at the zero
	// value and the cluster looked perfectly caught-up while the truth was
	// unknown — masking a real WAL stall.
	LastArchivedAgeKnown bool     `json:"last_archived_wal_age_known"`
	LocalFindings        []string `json:"local_findings,omitempty"`
	// pg_stat_archiver snapshot shipped to the console so it can populate
	// wal_archive_status without dialing the managed host itself.
	LastArchivedWal            string `json:"last_archived_wal,omitempty"`
	LastArchivedTimeUnix       int64  `json:"last_archived_time_unix,omitempty"`
	ArchiverFailedCount        int64  `json:"archiver_failed_count,omitempty"`
	ArchiverLastFailedTimeUnix int64  `json:"archiver_last_failed_time_unix,omitempty"`
}

// Extension is the {name, version} pair from pg_extension.
type Extension struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// New constructs a Manager.
func New(d *runtime.Deps) *Manager { return &Manager{deps: d} }

// SetSender wires the controlplane sender used to push discovery reports
// and role-change notifications. Optional: if nil, refresh() still updates
// local state and metrics but won't push to the console.
func (m *Manager) SetSender(s Sender) {
	m.mu.Lock()
	m.sender = s
	m.mu.Unlock()
}

// Run is the long-lived loop: connect, perform initial discovery, then
// periodically refresh + emit heartbeats with PG signals.
func (m *Manager) Run(ctx context.Context) error {
	cfg := m.deps.Config.Get()
	logger := m.deps.Logger.With("component", "discovery")
	if err := m.connect(ctx); err != nil {
		logger.Warn("postgres unreachable at startup", "err", err)
		m.deps.Metrics.PgReachable.Set(0)
	} else {
		m.deps.Metrics.PgReachable.Set(1)
	}
	defer m.closePool()

	if err := m.refresh(ctx); err != nil {
		logger.Warn("initial discovery failed", "err", err)
	}

	discoveryTicker := time.NewTicker(cfg.Postgres.DiscoveryInterval)
	defer discoveryTicker.Stop()
	statsTicker := time.NewTicker(cfg.Postgres.StatsInterval)
	defer statsTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-discoveryTicker.C:
			if err := m.refresh(ctx); err != nil {
				logger.Warn("discovery refresh failed", "err", err)
			}
		case <-statsTicker.C:
			m.pollStats(ctx)
		}
	}
}

// HandleRequest is the registered handler for `discovery-request` commands.
func (m *Manager) HandleRequest(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		Force bool `json:"force"`
	}
	_ = json.Unmarshal(cmd.Payload, &body)
	cfg := m.deps.Config.Get()
	if body.Force || m.cacheExpired(cfg.Postgres.DiscoveryCacheTTL) {
		return m.refresh(ctx)
	}
	return nil
}

func (m *Manager) cacheExpired(ttl time.Duration) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cached == nil {
		return true
	}
	return time.Since(m.cached.CapturedAt) > ttl
}

// connect opens a pgx pool with peer-auth (Unix socket) by default. When no
// explicit DSN is configured the local instance is auto-discovered: the
// well-known socket directories are probed for a live .s.PGSQL.<port>
// socket and the first one that answers a ping wins. This makes a default
// agent.toml work on Debian/Ubuntu (/var/run/postgresql), RHEL and
// source/docker installs (/tmp) without the operator hand-writing a DSN.
func (m *Manager) connect(ctx context.Context) error {
	cfg := m.deps.Config.Get().Postgres
	dsn := cfg.DSN
	if dsn == "" {
		dsn = m.discoverLocalDSN(ctx, cfg.SocketDir, cfg.ObserverRole)
	}
	pcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return err
	}
	pcfg.MaxConns = 2
	pcfg.MinConns = 0
	pcfg.MaxConnLifetime = 10 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return err
	}
	m.pool = pool
	return nil
}

// discoverLocalDSN probes candidate unix-socket directories (the configured
// one first, then the distro defaults) for a live PostgreSQL socket and
// returns a peer-auth DSN for the first that answers. Falls back to the
// configured socket_dir verbatim when nothing answers, preserving the
// legacy behaviour (and its error message) for genuinely-down instances.
//
// dbname=postgres is mandatory here: without it libpq defaults the database
// name to the connecting role, which for our observer is
// `pgbelaycrew_observer` — a database PG has no reason to host.
func (m *Manager) discoverLocalDSN(ctx context.Context, socketDir, role string) string {
	candidates := []string{socketDir, "/var/run/postgresql", "/run/postgresql", "/tmp"}
	seen := map[string]bool{}
	for _, dir := range candidates {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		socks, _ := filepath.Glob(filepath.Join(dir, ".s.PGSQL.*"))
		for _, sock := range socks {
			port := strings.TrimPrefix(filepath.Base(sock), ".s.PGSQL.")
			if _, err := strconv.Atoi(port); err != nil {
				continue // .lock companion files etc.
			}
			dsn := fmt.Sprintf("host=%s port=%s user=%s dbname=postgres sslmode=disable", dir, port, role)
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			conn, err := pgx.Connect(pctx, dsn)
			cancel()
			if err != nil {
				continue
			}
			_ = conn.Close(context.Background())
			if dir != socketDir || port != "5432" {
				m.deps.Logger.Info("postgres auto-discovered",
					"socket_dir", dir, "port", port)
			}
			return dsn
		}
	}
	return fmt.Sprintf("host=%s user=%s dbname=postgres sslmode=disable", socketDir, role)
}

func (m *Manager) closePool() {
	if m.pool != nil {
		m.pool.Close()
	}
}

// refresh runs a full discovery and persists the result in the cache + DB.
func (m *Manager) refresh(ctx context.Context) error {
	if m.pool == nil {
		return errors.New("pg pool not initialised")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r := &Report{CapturedAt: time.Now().UTC(), Settings: map[string]string{}}

	if err := m.pool.QueryRow(cctx, `SELECT version()`).Scan(&r.PgVersion); err != nil {
		m.deps.Metrics.PgReachable.Set(0)
		return err
	}
	m.deps.Metrics.PgReachable.Set(1)

	var inRecovery bool
	if err := m.pool.QueryRow(cctx, `SELECT pg_is_in_recovery()`).Scan(&inRecovery); err != nil {
		return err
	}
	prevRole := m.role
	if inRecovery {
		r.Role = "replica"
	} else {
		r.Role = "primary"
	}
	if err := m.pool.QueryRow(cctx, `SELECT pg_database_size(current_database())`).Scan(&r.DBSizeBytes); err != nil {
		return err
	}
	rows, err := m.pool.Query(cctx, `SELECT extname, extversion FROM pg_extension`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name, version string
		if err := rows.Scan(&name, &version); err != nil {
			rows.Close()
			return err
		}
		r.Extensions = append(r.Extensions, Extension{Name: name, Version: version})
	}
	rows.Close()
	// B16: a partial-iteration error (connection reset mid-stream) surfaces
	// only via rows.Err(); without this check a truncated extension list would
	// be reported as complete.
	if err := rows.Err(); err != nil {
		return err
	}

	// [B14] Fetch every whitelisted setting in a single round-trip rather
	// than one QueryRow per setting (was 12 round-trips per discovery tick).
	if srows, err := m.pool.Query(cctx,
		`SELECT name, setting FROM pg_settings WHERE name = ANY($1)`, whitelistedSettings,
	); err == nil {
		for srows.Next() {
			var name, value string
			if err := srows.Scan(&name, &value); err != nil {
				srows.Close()
				return err
			}
			r.Settings[name] = value
		}
		srows.Close()
		if err := srows.Err(); err != nil {
			return err
		}
	}

	if r.Role == "primary" {
		_ = m.pool.QueryRow(cctx, `SELECT pg_current_wal_lsn()::text`).Scan(&r.WALLSN)
	} else {
		_ = m.pool.QueryRow(cctx, `SELECT pg_last_wal_receive_lsn()::text`).Scan(&r.WALLSN)
	}
	// B16: distinguish a real age of 0 from a probe failure / never-archived.
	// last_archived_time IS NULL (no WAL archived yet) and a scan error both
	// leave the age UNKNOWN — only a successful scan of a non-NULL time sets
	// LastArchivedAgeKnown. The query returns NULL (not 0) when nothing has
	// been archived so the two cases are distinguishable here.
	//
	// The same probe also captures the full pg_stat_archiver row (last WAL
	// name/time, cumulative + last failure) so the console can derive WAL
	// archiving health from this report instead of opening its own
	// superuser connection to the host.
	var (
		ageSecPtr      *int
		lastWal        *string
		lastTime       *time.Time
		failedCount    *int64
		lastFailedTime *time.Time
	)
	if err := m.pool.QueryRow(cctx, `
		SELECT EXTRACT(EPOCH FROM (now() - last_archived_time))::int,
		       last_archived_wal, last_archived_time,
		       COALESCE(failed_count, 0), last_failed_time
		  FROM pg_stat_archiver`,
	).Scan(&ageSecPtr, &lastWal, &lastTime, &failedCount, &lastFailedTime); err != nil {
		m.deps.Logger.Warn("discovery: pg_stat_archiver probe failed", "err", err)
	} else {
		if ageSecPtr != nil {
			r.LastArchivedAge = *ageSecPtr
			r.LastArchivedAgeKnown = true
		}
		if lastWal != nil {
			r.LastArchivedWal = *lastWal
		}
		if lastTime != nil {
			r.LastArchivedTimeUnix = lastTime.Unix()
		}
		if failedCount != nil {
			r.ArchiverFailedCount = *failedCount
		}
		if lastFailedTime != nil {
			r.ArchiverLastFailedTimeUnix = lastFailedTime.Unix()
		}
	}

	r.LocalFindings = m.detectLocalFindings(cctx)

	m.mu.Lock()
	m.cached = r
	m.role = r.Role
	m.pgVersion = r.PgVersion
	sender := m.sender
	m.mu.Unlock()
	m.deps.Metrics.PgRole.Reset()
	m.deps.Metrics.PgRole.WithLabelValues(r.Role).Set(1)

	body, _ := json.Marshal(r)
	_ = m.persistCache(ctx, r.CapturedAt, body)

	m.pushReport(ctx, sender, r)
	if prevRole != "" && prevRole != r.Role {
		m.deps.Logger.Warn("role transition", "from", prevRole, "to", r.Role)
		m.pushRoleChanged(ctx, sender, prevRole, r.Role, r.CapturedAt)
	}
	return nil
}

// pushReport mirrors the cached Report onto the proto wire shape and sends
// it to the console. Best-effort: a transient send failure is logged and
// dropped — the next refresh will retry.
func (m *Manager) pushReport(ctx context.Context, sender Sender, r *Report) {
	if sender == nil {
		return
	}
	exts := make([]map[string]string, 0, len(r.Extensions))
	for _, e := range r.Extensions {
		exts = append(exts, map[string]string{"name": e.Name, "version": e.Version})
	}
	body, err := json.Marshal(map[string]any{
		"pg_version":                     r.PgVersion,
		"role":                           r.Role,
		"db_size_bytes":                  r.DBSizeBytes,
		"extensions":                     exts,
		"pg_settings":                    r.Settings,
		"captured_at_unix":               r.CapturedAt.Unix(),
		"current_wal_lsn":                r.WALLSN,
		"last_archived_wal":              r.LastArchivedWal,
		"last_archived_time_unix":        r.LastArchivedTimeUnix,
		"archiver_failed_count":          r.ArchiverFailedCount,
		"archiver_last_failed_time_unix": r.ArchiverLastFailedTimeUnix,
	})
	if err != nil {
		m.deps.Logger.Warn("encode discovery.report", "err", err)
		return
	}
	if err := sender.Send(ctx, "discovery.report", body); err != nil {
		m.deps.Logger.Debug("send discovery.report skipped", "err", err)
	}
}

func (m *Manager) pushRoleChanged(ctx context.Context, sender Sender, from, to string, at time.Time) {
	if sender == nil {
		return
	}
	body, err := json.Marshal(map[string]any{
		"from":    from,
		"to":      to,
		"at_unix": at.Unix(),
	})
	if err != nil {
		return
	}
	if err := sender.Send(ctx, "role.changed", body); err != nil {
		m.deps.Logger.Warn("send role.changed failed", "err", err, "from", from, "to", to)
	}
}

// HealthSnapshot is the per-tick view exposed to the controlplane heartbeat
// loop. Defaults to "unhealthy" when the cache hasn't been populated yet so
// the console can flag agents that haven't completed an initial discovery.
func (m *Manager) HealthSnapshot() controlplane.HealthSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cached == nil {
		return controlplane.HealthSnapshot{Status: "unhealthy", Role: m.role}
	}
	// B16: when the WAL age is unknown (probe failed, or nothing archived yet)
	// report -1 rather than 0, so the console does not read an unknown age as
	// "archiving is perfectly caught up". A genuine, known age of 0 still maps
	// to 0.
	walAge := -1
	if m.cached.LastArchivedAgeKnown {
		walAge = m.cached.LastArchivedAge
		if walAge < 0 {
			walAge = 0
		}
		if walAge > math.MaxInt32 {
			walAge = math.MaxInt32
		}
	}
	return controlplane.HealthSnapshot{
		Status: "healthy",
		Role:   m.cached.Role,
		LSN:    m.cached.WALLSN,
		WALAge: int32(walAge),
	}
}

// pollStats polls pg_stat_archiver and current LSN; updates metrics and the
// running RPO indicator.
func (m *Manager) pollStats(ctx context.Context) {
	if m.pool == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var failedCount int
	if err := m.pool.QueryRow(cctx, `SELECT COALESCE(failed_count, 0) FROM pg_stat_archiver`).Scan(&failedCount); err == nil {
		m.deps.Metrics.PgArchiveFailed.Add(float64(failedCount))
	}
	var ageSec int
	if err := m.pool.QueryRow(cctx,
		`SELECT COALESCE(EXTRACT(EPOCH FROM (now() - last_archived_time))::int, 0) FROM pg_stat_archiver`,
	).Scan(&ageSec); err == nil {
		m.deps.Metrics.PgWalAge.Set(float64(ageSec))
	}
}

// detectLocalFindings runs cheap PG-side sanity checks.
//
// B21: each finding is CLEARED (cleared_at set, row retained for audit) when
// its condition no longer holds, instead of being left as a stale critical
// forever after the operator fixes the setting. We only touch a finding when
// the probe actually succeeded — a query error leaves the prior state intact
// rather than fabricating "resolved" (which would mask the real condition the
// way a swallowed error masked it before, cf. B16).
func (m *Manager) detectLocalFindings(ctx context.Context) []string {
	out := []string{}

	var checksums string
	if err := m.pool.QueryRow(ctx, `SHOW data_checksums`).Scan(&checksums); err != nil {
		m.deps.Logger.Warn("discovery: data_checksums probe failed", "err", err)
	} else if checksums != "on" {
		_ = m.deps.Store.SetFinding(ctx, store.LocalFinding{
			Code: "WALG-LOCAL-NO-CHECKSUMS", Severity: "important",
			Details: "data_checksums is off; corruption may go undetected",
		})
		out = append(out, "WALG-LOCAL-NO-CHECKSUMS")
	} else {
		// Condition resolved — operator turned checksums on.
		_ = m.deps.Store.ClearFinding(ctx, "WALG-LOCAL-NO-CHECKSUMS")
	}

	var walLevel string
	if err := m.pool.QueryRow(ctx, `SHOW wal_level`).Scan(&walLevel); err != nil {
		m.deps.Logger.Warn("discovery: wal_level probe failed", "err", err)
	} else if walLevel == "minimal" {
		_ = m.deps.Store.SetFinding(ctx, store.LocalFinding{
			Code: "WALG-LOCAL-WAL-LEVEL-MINIMAL", Severity: "critical",
			Details: "wal_level=minimal disables archive shipping",
		})
		out = append(out, "WALG-LOCAL-WAL-LEVEL-MINIMAL")
	} else {
		// Condition resolved — wal_level raised to replica/logical.
		_ = m.deps.Store.ClearFinding(ctx, "WALG-LOCAL-WAL-LEVEL-MINIMAL")
	}

	return out
}

func (m *Manager) persistCache(ctx context.Context, ts time.Time, body []byte) error {
	const q = `
		INSERT INTO discovery_cache (id, captured_at, payload) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET captured_at = excluded.captured_at, payload = excluded.payload
	`
	_, err := m.deps.Store.DB().ExecContext(ctx, q, ts.UTC().Format(time.RFC3339), string(body))
	return err
}

// Latest returns the cached report.
func (m *Manager) Latest() *Report {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cached
}

// whitelistedSettings is the strict allow-list shared with the backend
// (cf. spec addendum §11.4.1). No secret-bearing settings remain.
var whitelistedSettings = []string{
	"server_version", "wal_level", "archive_mode", "archive_command", "archive_timeout",
	"max_wal_size", "min_wal_size", "wal_compression", "checkpoint_timeout",
	"shared_preload_libraries", "data_checksums", "max_connections",
	// Needed by the console's config-advisor rules (evaluated from this
	// report instead of a console→host superuser connection):
	"max_wal_senders", "full_page_writes",
	// data_directory needs pg_read_all_settings (or superuser) to be
	// visible; absent rows are tolerated. When present it feeds the
	// backup pipeline's PGDATA resolution so a default agent.toml works
	// without a hand-pinned postgres.data_dir.
	"data_directory",
}
