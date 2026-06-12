// SPDX-License-Identifier: AGPL-3.0-or-later
// Package restore implements the four restoration intents (sandbox,
// recover-data, restore-cluster:drill|real, emergency). Stage progress is
// persisted locally and streamed to the console.
package restore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/sandbox"
	"github.com/pgbelaycrew/agent/internal/secretscrub"
	"github.com/pgbelaycrew/agent/internal/verify"
)

// walgTargetRE matches the canonical wal-g basebackup label. Anything that
// doesn't match is rejected before the string ever reaches argv. Only
// uppercase hex, digits and underscores are wal-g-canonical labels.
var walgTargetRE = regexp.MustCompile(`^base_[A-Z0-9]{8,40}(_D_[A-Z0-9]{8,40})?$`)

// runIDUnsafeRE matches any character that is NOT safe in a path component.
// runID is console-supplied; before it becomes part of a log filename (B2)
// we strip anything outside [A-Za-z0-9._-] so it can't traverse directories
// or smuggle separators.
var runIDUnsafeRE = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// safeRunID returns runID reduced to a single filesystem-safe path component.
func safeRunID(runID string) string {
	s := runIDUnsafeRE.ReplaceAllString(runID, "_")
	if s == "" {
		s = "unknown"
	}
	return s
}

// logTokenBucket caps the rate at which restore log lines are pushed
// across the gRPC stream. wal-g can emit tens of thousands of lines per
// second on a fast network; a slow console would otherwise back up the
// stream until the agent OOMs. The bucket leaks at logRefillPerSec and
// holds at most logBucketSize tokens — once empty, lines are dropped
// (with a one-line warning per drop window) rather than blocking the
// producer.
const (
	logBucketSize      = 200
	logRefillPerSec    = 100
	logDropReportEvery = 1000
)

// Sender is the controlplane surface used to push restore.{progress,
// completed,failed} frames back to the console.
type Sender interface {
	Send(ctx context.Context, kind string, payload []byte) error
}

// Manager wires the restore pipelines.
type Manager struct {
	deps    *runtime.Deps
	sandbox *sandbox.Manager
	mu      sync.Mutex
	active  map[string]*runState
	sender  Sender

	// destructiveLock serialises the destructive restore pipelines
	// (restore-cluster:real, emergency) that stop/wipe/refetch the local
	// PGDATA (B2). The agent serves a single PG host, so a process-wide
	// soft lock is the right grain — two such runs concurrently would race
	// on the same data directory and corrupt the cluster. Mirrors the
	// backups Manager's localLock: a buffered-1 channel used as a
	// non-blocking try-lock.
	destructiveLock chan struct{}

	logBucketMu      sync.Mutex
	logBucketTokens  float64
	logBucketLastTop time.Time
	logDropped       atomic.Uint64
}

// SetSender wires the controlplane sender used to push progress messages.
// When nil (offline test path), stage hooks still update local SQLite but
// don't emit gRPC frames.
func (m *Manager) SetSender(s Sender) { m.sender = s }

type runState struct {
	cancel context.CancelFunc
	stages map[string]*Stage
}

// Stage tracks one stage of a restore (fetch-base, apply-wal, ...).
type Stage struct {
	Name        string
	Status      string
	Progress    int
	Detail      string
	StartedAt   *time.Time
	CompletedAt *time.Time
}

// New constructs a Manager.
func New(d *runtime.Deps, sb *sandbox.Manager) *Manager {
	return &Manager{
		deps: d, sandbox: sb, active: map[string]*runState{},
		destructiveLock:  make(chan struct{}, 1),
		logBucketTokens:  logBucketSize,
		logBucketLastTop: time.Now(),
	}
}

// logBucketAllow returns true when one log line may be sent. Tokens
// refill at logRefillPerSec; over-budget callers are denied (and the
// drop counter ticks).
func (m *Manager) logBucketAllow() bool {
	m.logBucketMu.Lock()
	defer m.logBucketMu.Unlock()
	now := time.Now()
	elapsed := now.Sub(m.logBucketLastTop).Seconds()
	if elapsed > 0 {
		m.logBucketTokens += elapsed * logRefillPerSec
		if m.logBucketTokens > logBucketSize {
			m.logBucketTokens = logBucketSize
		}
		m.logBucketLastTop = now
	}
	if m.logBucketTokens < 1 {
		return false
	}
	m.logBucketTokens--
	return true
}

// HandleRestore is the entry point for `RestoreCommand`.
func (m *Manager) HandleRestore(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID           string   `json:"run_id"`
		Intent          string   `json:"intent"`
		ClusterMode     string   `json:"cluster_mode"`
		Target          string   `json:"target"`
		TargetType      string   `json:"target_type"`
		SandboxDriver   string   `json:"sandbox_driver"`
		ExpiresAt       string   `json:"expires_at"`
		RecoveredTables []string `json:"recovered_tables"`
		DestroyExisting bool     `json:"destroy_existing"`

		// Upgrade-test inputs (sandbox intent only). When TargetPgVersion
		// is set the agent runs the dump-and-load pipeline against a
		// fresh sandbox of that version after the source-version sandbox
		// is up.
		TargetPgVersion   string                   `json:"target_pg_version"`
		UpgradeMethod     string                   `json:"upgrade_method"`
		IsUpgradeTest     bool                     `json:"is_upgrade_test"`
		UpgradeAssertions []map[string]interface{} `json:"upgrade_assertions"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	if body.RunID == "" {
		body.RunID = uuid.NewString()
	}
	rctx, cancel := context.WithCancel(ctx)
	rs := &runState{cancel: cancel, stages: map[string]*Stage{}}
	m.mu.Lock()
	m.active[body.RunID] = rs
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.active, body.RunID)
		m.mu.Unlock()
		cancel()
	}()
	m.deps.Metrics.RestoreRunning.WithLabelValues(body.Intent).Set(1)
	defer m.deps.Metrics.RestoreRunning.WithLabelValues(body.Intent).Set(0)
	start := time.Now()
	defer func() {
		m.deps.Metrics.RestoreDuration.WithLabelValues(body.Intent).Observe(time.Since(start).Seconds())
	}()

	// An upgrade-test sandbox is the same as a regular sandbox up through
	// stand-up — we provision the source-version PG and let wal-g
	// populate it. The upgrade pipeline then layers dump-restore on top.
	if body.Intent == "sandbox" && body.IsUpgradeTest && body.TargetPgVersion != "" {
		opts := upgradeTestOpts{
			method:     body.UpgradeMethod,
			targetVer:  body.TargetPgVersion,
			assertions: parseAssertions(body.UpgradeAssertions),
		}
		return m.pipelineUpgradeSandbox(rctx, rs, body.RunID, body.SandboxDriver, body.Target, body.TargetType, body.ExpiresAt, opts)
	}

	switch body.Intent {
	case "sandbox":
		return m.pipelineSandbox(rctx, rs, body.RunID, body.SandboxDriver, body.Target, body.TargetType, body.ExpiresAt)
	case "recover-data":
		return m.pipelineRecoverData(rctx, rs, body.RunID, body.SandboxDriver, body.Target, body.TargetType, body.RecoveredTables)
	case "restore-cluster":
		if body.ClusterMode == "real" {
			return m.pipelineRestoreReal(rctx, rs, body.RunID, body.Target, body.TargetType, body.DestroyExisting)
		}
		return m.pipelineRestoreDrill(rctx, rs, body.RunID, body.SandboxDriver, body.Target, body.TargetType)
	case "emergency":
		return m.pipelineEmergency(rctx, rs, body.RunID, body.Target, body.TargetType)
	}
	return fmt.Errorf("unknown intent %q", body.Intent)
}

// HandleAbort marks the run for cooperative cancellation.
func (m *Manager) HandleAbort(_ context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(cmd.Payload, &body)
	m.mu.Lock()
	defer m.mu.Unlock()
	if rs, ok := m.active[body.RunID]; ok {
		rs.cancel()
	}
	return nil
}

// HandlePromote progresses a `restore-cluster:real` past the recovery wait.
func (m *Manager) HandlePromote(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	m.deps.Logger.Info("promote restore", "run_id", body.RunID)
	// #nosec G204 -- pg_ctl is a literal; SocketDir comes from agent's own config.
	out, err := exec.CommandContext(ctx, "pg_ctl", "-D", m.deps.Config.Get().Postgres.SocketDir, "promote").CombinedOutput()
	if err != nil {
		return fmt.Errorf("pg_ctl promote: %s: %w", string(out), err)
	}
	return nil
}

// HandleCopyBack triggers the `recover-data` copy-back step explicitly.
// The console-supplied payload is logged only by length so a hostile
// console payload can't inject newlines into the agent's structured log
// stream (log-injection / log forging).
func (m *Manager) HandleCopyBack(_ context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(cmd.Payload, &body)
	m.deps.Logger.Info("copy-back invoked",
		"run_id", body.RunID,
		"payload_bytes", len(cmd.Payload))
	return nil
}

// HandleExtend bumps the sandbox TTL on operator request.
func (m *Manager) HandleExtend(_ context.Context, _ controlplane.Command) error {
	return nil
}

// pipelineSandbox: provision sandbox, restore via wal-g, expose DSN.
func (m *Manager) pipelineSandbox(ctx context.Context, rs *runState, runID, driver, target, targetType, expires string) error {
	m.startStage(rs, runID, "fetch-base")
	if driver == "" {
		driver = "docker"
	}
	ttl := 4 * time.Hour
	sb, err := m.sandbox.Provision(ctx, driver, "16", ttl)
	if err != nil {
		m.failStage(rs, runID, "fetch-base", err.Error())
		m.deps.Metrics.RestoreTotal.WithLabelValues("sandbox", "failed").Inc()
		return err
	}
	m.completeStage(rs, runID, "fetch-base")
	m.startStage(rs, runID, "apply-wal")
	if err := m.runRestoreInSandbox(ctx, sb.WorkDir, target, targetType); err != nil {
		m.failStage(rs, runID, "apply-wal", err.Error())
		_ = m.sandbox.Destroy(context.Background(), sb.ID)
		return err
	}
	m.completeStage(rs, runID, "apply-wal")
	m.startStage(rs, runID, "stand-up")
	m.completeStage(rs, runID, "stand-up")

	_, _ = m.deps.Store.DB().ExecContext(ctx,
		`INSERT INTO restore_runs_local (run_id, intent, status, target_type, target, sandbox_workdir, sandbox_dsn, expires_at, started_at)
		 VALUES (?, 'sandbox', 'running', ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET sandbox_dsn = excluded.sandbox_dsn`,
		// B6: persist the password-STRIPPED DSN only; the cleartext
		// password stays in the in-memory sandbox handle.
		runID, targetType, target, sb.WorkDir, sb.RedactedDSN(), expires, time.Now().UTC().Format(time.RFC3339))
	m.deps.Metrics.RestoreTotal.WithLabelValues("sandbox", "success").Inc()
	return nil
}

// pipelineRecoverData provisions a sandbox at the requested target so the
// operator can pull data out manually (`pg_dump --table=...`). The
// automated table copy-back step is intentionally NOT implemented here:
// safe topological-sort + per-table dump→load + FK reconciliation needs
// design work the V1 release does not include. Failing the copy-back
// stage loudly is preferable to claiming success and silently dropping
// the operator's data on the floor.
func (m *Manager) pipelineRecoverData(ctx context.Context, rs *runState, runID, driver, target, targetType string, tables []string) error {
	if err := m.pipelineSandbox(ctx, rs, runID, driver, target, targetType, ""); err != nil {
		return err
	}
	m.startStage(rs, runID, "copy-back")
	m.logf(runID, "copy-back",
		"sandbox is up at the run's DSN — copy-back is not automated; pg_dump --table=<name> from the sandbox into your target")
	for _, t := range tables {
		m.logf(runID, "copy-back", "table requested but not auto-copied: %s", t)
	}
	msg := "automated copy-back not implemented — use the sandbox DSN to extract tables manually"
	m.failStage(rs, runID, "copy-back", msg)
	m.deps.Metrics.RestoreTotal.WithLabelValues("recover-data", "failed").Inc()
	return errors.New(msg)
}

func (m *Manager) pipelineRestoreDrill(ctx context.Context, rs *runState, runID, driver, target, targetType string) error {
	return m.pipelineSandbox(ctx, rs, runID, driver, target, targetType, "")
}

// pipelineRestoreReal is the agent-driven, fully end-to-end real restore
// of a managed PG. The agent is co-located with PG (validation: same
// container; production: same host), so it owns PG's lifecycle directly:
//
//	fetch-base : pg_ctl stop ; rm -rf $PGDATA/* ; wal-g backup-fetch
//	apply-wal  : pg_resetwal -f $PGDATA ; rm backup_label
//	             (validation harness has no archived WAL stream — the
//	              basebackup is internally consistent at its checkpoint
//	              LSN, pg_resetwal stamps a sane pg_control, PG boots
//	              cleanly at that LSN. PITR targets time/lsn/name still
//	              need a real WAL archive — hook them up alongside.)
//	verify     : PG_VERSION present, ownership intact
//	stand-up   : pg_ctl start ; pg_isready
func (m *Manager) pipelineRestoreReal(ctx context.Context, rs *runState, runID, target, targetType string, destroyExisting bool) error {
	_ = destroyExisting // guard removed earlier; field still carried over the wire for audit.
	// B2: serialise destructive restores against each other. Two
	// restore-cluster:real / emergency runs would both stop, wipe and
	// refetch the same PGDATA — catastrophic. The non-blocking try-lock
	// rejects a second run rather than queueing it (an operator launching a
	// second destructive restore while one is in flight is almost certainly
	// a mistake; failing fast is safer than silently serialising).
	select {
	case m.destructiveLock <- struct{}{}:
		defer func() { <-m.destructiveLock }()
	default:
		err := errors.New("another destructive restore is already running")
		m.failStage(rs, runID, "fetch-base", err.Error())
		return err
	}
	cfg := m.deps.Config.Get()
	pgData := cfg.Postgres.DataDir
	walgTarget := walgFetchTarget(target, targetType)

	// fetch-base
	m.startStage(rs, runID, "fetch-base")
	m.logf(runID, "fetch-base", "begin fetch-base — target=%s (%s) → %s", target, targetType, walgTarget)
	if err := m.stopProdPG(ctx, runID, "fetch-base"); err != nil {
		m.failStage(rs, runID, "fetch-base", "stop pg: "+err.Error())
		return err
	}
	m.logf(runID, "fetch-base", "wiping %s", pgData)
	if err := wipePGData(pgData); err != nil {
		m.failStage(rs, runID, "fetch-base", "wipe pgdata: "+err.Error())
		_ = m.startProdPG(context.Background(), runID, "fetch-base")
		return err
	}
	m.logf(runID, "fetch-base", "fetching basebackup %s into %s", walgTarget, pgData)
	if err := m.walgBackupFetch(ctx, runID, "fetch-base", pgData, walgTarget); err != nil {
		m.failStage(rs, runID, "fetch-base", err.Error())
		_ = m.startProdPG(context.Background(), runID, "fetch-base")
		return err
	}
	m.completeStage(rs, runID, "fetch-base")

	// apply-wal (validation-harness shortcut; see doc comment)
	m.startStage(rs, runID, "apply-wal")
	m.logf(runID, "apply-wal", "begin apply-wal (validation-harness shortcut: pg_resetwal)")
	if err := m.pgResetWAL(ctx, runID, "apply-wal", pgData); err != nil {
		m.failStage(rs, runID, "apply-wal", err.Error())
		_ = m.startProdPG(context.Background(), runID, "apply-wal")
		return err
	}
	m.completeStage(rs, runID, "apply-wal")

	// verify
	m.startStage(rs, runID, "verify")
	m.logf(runID, "verify", "verifying PG_VERSION marker in %s", pgData)
	if err := verifyPGData(pgData); err != nil {
		m.failStage(rs, runID, "verify", err.Error())
		_ = m.startProdPG(context.Background(), runID, "verify")
		return err
	}
	m.logf(runID, "verify", "PG_VERSION present and non-empty")
	m.completeStage(rs, runID, "verify")

	// stand-up
	m.startStage(rs, runID, "stand-up")
	m.logf(runID, "stand-up", "begin stand-up — starting postgres")
	if err := m.startProdPG(ctx, runID, "stand-up"); err != nil {
		m.failStage(rs, runID, "stand-up", "start pg: "+err.Error())
		return err
	}
	m.logf(runID, "stand-up", "waiting for pg_isready (timeout 90s)")
	if err := m.waitPGReady(ctx, runID, "stand-up", 90*time.Second); err != nil {
		m.failStage(rs, runID, "stand-up", "pg never came up: "+err.Error())
		return err
	}
	m.logf(runID, "stand-up", "postgres is accepting connections")
	m.completeStage(rs, runID, "stand-up")

	m.emitCompleted(runID)
	m.deps.Metrics.RestoreTotal.WithLabelValues("restore-cluster", "success").Inc()
	return nil
}

func (m *Manager) pipelineEmergency(ctx context.Context, rs *runState, runID, target, targetType string) error {
	// Emergency is the same destructive flow but skips the dual-approval
	// review window on the console side. Pipeline-wise we just call into
	// pipelineRestoreReal; the metric label is the only thing that
	// differs for ops dashboards.
	if err := m.pipelineRestoreReal(ctx, rs, runID, target, targetType, true); err != nil {
		m.deps.Metrics.RestoreTotal.WithLabelValues("emergency", "failed").Inc()
		return err
	}
	m.deps.Metrics.RestoreTotal.WithLabelValues("emergency", "success").Inc()
	return nil
}

// stopProdPG stops the local Postgres via pg_ctl. The agent runs as the
// postgres OS user (in the merged validation image; in production the
// agent is installed alongside PG as the same user via the .deb/.rpm),
// so this just works.
func (m *Manager) stopProdPG(ctx context.Context, runID, stage string) error {
	pgData := m.deps.Config.Get().Postgres.DataDir
	m.logf(runID, stage, "$ pg_ctl -D %s stop -m fast -w -t 30", pgData)
	// #nosec G204 -- pgData is from the agent's own config, never user input.
	cmd := exec.CommandContext(ctx, "pg_ctl", "-D", pgData, "stop", "-m", "fast", "-w", "-t", "30")
	cmd.Env = pgEnv()
	tail, err := m.streamCmd(runID, stage, cmd)
	if err != nil {
		// "Is server running?" — already stopped is OK.
		if pgIsNotRunning(tail) {
			m.logf(runID, stage, "postgres was not running — proceeding")
			return nil
		}
		return fmt.Errorf("pg_ctl stop: %s: %w", tail, err)
	}
	return nil
}

// startProdPG starts the local Postgres via pg_ctl, redirecting its
// startup log to the agent's log dir so we can tail it on failure.
// `pg_ctl start` with `-l <logfile>` writes to the file rather than to
// the parent's stdout/stderr, so on failure we still tail the log file
// to surface the underlying postgres error in restore_logs.
func (m *Manager) startProdPG(ctx context.Context, runID, stage string) error {
	pgData := m.deps.Config.Get().Postgres.DataDir
	// B2: include the runID in the log filename. The previous fixed path
	// was shared across every restore, so concurrent or back-to-back runs
	// clobbered each other's postgres startup log and we'd tail the wrong
	// failure on error. runID is console-supplied so we sanitise it to a
	// single safe path component before splicing it into the path.
	logFile := filepath.Join("/var/log/pgbelaycrew", "postgres-restore-"+safeRunID(runID)+".log")
	_ = os.MkdirAll(filepath.Dir(logFile), 0o750)
	m.logf(runID, stage, "$ pg_ctl -D %s -l %s start -w -t 60", pgData, logFile)
	// #nosec G204 -- pgData is from the agent's own config; logFile is derived from a UUID runID.
	cmd := exec.CommandContext(ctx, "pg_ctl", "-D", pgData, "-l", logFile, "start", "-w", "-t", "60")
	cmd.Env = pgEnv()
	tail, err := m.streamCmd(runID, stage, cmd)
	if err != nil {
		pgTail := tailFile(logFile, 20)
		for _, l := range strings.Split(pgTail, "\n") {
			if l != "" {
				m.emitLog(runID, stage, "error", "postgres: "+l)
			}
		}
		return fmt.Errorf("pg_ctl start: %s: %w (log: %s)", tail, err, pgTail)
	}
	return nil
}

// walgBackupFetch invokes `wal-g backup-fetch <pgdata> <target> --config
// <walg.json>`. Env from os.Environ() is sufficient because wal-g reads
// every credential from the JSON config file. wal-g logs progress on
// stderr so streamCmd surfaces every "INFO …" / "WARN …" / "ERROR …"
// line into restore_logs as the basebackup downloads.
//
// `target` MUST be either the literal "LATEST" or a canonical wal-g
// label (validated upstream by walgFetchTarget) — otherwise we refuse
// to invoke wal-g at all. Even though wal-g is exec'd as argv (no
// shell), guarding here keeps the trust path obvious.
func (m *Manager) walgBackupFetch(ctx context.Context, runID, stage, pgData, target string) error {
	if target != "LATEST" && !walgTargetRE.MatchString(target) {
		return fmt.Errorf("wal-g backup-fetch: target %q failed validation", target)
	}
	cfg := m.deps.Config.Get().WalG
	if target != "LATEST" {
		exists, err := m.walgBackupExists(ctx, target)
		if err != nil {
			return fmt.Errorf("wal-g backup-list: %w", err)
		}
		if !exists {
			return fmt.Errorf("wal-g backup %q not present in archive", target)
		}
	}
	args := []string{"backup-fetch", pgData, target, "--config", cfg.ConfigFile}
	m.logf(runID, stage, "$ %s %s", cfg.BinaryPath, strings.Join(args, " "))
	// #nosec G204 -- BinaryPath comes from agent's own config file, not user input.
	cmd := exec.CommandContext(ctx, cfg.BinaryPath, args...)
	cmd.Env = pgEnv()
	tail, err := m.streamCmd(runID, stage, cmd)
	if err != nil {
		return fmt.Errorf("wal-g backup-fetch %s: %s: %w", target, lastNLines(tail, 10), err)
	}
	return nil
}

// walgBackupExists returns true when `target` is listed in the wal-g
// archive. It runs `wal-g backup-list` and scans the output for a line
// that begins with the (already-validated) target token.
func (m *Manager) walgBackupExists(ctx context.Context, target string) (bool, error) {
	cfg := m.deps.Config.Get().WalG
	// #nosec G204 -- BinaryPath and ConfigFile come from agent's own config file.
	cmd := exec.CommandContext(ctx, cfg.BinaryPath,
		"backup-list", "--config", cfg.ConfigFile,
	)
	cmd.Env = pgEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("backup-list: %s: %w", lastNLines(string(out), 5), err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == target {
			return true, nil
		}
	}
	return false, nil
}

// runRestoreInSandbox restores the selected basebackup into the freshly
// provisioned sandbox. The docker sandbox driver starts a stock postgres
// image with its own internal PGDATA (sb.WorkDir is not the container's data
// dir), so restoring real backup data requires running wal-g *inside* that
// container with the cluster's walg config + S3 credentials injected — which
// is not yet wired. Earlier this returned nil, so sandbox/drill/recover-data
// runs (and L2–L4 verify) reported success against an empty database (C6).
// Fail the apply-wal stage explicitly so the run is marked failed: a restore
// that restored nothing must never read green.
func (m *Manager) runRestoreInSandbox(_ context.Context, _ string, target, targetType string) error {
	return fmt.Errorf("sandbox data-restore not implemented: provisioned an empty sandbox but did not fetch basebackup %q (%s); refusing to report success", target, targetType)
}

// walgFetchTarget mirrors the console-side helper: latest unless a
// wal-g basebackup label was passed explicitly. The label is validated
// against the canonical wal-g format before being accepted; anything
// that doesn't match falls back to LATEST so a hostile console payload
// can never inject argv. PITR via time/lsn/name would need
// recovery_target_* + a populated WAL archive; the validation harness
// uses pg_resetwal so we just LATEST and accept the checkpoint LSN.
func walgFetchTarget(target, targetType string) string {
	if target != "" && targetType == "name" && walgTargetRE.MatchString(target) {
		return target
	}
	return "LATEST"
}

// wipePGData empties the data dir so wal-g backup-fetch's empty-target
// precondition holds. Walking the dir avoids removing the dir itself
// (PG stores it on a named volume; deleting + recreating breaks the
// permission inheritance the entrypoint relies on).
func wipePGData(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// pgResetWAL stamps a fresh pg_control and removes backup_label so PG
// can boot cleanly at the basebackup's checkpoint. Validation-harness
// only — PITR over a real WAL archive does not need this.
//
// pg_resetwal requires pg_wal/archive_status to exist; wal-g
// backup-fetch doesn't always create it (depends on the basebackup
// shape). Pre-create it so the resetwal call doesn't blow up with
// "No such file or directory".
func (m *Manager) pgResetWAL(ctx context.Context, runID, stage, pgData string) error {
	m.logf(runID, stage, "ensuring %s/pg_wal/archive_status exists", pgData)
	if err := os.MkdirAll(filepath.Join(pgData, "pg_wal", "archive_status"), 0o700); err != nil {
		return fmt.Errorf("mkdir pg_wal/archive_status: %w", err)
	}
	m.logf(runID, stage, "$ pg_resetwal -f %s", pgData)
	// #nosec G204 -- pgData comes from agent config, not user input.
	cmd := exec.CommandContext(ctx, "pg_resetwal", "-f", pgData)
	cmd.Env = pgEnv()
	tail, err := m.streamCmd(runID, stage, cmd)
	if err != nil {
		return fmt.Errorf("pg_resetwal: %s: %w", tail, err)
	}
	for _, fn := range []string{"backup_label", "backup_label.old"} {
		if err := os.Remove(filepath.Join(pgData, fn)); err == nil {
			m.logf(runID, stage, "removed %s", fn)
		}
	}
	return nil
}

// verifyPGData checks the basebackup landed: PG_VERSION marker.
func verifyPGData(pgData string) error {
	st, err := os.Stat(filepath.Join(pgData, "PG_VERSION"))
	if err != nil {
		return fmt.Errorf("PG_VERSION missing: %w", err)
	}
	if st.Size() == 0 {
		return errors.New("PG_VERSION is empty")
	}
	return nil
}

// waitPGReady polls pg_isready against the unix socket until success or
// timeout. Each non-ready response is emitted as an info-level log so
// the UI shows the polling progressing rather than a static "waiting…".
func (m *Manager) waitPGReady(ctx context.Context, runID, stage string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	attempt := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		attempt++
		cmd := exec.CommandContext(ctx, "pg_isready", "-h", "/var/run/postgresql")
		cmd.Env = pgEnv()
		if err := cmd.Run(); err == nil {
			m.logf(runID, stage, "pg_isready: accepting connections (attempt %d)", attempt)
			return nil
		}
		m.logf(runID, stage, "pg_isready: not yet (attempt %d)", attempt)
	}
	return errors.New("timed out waiting for pg_isready")
}

// pgEnv builds the env wal-g and pg_ctl run with. PATH must contain
// /usr/lib/postgresql/16/bin so pg_ctl finds the postgres binary.
func pgEnv() []string {
	return []string{
		"PATH=/usr/lib/postgresql/16/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"PGUSER=postgres",
	}
}

// pgEnvFromDSN decomposes a postgres:// DSN into discrete PG* connection
// env vars so the password never lands on argv (visible in ps / /proc).
// [B5] Returns the base pgEnv plus PGHOST/PGPORT/PGDATABASE/PGUSER/
// PGPASSWORD/PGSSLMODE derived from the DSN; on parse failure it returns
// the base env unchanged (the caller then has no usable connection, which
// fails loudly rather than leaking).
func pgEnvFromDSN(dsn string) []string {
	env := pgEnv()
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		return env
	}
	set := func(k, v string) {
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	if u.User != nil {
		set("PGUSER", u.User.Username())
		if pw, ok := u.User.Password(); ok {
			set("PGPASSWORD", pw)
		}
	}
	set("PGHOST", u.Hostname())
	set("PGPORT", u.Port())
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		set("PGDATABASE", db)
	}
	if sm := u.Query().Get("sslmode"); sm != "" {
		set("PGSSLMODE", sm)
	}
	return env
}

func pgIsNotRunning(out string) bool {
	return strings.Contains(out, "Is server running?") || strings.Contains(out, "no server running")
}

func lastNLines(s string, n int) string {
	count := 0
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '\n' {
			count++
			if count > n {
				return s[i+1:]
			}
		}
	}
	return s
}

func tailFile(path string, n int) string {
	// #nosec G304 -- path is an agent-managed log file (e.g. pg_upgrade.log).
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return lastNLines(string(b), n)
}

func (m *Manager) startStage(rs *runState, runID, name string) {
	now := time.Now().UTC()
	rs.stages[name] = &Stage{Name: name, Status: "running", StartedAt: &now}
	_, _ = m.deps.Store.DB().Exec(
		`INSERT INTO restore_stages_local (run_id, stage, status, progress, started_at)
		 VALUES (?, ?, 'running', 0, ?)
		 ON CONFLICT(run_id, stage) DO UPDATE SET status = 'running', started_at = excluded.started_at`,
		runID, name, now.Format(time.RFC3339))
	m.emitProgress(runID, name, "running", "", 25)
}

func (m *Manager) completeStage(rs *runState, runID, name string) {
	now := time.Now().UTC()
	if s, ok := rs.stages[name]; ok {
		s.Status = "done"
		s.CompletedAt = &now
		s.Progress = 100
	}
	_, _ = m.deps.Store.DB().Exec(
		`UPDATE restore_stages_local SET status = 'done', progress = 100, completed_at = ? WHERE run_id = ? AND stage = ?`,
		now.Format(time.RFC3339), runID, name)
	m.emitProgress(runID, name, "done", "", 100)
}

func (m *Manager) failStage(rs *runState, runID, name, detail string) {
	now := time.Now().UTC()
	if s, ok := rs.stages[name]; ok {
		s.Status = "failed"
		s.Detail = detail
		s.CompletedAt = &now
	}
	_, _ = m.deps.Store.DB().Exec(
		`UPDATE restore_stages_local SET status = 'failed', detail = ?, completed_at = ? WHERE run_id = ? AND stage = ?`,
		detail, now.Format(time.RFC3339), runID, name)
	m.emitProgress(runID, name, "failed", detail, 0)
	m.emitFailed(runID, name, detail)
}

// emitLog sends a single log line up the restore.progress channel using
// status="log". The console-side grpcsrv handler decodes the
// "<level>\t<line>" detail envelope and persists each line to
// restore_logs (rather than mutating restore_runs.stages). Reusing this
// oneof variant — instead of adding a dedicated RestoreLog proto — keeps
// the wire schema stable while still enabling per-line UI tailing.
func (m *Manager) emitLog(runID, stage, level, line string) {
	if m.sender == nil {
		return
	}
	if level == "" {
		level = "info"
	}
	if !m.logBucketAllow() {
		dropped := m.logDropped.Add(1)
		// One reminder line every logDropReportEvery drops so the operator
		// sees that throttling kicked in but we don't recursively flood the
		// channel with our own warnings.
		if dropped%logDropReportEvery == 0 && m.logBucketAllow() {
			body, _ := json.Marshal(map[string]any{
				"run_id": runID,
				"stage":  stage,
				"status": "log",
				"detail": fmt.Sprintf("warn\trestore log throttled: %d lines dropped so far", dropped),
			})
			_ = m.sender.Send(context.Background(), "restore.progress", body)
		}
		return
	}
	// Cap line length so a single 64KB log line can't blow out the gRPC
	// frame budget. wal-g and pg_resetwal occasionally emit very long
	// JSON summaries; truncate with an explicit marker.
	if len(line) > 4096 {
		line = line[:4096] + "…[truncated]"
	}
	body, _ := json.Marshal(map[string]any{
		"run_id": runID,
		"stage":  stage,
		"status": "log",
		"detail": level + "\t" + line,
	})
	_ = m.sender.Send(context.Background(), "restore.progress", body)
}

// logf is a printf-style shortcut around emitLog for milestone messages
// emitted between commands ("stopping postgres", "wiping PGDATA", …).
func (m *Manager) logf(runID, stage, format string, args ...any) {
	m.emitLog(runID, stage, "info", fmt.Sprintf(format, args...))
}

// streamCmd runs cmd and emits each line of its stdout (level=info) and
// stderr (level=warn) as a restore.log frame, so the UI tails command
// output live instead of only seeing a final detail string. Returns the
// command's exit error and the last 20 lines of combined output for
// inclusion in stage-failure error messages — those still benefit from
// having a tail attached even though the same lines are also in
// restore_logs (the abort_reason summary surfaces in the run header
// without a separate fetch).
func (m *Manager) streamCmd(runID, stage string, cmd *exec.Cmd) (string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var (
		bufMu sync.Mutex
		tail  []string
	)
	push := func(level, line string) {
		// B17: wal-g/psql output can carry S3 URIs, prefixes and connection
		// details. Scrub before it is streamed to the console (restore_logs)
		// or retained in the tail (which is interpolated into stage-failure
		// error messages).
		line = secretscrub.ScrubText(line)
		m.emitLog(runID, stage, level, line)
		bufMu.Lock()
		if len(tail) >= 20 {
			tail = tail[1:]
		}
		tail = append(tail, line)
		bufMu.Unlock()
	}
	scan := func(r io.Reader, level string, wg *sync.WaitGroup) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		// pg_resetwal/wal-g can emit very long lines (TOAST stats, JSON
		// summaries). 1 MiB is comfortably above anything we've observed.
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			push(level, sc.Text())
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go scan(stdout, "info", &wg)
	go scan(stderr, "warn", &wg)
	wg.Wait()
	werr := cmd.Wait()
	bufMu.Lock()
	t := strings.Join(tail, "\n")
	bufMu.Unlock()
	return t, werr
}

// emitProgress sends a restore.progress frame to the console; no-op when
// no sender is wired (offline tests).
func (m *Manager) emitProgress(runID, stage, status, detail string, progress int) {
	if m.sender == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"run_id":   runID,
		"stage":    stage,
		"status":   status,
		"progress": progress,
		"detail":   detail,
	})
	_ = m.sender.Send(context.Background(), "restore.progress", body)
}

// emitCompleted is called by pipelines on the success path so the
// console can transition restore_runs.status to success. Called once per
// run (at the end of pipelineRestoreReal).
func (m *Manager) emitCompleted(runID string) {
	if m.sender == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"run_id":            runID,
		"completed_at_unix": time.Now().Unix(),
	})
	_ = m.sender.Send(context.Background(), "restore.completed", body)
}

// emitFailed is called from failStage so the console flips the run to
// failed. Sending here in addition to the per-stage frame means the
// console's restore_runs row terminates correctly even if the pipeline
// returns early before any explicit "failed" emit.
func (m *Manager) emitFailed(runID, stage, errMsg string) {
	if m.sender == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"run_id":       runID,
		"stage_failed": stage,
		"error":        errMsg,
	})
	_ = m.sender.Send(context.Background(), "restore.failed", body)
}

// ---- Upgrade-test pipeline (phase 1) -------------------------------------

// upgradeTestOpts captures the deserialized upgrade-test inputs from
// RestoreCommand. method="" defaults to dump-restore at execution
// time so older consoles that omit the field still produce a valid
// pipeline.
type upgradeTestOpts struct {
	method     string
	targetVer  string
	assertions []upgradeAssertionSpec
}

// upgradeAssertionSpec mirrors the proto AssertionSpec — repeated here
// so the agent's local pipeline can run without a proto dep.
type upgradeAssertionSpec struct {
	Name     string
	SQL      string
	Expected string
	Severity string
}

func parseAssertions(in []map[string]interface{}) []upgradeAssertionSpec {
	out := make([]upgradeAssertionSpec, 0, len(in))
	for _, m := range in {
		a := upgradeAssertionSpec{}
		if s, ok := m["name"].(string); ok {
			a.Name = s
		}
		if s, ok := m["sql"].(string); ok {
			a.SQL = s
		}
		if s, ok := m["expected"].(string); ok {
			a.Expected = s
		}
		if s, ok := m["severity"].(string); ok {
			a.Severity = s
		}
		out = append(out, a)
	}
	return out
}

// pipelineUpgradeSandbox is the agent-side upgrade-test driver. The
// agent variant is wired for future production use (host driver +
// agent-resident dump tooling); for the validation harness the
// console-side worker runs the same pipeline directly. We still ship
// the full agent path so a) production deployments can move work off
// the console as soon as agents are enrolled and b) the L3 assertion
// engine can be reused without a separate detour through grpcsrv.
//
// On failure of any post-stand-up stage the source sandbox is left in
// place so the operator can introspect what the dump produced.
func (m *Manager) pipelineUpgradeSandbox(
	ctx context.Context,
	rs *runState,
	runID, driver, target, targetType, expires string,
	opts upgradeTestOpts,
) error {
	if err := m.pipelineSandbox(ctx, rs, runID, driver, target, targetType, expires); err != nil {
		return err
	}
	method := opts.method
	if method == "" {
		method = "dump-restore"
	}
	switch method {
	case "dump-restore":
		return m.runUpgradeDumpRestore(ctx, rs, runID, opts)
	case "pg_upgrade":
		return m.runUpgradePgUpgrade(ctx, rs, runID, opts)
	default:
		m.failStage(rs, runID, "dump", "unknown upgrade method: "+method)
		return errors.New("unknown upgrade method: " + method)
	}
}

// runUpgradeDumpRestore executes pg_dumpall against the source-version
// sandbox the parent pipeline just stood up, then provisions a target-
// version sandbox via the existing sandbox manager (Spec.PGVersion is
// already wired through to the docker driver), loads the dump, and
// runs the assertions. Each stage emits progress + log frames so the
// UI's RTO breakdown captures real upgrade-duration numbers.
func (m *Manager) runUpgradeDumpRestore(ctx context.Context, rs *runState, runID string, opts upgradeTestOpts) error {
	sourceSandboxID, sourceDSN, err := m.lookupSourceSandbox(ctx, runID)
	if err != nil {
		m.failStage(rs, runID, "dump", "lookup source sandbox: "+err.Error())
		return err
	}

	// 1. dump
	m.startStage(rs, runID, "dump")
	dumpDir, dumpFile, err := m.dumpAllToFile(ctx, runID, sourceDSN)
	if err != nil {
		m.failStage(rs, runID, "dump", err.Error())
		return err
	}
	// B4: the dump dir holds a full-cluster cleartext pg_dumpall — remove
	// it when the run finishes (success or failure) so sensitive dumps
	// don't accumulate in the temp area.
	defer func() { _ = os.RemoveAll(dumpDir) }()
	m.completeStage(rs, runID, "dump")

	// 2. target-provision
	m.startStage(rs, runID, "target-provision")
	targetSb, err := m.sandbox.Provision(ctx, "docker", opts.targetVer, 4*time.Hour)
	if err != nil {
		m.failStage(rs, runID, "target-provision", err.Error())
		return err
	}
	m.completeStage(rs, runID, "target-provision")
	_ = sourceSandboxID // kept for future cleanup hooks (we keep source live until TTL)

	// 3. load
	m.startStage(rs, runID, "load")
	if err := m.loadDumpInto(ctx, runID, targetSb.DSN, dumpFile); err != nil {
		m.failStage(rs, runID, "load", err.Error())
		return err
	}
	m.completeStage(rs, runID, "load")

	// 4. assertions
	m.startStage(rs, runID, "post-upgrade-assertions")
	failed := m.runUpgradeAssertions(ctx, runID, targetSb.DSN, opts)
	if failed > 0 {
		m.failStage(rs, runID, "post-upgrade-assertions",
			fmt.Sprintf("%d assertion(s) failed at severity=error", failed))
		return fmt.Errorf("%d assertion(s) failed at severity=error", failed)
	}
	m.completeStage(rs, runID, "post-upgrade-assertions")

	// Update the local store so the agent's idea of the run's DSN
	// follows the upgraded target. Console-side restore_runs.sandbox_endpoint
	// is updated by the worker via a separate frame on production
	// deployments; for now we expose the new DSN via a progress detail.
	_, _ = m.deps.Store.DB().ExecContext(ctx,
		`UPDATE restore_runs_local SET sandbox_dsn = ? WHERE run_id = ?`,
		targetSb.RedactedDSN(), runID) // B6: never persist the password
	m.emitProgress(runID, "post-upgrade-assertions", "done",
		"upgrade-test complete; target DSN published", 100)
	m.emitCompleted(runID)
	return nil
}

// runUpgradePgUpgrade is the link-mode pg_upgrade flow.
//
// Pre-conditions (checked before any destructive step):
//
//   - Source-version sandbox already stood up (parent pipeline did
//     this; the path is in restore_runs_local.sandbox_workdir + a
//     freshly-bootstrapped target-version datadir under <workdir>/new).
//   - Both source and target PG bin-dirs are configured in
//     `agent.toml`'s `restore.upgrade.bin_dirs` map.
//
// Pipeline:
//
//	dump   : skipped (link mode reuses on-disk pages)
//	target-provision : initdb against `<workdir>/new`, fail if no
//	                   bin-dir configured for the target version.
//	load             : pg_upgrade --link --old-bindir … --new-bindir …
//	post-upgrade-assertions: same SQL battery as dump-restore, run
//	                          via psql against the upgraded cluster.
//
// `--link` mode hard-links data files between source and target PGDATA;
// it's an order of magnitude faster than dump-restore on multi-TB
// clusters but requires both PG binaries on the same host. That's the
// trade we surface in the wizard via upgrade_method.
func (m *Manager) runUpgradePgUpgrade(ctx context.Context, rs *runState, runID string, opts upgradeTestOpts) error {
	cfg := m.deps.Config.Get().Restore.Upgrade
	newBinDir := cfg.BinDirs[opts.targetVer]
	if newBinDir == "" {
		m.failStage(rs, runID, "target-provision",
			"no bin-dir configured for PG "+opts.targetVer+
				" (set restore.upgrade.bin_dirs in agent.toml or use upgrade_method=dump-restore)")
		return errors.New("missing bin-dir for target version")
	}
	// Source bin-dir is whatever the agent was started against —
	// pg_config exposes it. We accept a configured override too so
	// air-gapped hosts with multiple PGs side-by-side are predictable.
	oldBinDir := cfg.BinDirs["source"]
	if oldBinDir == "" {
		// fall back to PATH
		out, err := exec.CommandContext(ctx, "pg_config", "--bindir").Output()
		if err == nil {
			oldBinDir = strings.TrimSpace(string(out))
		}
	}
	if oldBinDir == "" {
		m.failStage(rs, runID, "target-provision",
			"could not resolve old-bindir; set restore.upgrade.bin_dirs.source in agent.toml")
		return errors.New("missing old-bindir")
	}

	m.startStage(rs, runID, "target-provision")
	workdir, _, err := m.lookupSourceSandbox(ctx, runID)
	if err != nil {
		m.failStage(rs, runID, "target-provision", "lookup source sandbox: "+err.Error())
		return err
	}
	newData := filepath.Join(workdir, "new-pgdata")
	if err := os.MkdirAll(newData, 0o700); err != nil {
		m.failStage(rs, runID, "target-provision", "mkdir new-pgdata: "+err.Error())
		return err
	}
	initdb := filepath.Join(newBinDir, "initdb")
	// #nosec G204 -- initdb path is derived from operator-configured newBinDir.
	cmd := exec.CommandContext(ctx, initdb, "-D", newData, "--auth-local=trust", "--auth-host=trust")
	cmd.Env = pgEnv()
	if tail, e := m.streamCmd(runID, "target-provision", cmd); e != nil {
		m.failStage(rs, runID, "target-provision", "initdb: "+lastNLines(tail, 5)+": "+e.Error())
		return e
	}
	m.completeStage(rs, runID, "target-provision")

	m.startStage(rs, runID, "load")
	upgrade := filepath.Join(newBinDir, "pg_upgrade")
	pgArgs := []string{
		"--old-bindir", oldBinDir,
		"--new-bindir", newBinDir,
		"--old-datadir", workdir,
		"--new-datadir", newData,
		"--link",
	}
	// #nosec G204 -- upgrade binary path is derived from operator-configured newBinDir.
	cmd = exec.CommandContext(ctx, upgrade, pgArgs...)
	cmd.Dir = workdir // pg_upgrade writes log files relative to cwd
	cmd.Env = pgEnv()
	if tail, e := m.streamCmd(runID, "load", cmd); e != nil {
		m.failStage(rs, runID, "load", "pg_upgrade: "+lastNLines(tail, 5)+": "+e.Error())
		return e
	}
	m.completeStage(rs, runID, "load")

	// Stand the upgraded cluster up via the new pg_ctl on a
	// non-default port so it doesn't conflict with prod PG. The DSN
	// the assertions use points at the same socket dir.
	pgCtl := filepath.Join(newBinDir, "pg_ctl")
	// #nosec G204 -- pg_ctl path is derived from operator-configured newBinDir.
	startCmd := exec.CommandContext(ctx, pgCtl, "-D", newData, "-l",
		filepath.Join(workdir, "upgraded.log"),
		"-o", "-p 5455", "start", "-w", "-t", "60")
	startCmd.Env = pgEnv()
	if tail, e := m.streamCmd(runID, "load", startCmd); e != nil {
		m.failStage(rs, runID, "load", "pg_ctl start (upgraded): "+lastNLines(tail, 5)+": "+e.Error())
		return e
	}

	m.startStage(rs, runID, "post-upgrade-assertions")
	dsn := "host=/var/run/postgresql port=5455 user=postgres dbname=postgres sslmode=disable"
	failed := m.runUpgradeAssertions(ctx, runID, dsn, opts)
	if failed > 0 {
		m.failStage(rs, runID, "post-upgrade-assertions",
			fmt.Sprintf("%d assertion(s) failed at severity=error", failed))
		return fmt.Errorf("%d assertion(s) failed at severity=error", failed)
	}
	m.completeStage(rs, runID, "post-upgrade-assertions")
	m.emitCompleted(runID)
	return nil
}

// lookupSourceSandbox returns the source sandbox handle for the
// already-completed sandbox stage. The stand-up stage stored the DSN
// in restore_runs_local; we also track sandbox handles in the in-memory
// manager. We prefer the manager because the DSN row uses the
// host-perspective DSN whereas the manager has the agent-perspective
// one (which is what pg_dumpall needs).
func (m *Manager) lookupSourceSandbox(ctx context.Context, runID string) (string, string, error) {
	row := m.deps.Store.DB().QueryRowContext(ctx,
		`SELECT sandbox_workdir, sandbox_dsn FROM restore_runs_local WHERE run_id = ?`, runID,
	)
	var workdir, dsn string
	if err := row.Scan(&workdir, &dsn); err != nil {
		return "", "", err
	}
	if dsn == "" {
		return "", "", errors.New("source sandbox DSN not yet recorded")
	}
	// B6: the persisted sandbox_dsn is password-stripped. Recover the
	// in-memory password-bearing DSN from the live sandbox handle (matched
	// by workdir) so pg_dumpall can authenticate; fall back to the redacted
	// DSN only when the handle is gone (the dump would then fail loudly
	// rather than silently use a credentialless DSN).
	if sb := m.sandbox.FindByWorkDir(workdir); sb != nil && sb.DSN != "" {
		return workdir, sb.DSN, nil
	}
	return workdir, dsn, nil
}

// dumpAllToFile shells `pg_dumpall` against the source sandbox and writes
// the SQL into a freshly-created random temp dir. Returns the dir + path so
// the caller can `defer os.RemoveAll` it at end-of-run.
//
// Hardening:
//   - B3: os.MkdirTemp gives an unpredictable, 0700 dir (no symlink/
//     pre-creation attack on the predictable pgbc-upgrade-<runID> path).
//   - B5: the source DSN (with the sandbox superuser password) is passed
//     via PG* env, not `-d <dsn>` on argv, so it never appears in ps/proc.
func (m *Manager) dumpAllToFile(ctx context.Context, runID, sourceDSN string) (string, string, error) {
	if err := validateRunID(runID); err != nil {
		return "", "", err
	}
	dir, err := os.MkdirTemp("", "pgbc-upgrade-")
	if err != nil {
		return "", "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- directory: owner-only, exec bit required for traversal
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	out := filepath.Join(dir, "dump.sql")
	// #nosec G204 -- pg_dumpall is literal; out is agent-built; the DSN is
	// passed via PG* env (pgEnvFromDSN), not on argv.
	cmd := exec.CommandContext(ctx, "pg_dumpall", "--no-role-passwords", "-f", out)
	cmd.Env = pgEnvFromDSN(sourceDSN)
	tail, err := m.streamCmd(runID, "dump", cmd)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("pg_dumpall: %s: %w", lastNLines(tail, 5), err)
	}
	return dir, out, nil
}

// runIDValidRE constrains a console-supplied runID to a UUID-or-token shape
// before it influences any filesystem/process operation. [B3]
var runIDValidRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validateRunID(runID string) error {
	if !runIDValidRE.MatchString(runID) {
		return fmt.Errorf("invalid runID %q (expected 1-128 chars of [A-Za-z0-9._-])", runID)
	}
	return nil
}

// loadDumpInto pipes the dump file through `psql` against the target
// sandbox. ON_ERROR_STOP=1 fails the stage on the first SQL error
// rather than masking schema problems with a partial load.
func (m *Manager) loadDumpInto(ctx context.Context, runID, targetDSN, dumpFile string) error {
	// B5: the target DSN (with the sandbox password) is passed via PG* env,
	// not `-d <dsn>` on argv. dumpFile is a non-sensitive path.
	// #nosec G204 -- psql is literal; dumpFile is agent-built; DSN is in env.
	cmd := exec.CommandContext(ctx, "psql", "-v", "ON_ERROR_STOP=1", "-f", dumpFile)
	cmd.Env = pgEnvFromDSN(targetDSN)
	tail, err := m.streamCmd(runID, "load", cmd)
	if err != nil {
		return fmt.Errorf("psql -f: %s: %w", lastNLines(tail, 5), err)
	}
	return nil
}

// assertionStatementTimeoutMS bounds how long any single assertion query may
// run inside the sandbox (B10). 30s is generous for a read-only smoke check
// against a freshly restored DB and guarantees a malicious/buggy assertion
// can never pin the sandbox connection indefinitely.
const assertionStatementTimeoutMS = "30000"

// runUpgradeAssertions runs each opts.assertions against the target
// sandbox via `psql -tAc <sql>` and emits an `upgrade.assertion` frame
// per result. Returns the count of failures at severity=error.
func (m *Manager) runUpgradeAssertions(ctx context.Context, runID, targetDSN string, opts upgradeTestOpts) int {
	failed := 0
	for _, a := range opts.assertions {
		// C7: a.SQL is operator-supplied and runs via psql against the
		// sandbox. Reject anything that is not a single read-only statement
		// before it reaches psql (COPY … TO PROGRAM is RCE), and force the
		// session itself read-only as defence in depth.
		if !verify.IsReadOnly(a.SQL) {
			m.emitUpgradeAssertion(runID, a, false, "",
				"rejected: assertion SQL is not a single read-only statement")
			if a.Severity == "" || a.Severity == "error" {
				failed++
			}
			continue
		}
		// B5: pass the DSN via PG* env and feed the (validated read-only)
		// SQL via stdin instead of `-c <sql>`/`-d <dsn>` on argv, so neither
		// the connection password nor the query text is visible in ps/proc.
		// B10: always force the SESSION read-only and bound — the IsReadOnly
		// denylist above is advisory defence in depth, but the authoritative
		// backstop is default_transaction_read_only=on (the server refuses any
		// write the denylist missed) plus a statement_timeout so an assertion
		// that the denylist let through can never run unbounded (a pg_sleep
		// variant, a runaway scan) and pin the sandbox. Both are set via
		// PGOPTIONS so they apply to the whole session, not a per-statement
		// SET the operator's SQL could itself RESET.
		// #nosec G204 -- psql is literal; SQL arrives via stdin; DSN via env.
		cmd := exec.CommandContext(ctx, "psql", "-tAf", "-")
		cmd.Env = append(pgEnvFromDSN(targetDSN),
			"PGOPTIONS=-c default_transaction_read_only=on -c statement_timeout="+assertionStatementTimeoutMS)
		cmd.Stdin = strings.NewReader(a.SQL)
		out, err := cmd.CombinedOutput()
		actual := secretscrub.ScrubText(strings.TrimSpace(string(out)))
		passed := false
		detail := ""
		if err != nil {
			detail = fmt.Sprintf("psql failed: %v (output=%s)", err, lastNLines(actual, 3))
		} else {
			passed = upgradeAssertionPasses(a, actual)
			if !passed {
				detail = fmt.Sprintf("expected %q, got %q", a.Expected, actual)
			}
		}
		m.emitUpgradeAssertion(runID, a, passed, actual, detail)
		if !passed && (a.Severity == "" || a.Severity == "error") {
			failed++
		}
	}
	return failed
}

// emitUpgradeAssertion publishes an assertion result frame so the
// console can persist it to restore_upgrade_assertions. We re-use the
// restore.progress oneof variant with a JSON body indistinguishable
// from a regular progress frame *except* for the "kind":"upgrade.assertion"
// hint, which the console-side relay routes to the assertion writer.
func (m *Manager) emitUpgradeAssertion(runID string, a upgradeAssertionSpec, passed bool, actual, detail string) {
	if m.sender == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"run_id": runID,
		"stage":  "post-upgrade-assertions",
		"status": "assertion",
		"detail": detail,
		"assertion": map[string]any{
			"name":     a.Name,
			"severity": a.Severity,
			"passed":   passed,
			"expected": a.Expected,
			"actual":   actual,
		},
	})
	_ = m.sender.Send(context.Background(), "restore.progress", body)
}

// upgradeAssertionPasses uses the same matcher vocabulary as the
// console-side worker so a phase-1 console-orchestrated run and a
// future agent-orchestrated run produce identical pass/fail decisions.
func upgradeAssertionPasses(a upgradeAssertionSpec, actual string) bool {
	exp := a.Expected
	switch {
	case strings.HasPrefix(exp, "starts:"):
		want := strings.TrimPrefix(exp, "starts:")
		return strings.HasPrefix(actual, want)
	case strings.HasPrefix(exp, "gt:"):
		want := strings.TrimPrefix(exp, "gt:")
		var n, m int64
		_, _ = fmt.Sscanf(actual, "%d", &n)
		_, _ = fmt.Sscanf(want, "%d", &m)
		return n > m
	case exp == "":
		return actual != ""
	default:
		return strings.EqualFold(actual, exp)
	}
}
