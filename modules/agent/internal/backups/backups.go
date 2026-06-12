// SPDX-License-Identifier: AGPL-3.0-or-later
// Package backups wraps WAL-G: it owns the cron scheduler, the
// `wal-g backup-push` exec wrapper, the progress streaming, and the
// pre-checks required before any backup starts. It also handles the
// archive_command wrapper script that PG calls per WAL segment.
package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"golang.org/x/sys/unix"

	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/runtime"
)

// Sender is the small surface the backups manager needs from the
// controlplane to push BackupCompleted frames. Kept narrow to keep tests
// trivial and avoid an import cycle inside the agent (same shape as
// discovery.Sender).
type Sender interface {
	Send(ctx context.Context, kind string, payload []byte) error
}

// Manager runs the agent-side backup pipeline.
type Manager struct {
	deps   *runtime.Deps
	cron   *cron.Cron
	sender Sender
	mu     sync.Mutex
	policy Policy
	// runCtx is the long-lived agent Run context, captured in Run(). Cron
	// closures bind to it — NOT to the per-connection context that
	// HandlePolicy is dispatched with — because that per-connection context
	// is cancelled on every control-plane reconnect by design. Binding cron
	// jobs to it made every scheduled backup installed by a runtime
	// policy-apply fail with context.Canceled after the first reconnect (#12).
	runCtx context.Context
	// localLock is the per-cluster soft lock; only one backup at a time.
	localLock chan struct{}
}

// Policy is the locally-cached version of what the console pushed.
type Policy struct {
	FullSchedule  string            `json:"full_schedule"`
	DeltaSchedule string            `json:"delta_schedule"`
	WalgEnv       map[string]string `json:"walg_env"`
	WalgFile      string            `json:"walg_file"`
}

// New returns a Manager. It does not start anything until Run() is called.
func New(d *runtime.Deps) *Manager {
	return &Manager{
		deps: d,
		// Standard 5-field cron, matching the parser the backend validates
		// policies with (handlers/policies + backups/scheduler). WithSeconds()
		// would require 6 fields and reject every console-pushed schedule.
		cron:      cron.New(),
		localLock: make(chan struct{}, 1),
	}
}

// SetSender wires the controlplane sender used to push BackupCompleted
// frames carrying the real wal-g backup name + archive metadata. Optional:
// if nil, runs still succeed locally and the console falls back to its
// ack-time proxies.
func (m *Manager) SetSender(s Sender) {
	m.mu.Lock()
	m.sender = s
	m.mu.Unlock()
}

// Run is the long-lived loop. It seeds the cron from the persisted policy
// and reschedules whenever the console pushes a new one.
func (m *Manager) Run(ctx context.Context) error {
	logger := m.deps.Logger.With("component", "backups")
	// Capture the long-lived context before loading the policy or accepting
	// any policy-apply dispatch, so reschedule() can bind cron jobs to it.
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	if err := m.loadPolicy(ctx); err != nil {
		logger.Warn("no policy loaded yet", "err", err)
	}
	m.cron.Start()
	defer m.cron.Stop()
	if err := m.installArchiveWrapper(); err != nil {
		logger.Warn("archive wrapper install failed", "err", err)
	}
	<-ctx.Done()
	return ctx.Err()
}

// HandleCommand handles `BackupCommand`. The `kind` discriminator is set
// upstream by the controlplane dispatcher.
func (m *Manager) HandleCommand(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID   string            `json:"run_id"`
		Type    string            `json:"type"`
		WalgEnv map[string]string `json:"walg_env"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	if body.RunID == "" {
		body.RunID = uuid.NewString()
	}
	// Merge the agent's cached policy env underneath whatever the command
	// shipped explicitly. Manual UI-triggered backups arrive with no env
	// (the backend worker only forwards `run_id`), so without this merge
	// wal-g would run with PATH only and silently fall back to walg.json
	// on disk for compression / encryption / concurrency knobs — defeating
	// the operator's intent set via the policy. Scheduled (cron) runs
	// already pass `p.WalgEnv` directly; this brings manual runs in line.
	env := m.policyEnvOverlay(body.WalgEnv)
	return m.runBackup(ctx, body.RunID, body.Type, env)
}

// policyEnvOverlay returns the merged env: cached policy WalgEnv as the
// base, the per-call extras winning on conflict.
func (m *Manager) policyEnvOverlay(extra map[string]string) map[string]string {
	m.mu.Lock()
	base := m.policy.WalgEnv
	m.mu.Unlock()
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// HandleDelete is the registered handler for `delete-backup` commands. It
// validates the expected backup name + size before invoking `wal-g delete`.
func (m *Manager) HandleDelete(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID             string `json:"run_id"`
		WalgBackupName    string `json:"walg_backup_name"`
		ExpectedSizeBytes int64  `json:"expected_size_bytes"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	if body.WalgBackupName == "" {
		return errors.New("walg_backup_name required")
	}
	// Safety check: refuse if the recorded size diverges by more than 1%.
	row := m.deps.Store.DB().QueryRowContext(ctx,
		`SELECT COALESCE(size_bytes, 0) FROM backup_runs_local WHERE walg_backup_name = ?`,
		body.WalgBackupName,
	)
	var localSize int64
	if err := row.Scan(&localSize); err == nil && body.ExpectedSizeBytes > 0 {
		ratio := float64(localSize) / float64(body.ExpectedSizeBytes)
		if ratio < 0.99 || ratio > 1.01 {
			return fmt.Errorf("size mismatch: local=%d expected=%d (>1%% drift)", localSize, body.ExpectedSizeBytes)
		}
	}
	return runWalg(ctx, m.deps, []string{"delete", "--target", body.WalgBackupName, "--confirm"}, nil)
}

// HandlePolicy persists a `policy-apply` command and reschedules the cron.
func (m *Manager) HandlePolicy(ctx context.Context, cmd controlplane.Command) error {
	var p Policy
	if err := json.Unmarshal(cmd.Payload, &p); err != nil {
		return err
	}
	// Capture the previous policy's wal-g keys so we can compute the diff
	// against the new push and drop keys the console no longer wants
	// (e.g. WALG_LIBSODIUM_KEY when the operator unticks encryption).
	// Without this the agent's view would only ever grow — stale keys
	// would linger in walg.json and os.Environ() across rotations.
	m.mu.Lock()
	previousEnv := m.policy.WalgEnv
	m.policy = p
	m.mu.Unlock()
	removeKeys := diffRemoved(previousEnv, p.WalgEnv)
	body, _ := json.Marshal(p)
	if err := m.deps.Store.SetState(ctx, "backup_policy", string(body)); err != nil {
		return err
	}
	// Diagnostic line so an operator tailing the agent log can confirm
	// the policy push arrived and which wal-g knobs were carried.
	m.deps.Logger.Info("policy applied",
		"full_schedule", p.FullSchedule,
		"delta_schedule", p.DeltaSchedule,
		"walg_env_keys", len(p.WalgEnv),
		"walg_compression", p.WalgEnv["WALG_COMPRESSION_METHOD"],
		"walg_env_dropped", len(removeKeys))
	applyWalgEnv(p.WalgEnv)
	for _, k := range removeKeys {
		_ = os.Unsetenv(k)
	}
	// walg.json strategy depends on which side owns the file:
	//
	//   • If the push carries WalgFile (non-empty), the cluster is
	//     console-managed: the bytes are authoritative and we overwrite
	//     verbatim. The console has already rendered storage creds,
	//     prefix, encryption keys, and policy knobs into it.
	//   • Otherwise we keep today's behavior: merge the policy's WALG_*
	//     keys into whatever the operator put on disk, preserving every
	//     non-WALG key.
	//
	// Failures degrade to env-only propagation in both modes — wal-g
	// still picks up the values from os.Environ() via applyWalgEnv
	// above. The fallback keeps backups running while the operator
	// fixes whatever blocked the on-disk write.
	if cfgPath := m.deps.Config.Get().WalG.ConfigFile; cfgPath != "" {
		switch {
		case p.WalgFile != "":
			if err := writeWalgJSON(cfgPath, []byte(p.WalgFile)); err != nil {
				m.deps.Logger.Warn("walg.json overwrite failed; falling back to env-only override",
					"path", cfgPath, "err", err)
			} else {
				m.deps.Logger.Info("walg.json overwritten (console-managed)",
					"path", cfgPath, "bytes", len(p.WalgFile))
			}
		case len(p.WalgEnv) > 0 || len(removeKeys) > 0:
			if err := mergeWalgJSON(cfgPath, p.WalgEnv, removeKeys); err != nil {
				m.deps.Logger.Warn("walg.json merge failed; falling back to env-only override",
					"path", cfgPath, "err", err)
			} else {
				m.deps.Logger.Info("walg.json updated",
					"path", cfgPath, "keys", len(p.WalgEnv), "removed", len(removeKeys))
			}
		}
	}
	return m.reschedule(ctx, p)
}

// diffRemoved returns the WALG_* keys present in `previous` but not in
// `current`. Non-WALG keys are ignored — we don't touch them either way.
func diffRemoved(previous, current map[string]string) []string {
	if len(previous) == 0 {
		return nil
	}
	var out []string
	for k := range previous {
		if !strings.HasPrefix(k, "WALG_") {
			continue
		}
		if _, kept := current[k]; !kept {
			out = append(out, k)
		}
	}
	return out
}

// mergeWalgJSON reads walg.json, overlays the given WALG_* keys,
// removes any keys named in `remove`, and writes the result back.
// Non-WALG keys (creds, PG dsn, …) and any other operator-set keys are
// preserved verbatim — we only touch keys the policy is authoritative
// for, named in `overlay` or `remove`.
//
// Write strategy: in-place rewrite via O_WRONLY|O_TRUNC. We deliberately
// don't use the tempfile + rename pattern because walg.json is typically
// a bind-mount target in containerised deployments (and explicitly so in
// the validation harness), where rename(2) fails with EBUSY against the
// mount point. The in-place rewrite is non-atomic in theory — there's a
// brief window between truncate and write where a reader would see an
// empty file — but in practice wal-g reads the file once per invocation
// (seconds-to-minutes apart from policy.apply), the file is well under
// 4 KiB (write(2) is atomic up to PIPE_BUF), and we hold no lock against
// concurrent readers anyway. For this workload the simpler write wins.
func mergeWalgJSON(path string, overlay map[string]string, remove []string) error {
	if len(overlay) == 0 && len(remove) == 0 {
		return nil
	}
	// #nosec G304 -- path comes from the agent's own config.
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	existing := map[string]any{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &existing); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
	}
	changed := false
	for _, k := range remove {
		if !strings.HasPrefix(k, "WALG_") {
			continue
		}
		if _, ok := existing[k]; ok {
			delete(existing, k)
			changed = true
		}
	}
	for k, v := range overlay {
		if !strings.HasPrefix(k, "WALG_") {
			continue
		}
		if cur, ok := existing[k].(string); !ok || cur != v {
			existing[k] = v
			changed = true
		}
	}
	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	out = append(out, '\n')
	// B11: atomic tempfile+rename (0600), same bind-mount EBUSY/EXDEV
	// fallback as writeWalgJSON, so a reader never sees a torn merge.
	return writeWalgJSON(path, out)
}

// writeWalgJSON replaces the file at path with body verbatim. Used for
// console-managed clusters where the console renders the whole file
// (storage creds, prefix, encryption, policy knobs) and the agent acts
// as a dumb recipient.
//
// B11: the write is atomic (tempfile in the same dir + rename) so a reader
// can never observe an empty/partial creds file mid-rotation. On a
// bind-mounted path rename(2) returns EBUSY/EXDEV; only then do we fall
// back to the in-place O_TRUNC rewrite (the smallest possible torn-read
// window) rather than failing the dispatch.
func writeWalgJSON(path string, body []byte) error {
	if err := atomicWriteSecretFile(path, body); err != nil {
		if isCrossDeviceOrBusy(err) {
			return inPlaceWriteSecretFile(path, body)
		}
		return err
	}
	return nil
}

// secretFileMode is the unconditional mode for walg.json (it carries S3
// secret keys + the libsodium encryption key). Never preserve a looser
// mode an earlier bug or operator left behind (SEC-5).
const secretFileMode = os.FileMode(0o600)

// atomicWriteSecretFile writes body to a 0600 tempfile in path's directory,
// fsyncs it, then renames it over path and fsyncs the directory so the swap
// survives a crash. Returns a *os.LinkError/*os.PathError on rename failure
// (the caller inspects it for EBUSY/EXDEV).
func atomicWriteSecretFile(path string, body []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".walg-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpName) }
	if err := tmp.Chmod(secretFileMode); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp: %w", err)
	}
	if _, err := tmp.Write(body); err != nil {
		cleanup()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err // surfaced verbatim so isCrossDeviceOrBusy can inspect it
	}
	// Best-effort directory fsync so the rename is durable.
	if d, derr := os.Open(dir); derr == nil { // #nosec G304 -- dir is the agent-managed parent of the file just renamed, opened only to fsync
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// inPlaceWriteSecretFile is the bind-mount fallback: O_TRUNC rewrite with
// O_NOFOLLOW so a planted symlink can't redirect the secret write.
func inPlaceWriteSecretFile(path string, body []byte) error {
	// #nosec G304 -- path comes from the agent's own config.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|os.O_CREATE|syscall.O_NOFOLLOW, secretFileMode)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if err := f.Chmod(secretFileMode); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fsync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}

// isCrossDeviceOrBusy reports whether err is the EXDEV/EBUSY that rename(2)
// returns when the target is a bind mount (so atomic rename is impossible).
func isCrossDeviceOrBusy(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EBUSY)
}

func (m *Manager) loadPolicy(ctx context.Context) error {
	body, err := m.deps.Store.GetState(ctx, "backup_policy")
	if err != nil {
		return err
	}
	var p Policy
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		return err
	}
	m.mu.Lock()
	m.policy = p
	m.mu.Unlock()
	applyWalgEnv(p.WalgEnv)
	return m.reschedule(ctx, p)
}

// applyWalgEnv exports the policy's wal-g knobs into the agent's process
// environment. Two effects:
//
//  1. runWalg's mergedEnv only ships {PATH} + per-call extras, so without
//     also being in the process env wal-g subprocesses wouldn't pick the
//     value up from anywhere except the policy push itself (which they do
//     today). The Setenv keeps the agent's "live" env consistent with the
//     pushed policy so other code paths that exec wal-g (e.g. wrappers)
//     stay in sync.
//
//  2. configadvisor.captureCurrentConfig builds its snapshot from
//     walg.json + os.Environ(), so the next snapshot push will report the
//     pushed value and the console's "WAL-G configuration" panel will
//     reflect it without waiting for the operator to edit walg.json.
//
// Restart-durable: loadPolicy replays the persisted policy through this
// helper at boot, so the export survives agent restarts.
func applyWalgEnv(env map[string]string) {
	for k, v := range env {
		// Defensive: only export keys wal-g actually consumes. Anything
		// else (control fields the agent invents internally) would just
		// pollute the snapshot.
		if !strings.HasPrefix(k, "WALG_") {
			continue
		}
		// SEC-6: never export secret-bearing keys (libsodium/PGP encryption
		// keys, S3 secret) into the agent's own long-lived environ, where
		// they would be visible in /proc/<pid>/environ and inherited by any
		// child spawned with os.Environ(). wal-g reads these from the 0600
		// walg.json config file, not from the agent environ (envBaseline()
		// exports only PATH), so dropping them here changes nothing for
		// wal-g while removing the disclosure surface.
		if isSecretEnvKey(k) {
			continue
		}
		_ = os.Setenv(k, v)
	}
}

// isSecretEnvKey reports whether an env var name carries key material we must
// keep out of the process environment.
func isSecretEnvKey(k string) bool {
	u := strings.ToUpper(k)
	for _, suf := range []string{"_KEY", "SECRET", "PASSWORD", "PASSPHRASE", "TOKEN", "_SK"} {
		if strings.Contains(u, suf) {
			return true
		}
	}
	return false
}

// reschedule rebuilds the cron jobs from policy p. The cron closures bind to
// the long-lived Run context (m.runCtx), never to the caller's ctx: a
// policy-apply is dispatched with the per-connection context, which is
// cancelled on the next control-plane reconnect — so closures capturing it
// would make every subsequent scheduled backup fail with context.Canceled
// until the agent restarts (#12). The ctx parameter is intentionally unused.
func (m *Manager) reschedule(_ context.Context, p Policy) error {
	m.mu.Lock()
	runCtx := m.runCtx
	m.mu.Unlock()
	if runCtx == nil {
		// Defensive: reschedule is only reachable after Run() set runCtx, but
		// fall back to a non-cancellable context rather than nil.
		runCtx = context.Background()
	}
	// Wipe old jobs.
	for _, e := range m.cron.Entries() {
		m.cron.Remove(e.ID)
	}
	if p.FullSchedule != "" {
		if _, err := m.cron.AddFunc(p.FullSchedule, func() {
			_ = m.runBackup(runCtx, uuid.NewString(), "full", p.WalgEnv)
		}); err != nil {
			return err
		}
	}
	if p.DeltaSchedule != "" {
		if _, err := m.cron.AddFunc(p.DeltaSchedule, func() {
			_ = m.runBackup(runCtx, uuid.NewString(), "delta", p.WalgEnv)
		}); err != nil {
			return err
		}
	}
	return nil
}

// runBackup is the per-run pipeline: pre-checks → exec wal-g → metadata
// capture → ack. Per-cluster lock prevents concurrent runs.
func (m *Manager) runBackup(ctx context.Context, runID, kind string, env map[string]string) error {
	logger := m.deps.Logger.With("component", "backups", "run_id", runID, "type", kind)
	select {
	case m.localLock <- struct{}{}:
		defer func() { <-m.localLock }()
	default:
		return errors.New("another backup already running")
	}
	if err := m.preChecks(); err != nil {
		_ = m.markFailed(ctx, runID, kind, err.Error())
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := m.deps.Store.DB().ExecContext(ctx,
		`INSERT INTO backup_runs_local (run_id, type, status, started_at) VALUES (?, ?, 'running', ?)`,
		runID, kind, now,
	); err != nil {
		return err
	}
	m.deps.Metrics.BackupRunning.WithLabelValues(kind).Set(1)
	defer m.deps.Metrics.BackupRunning.WithLabelValues(kind).Set(0)

	cfg := m.deps.Config.Get()
	args := []string{"backup-push"}
	if cfg.WalG.ConfigFile != "" {
		args = append(args, "--config", cfg.WalG.ConfigFile)
	}
	// kind discriminates how wal-g's delta machinery is invoked. Without
	// these flags wal-g looks at WALG_DELTA_MAX_STEPS in walg.json and
	// auto-deltas off the latest base when one exists — turning every
	// "Trigger full backup" click into a delta from a fresh cluster's
	// perspective. Forcing the kind explicitly per command makes the
	// console's intent the source of truth.
	switch kind {
	case "full":
		args = append(args, "--full")
	case "delta":
		args = append(args, "--delta-from-name", "LATEST")
	}
	// PGDATA precedence: explicit env from the command → cfg.Postgres.DataDir
	// → the data_directory the discovery loop read from pg_settings →
	// legacy SocketDir (kept for back-compat) → docker-postgres default.
	pgData := ""
	if env != nil {
		pgData = env["PGDATA"]
	}
	if pgData == "" {
		pgData = cfg.Postgres.DataDir
	}
	if pgData == "" {
		pgData = m.discoveredDataDir(ctx)
	}
	if pgData == "" {
		pgData = cfg.Postgres.SocketDir
	}
	if pgData == "" {
		pgData = "/var/lib/postgresql/data/pgdata"
	}
	args = append(args, pgData)
	logFile := filepath.Join(cfg.WalG.LogDir, runID+".log")
	if err := os.MkdirAll(cfg.WalG.LogDir, 0o750); err == nil {
		_ = os.WriteFile(logFile, []byte("wal-g run "+runID+"\n"), 0o600)
	}
	start := time.Now()
	// Capture the real wal-g backup label from the push output ("Wrote
	// backup with name base_…"). It feeds the BackupCompleted frame so the
	// console stores the authoritative name instead of synthesizing a
	// placeholder — verification's backup-fetch needs the real label.
	var walgName atomic.Value
	tapName := func(line string) {
		if mm := walgWroteBackupRE.FindStringSubmatch(line); mm != nil {
			walgName.Store(mm[1])
		}
	}
	if err := runWalgTap(ctx, m.deps, args, env, tapName); err != nil {
		// Retry once after 60s, as required by the epic.
		logger.Warn("first backup attempt failed; retry once in 60s", "err", err)
		// B1: persist the first-attempt error NOW, before the 60s sleep. The
		// old code only recorded the *second* failure, so for a full minute
		// (and forever, if the retry succeeded) the run looked like a healthy
		// 'running' with no trace that the first attempt blew up. Record an
		// intermediate 'retrying' state carrying the first error so an
		// operator watching the run sees what happened in real time; a
		// successful retry overwrites it with 'success', a second failure with
		// the final 'failed' error below.
		if _, derr := m.deps.Store.DB().ExecContext(ctx,
			`UPDATE backup_runs_local SET status = 'retrying', error = ? WHERE run_id = ?`,
			"first attempt failed: "+err.Error(), runID,
		); derr != nil {
			logger.Warn("persist first-attempt error failed", "err", derr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(60 * time.Second):
		}
		if err := runWalgTap(ctx, m.deps, args, env, tapName); err != nil {
			_ = m.markFailed(ctx, runID, kind, err.Error())
			m.deps.Metrics.BackupCompleted.WithLabelValues(kind, "failed").Inc()
			return err
		}
	}
	dur := time.Since(start)
	m.deps.Metrics.BackupDuration.WithLabelValues(kind).Observe(dur.Seconds())
	m.deps.Metrics.BackupCompleted.WithLabelValues(kind, "success").Inc()
	if err := m.markSuccess(ctx, runID, kind, dur); err != nil {
		return err
	}
	// Push the BackupCompleted frame BEFORE returning: for console-driven
	// runs HandleCommand's ack is sent after this returns, so the frame is
	// guaranteed to reach the console first and the run row carries real
	// metadata by the time the backup worker sees the ack. Non-fatal: the
	// console's ack path still marks the run success without it.
	name, _ := walgName.Load().(string)
	m.reportCompleted(ctx, runID, name, env, start, start.Add(dur))
	return nil
}

// walgWroteBackupRE matches wal-g backup-push's success line, e.g.
// `INFO: 2026/06/11 22:10:25.6 Wrote backup with name base_00000001…`.
var walgWroteBackupRE = regexp.MustCompile(`Wrote backup with name (base_\S+)`)

// walgBackupDetail is the subset of `wal-g backup-list --detail --json`
// output the completion report uses. LSNs are raw uint64; sizes may be
// absent on older wal-g versions and stay 0.
type walgBackupDetail struct {
	BackupName       string `json:"backup_name"`
	PgVersion        int    `json:"pg_version"`
	StartLsn         uint64 `json:"start_lsn"`
	FinishLsn        uint64 `json:"finish_lsn"`
	UncompressedSize int64  `json:"uncompressed_size"`
	CompressedSize   int64  `json:"compressed_size"`
}

// reportCompleted sends the BackupCompleted frame for a successful run:
// the real wal-g backup name captured from the push output, enriched with
// LSNs / archive size / PG version from `backup-list --detail --json`.
// Best-effort end to end — a missing sender, an uncaptured name, or a
// failed listing degrades gracefully (the console keeps its ack-time
// proxies) and never fails the backup itself.
func (m *Manager) reportCompleted(ctx context.Context, runID, walgName string, env map[string]string, started, completed time.Time) {
	m.mu.Lock()
	sender := m.sender
	m.mu.Unlock()
	if sender == nil {
		return
	}
	logger := m.deps.Logger.With("component", "backups", "run_id", runID)
	if walgName == "" {
		logger.Warn("backup name not captured from wal-g output; skipping BackupCompleted frame")
		return
	}
	var detail walgBackupDetail
	cfg := m.deps.Config.Get()
	listArgs := []string{"backup-list", "--detail", "--json"}
	if cfg.WalG.ConfigFile != "" {
		listArgs = append(listArgs, "--config", cfg.WalG.ConfigFile)
	}
	if out, err := runWalgOut(ctx, m.deps, listArgs, env); err != nil {
		logger.Warn("backup-list for completion metadata failed; reporting name only", "err", err)
	} else {
		var entries []walgBackupDetail
		if jerr := json.Unmarshal(out, &entries); jerr != nil {
			logger.Warn("backup-list JSON parse failed; reporting name only", "err", jerr)
		} else {
			for _, e := range entries {
				if e.BackupName == walgName {
					detail = e
					break
				}
			}
		}
	}
	size := detail.CompressedSize
	if size == 0 {
		size = detail.UncompressedSize
	}
	body, err := json.Marshal(map[string]any{
		"run_id":            runID,
		"walg_backup_name":  walgName,
		"lsn_start":         fmtWalgLSN(detail.StartLsn),
		"lsn_end":           fmtWalgLSN(detail.FinishLsn),
		"size_bytes":        size,
		"pg_version":        fmtWalgPgVersion(detail.PgVersion),
		"started_at_unix":   started.Unix(),
		"completed_at_unix": completed.Unix(),
	})
	if err != nil {
		return
	}
	if err := sender.Send(ctx, "backup.completed", body); err != nil {
		logger.Warn("send backup.completed skipped", "err", err)
		return
	}
	logger.Info("reported backup completion", "walg_backup_name", walgName)
}

// fmtWalgLSN renders a sentinel LSN (uint64) in PG's X/X text form; 0
// (unknown) renders empty so the console's COALESCE keeps its own probe.
func fmtWalgLSN(v uint64) string {
	if v == 0 {
		return ""
	}
	return fmt.Sprintf("%X/%X", v>>32, v&0xFFFFFFFF)
}

// fmtWalgPgVersion renders the sentinel's server_version_num (e.g. 150004
// → "15.4"); pre-10 or unknown values render empty.
func fmtWalgPgVersion(v int) string {
	if v < 100000 {
		return ""
	}
	return fmt.Sprintf("%d.%d", v/10000, v%10000)
}

func (m *Manager) preChecks() error {
	cfg := m.deps.Config.Get()
	// Disk-free pre-flight: estimate the basebackup's scratch footprint as
	// (PGDATA size × multiplier) and require at least that much free on the
	// temp path. Previously a no-op that returned nil — a false safety
	// promise that let a backup start with a full disk and fail mid-stream.
	tempPath := cfg.Storage.DiskTempPath
	if tempPath == "" {
		tempPath = os.TempDir()
	}
	mult := cfg.Storage.BackupSpaceMultiplier
	if mult <= 0 {
		mult = 1.2
	}
	dataSize, err := dirSize(cfg.Postgres.DataDir)
	if err != nil {
		// Can't size PGDATA (permissions / path) — don't fabricate safety,
		// but don't block the backup on a sizing failure either; log-only.
		m.deps.Logger.Warn("disk pre-check: could not size data dir", "path", cfg.Postgres.DataDir, "err", err)
		dataSize = 0
	}
	required := uint64(float64(dataSize) * mult)
	return checkDiskFree(tempPath, required)
}

// discoveredDataDir returns pg_settings.data_directory from the latest
// discovery cache, or "" when discovery hasn't run / the observer role
// can't see the (superuser-visibility) setting.
func (m *Manager) discoveredDataDir(ctx context.Context) string {
	var payload string
	if err := m.deps.Store.DB().QueryRowContext(ctx,
		`SELECT payload FROM discovery_cache WHERE id = 1`,
	).Scan(&payload); err != nil {
		return ""
	}
	var report struct {
		Settings map[string]string `json:"pg_settings"`
	}
	if err := json.Unmarshal([]byte(payload), &report); err != nil {
		return ""
	}
	return report.Settings["data_directory"]
}

func (m *Manager) markFailed(ctx context.Context, runID, kind, errMsg string) error {
	_, err := m.deps.Store.DB().ExecContext(ctx,
		`UPDATE backup_runs_local SET status = 'failed', completed_at = ?, error = ? WHERE run_id = ?`,
		time.Now().UTC().Format(time.RFC3339), errMsg, runID,
	)
	_ = kind
	return err
}

func (m *Manager) markSuccess(ctx context.Context, runID, kind string, d time.Duration) error {
	_, err := m.deps.Store.DB().ExecContext(ctx,
		`UPDATE backup_runs_local SET status = 'success', completed_at = ? WHERE run_id = ?`,
		time.Now().UTC().Format(time.RFC3339), runID,
	)
	_ = kind
	_ = d
	return err
}

// installArchiveWrapper writes the shell script PG calls as `archive_command`.
// It accepts %p as $1 and forwards to wal-g with retries.
func (m *Manager) installArchiveWrapper() error {
	cfg := m.deps.Config.Get()
	if cfg.WalG.WrapperDir == "" {
		return nil
	}
	if err := os.MkdirAll(cfg.WalG.WrapperDir, 0o750); err != nil {
		return err
	}
	body := strings.Join([]string{
		"#!/bin/sh",
		"set -eu",
		"WALG_BIN=\"" + cfg.WalG.BinaryPath + "\"",
		"FILE=\"$1\"",
		"# Retry once on transient failure.",
		"if ! \"$WALG_BIN\" wal-push \"$FILE\"; then",
		"  sleep 5",
		"  exec \"$WALG_BIN\" wal-push \"$FILE\"",
		"fi",
		"",
	}, "\n")
	wrapper := filepath.Join(cfg.WalG.WrapperDir, "archive-wrapper.sh")
	// #nosec G306 -- archive-wrapper.sh must be executable; PG calls it as
	// archive_command, so 0750 lets the postgres user run it without giving
	// the world read.
	if err := os.WriteFile(wrapper, []byte(body), 0o750); err != nil {
		return err
	}
	return nil
}

// checkDiskFree fails when the filesystem backing path has fewer than
// requiredBytes available. requiredBytes==0 means "size unknown" — we then
// only assert the path is statfs-able (a basic sanity check) rather than
// pass silently.
func checkDiskFree(path string, requiredBytes uint64) error {
	// The temp path may not exist yet (wal-g streams straight to S3 and only
	// creates scratch on demand). statfs reports the *filesystem's* free
	// space, which is identical for any existing ancestor — so walk up to
	// the nearest existing directory rather than failing on ENOENT.
	target := nearestExisting(path)
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return fmt.Errorf("statfs %q: %w", target, err)
	}
	if st.Bsize <= 0 {
		return fmt.Errorf("statfs %q: implausible block size %d", target, st.Bsize)
	}
	avail := st.Bavail * uint64(st.Bsize)
	if requiredBytes > 0 && avail < requiredBytes {
		return fmt.Errorf("insufficient free space on %q: have %d bytes, need ~%d", target, avail, requiredBytes)
	}
	return nil
}

// nearestExisting returns path if it exists, else its closest existing
// ancestor, falling back to "/" .
func nearestExisting(path string) string {
	if path == "" {
		return "/"
	}
	p := filepath.Clean(path)
	for p != "/" && p != "." {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		p = filepath.Dir(p)
	}
	return "/"
}

// dirSize returns the total size of all regular files under root.
//
// [B12] Uses filepath.WalkDir rather than filepath.Walk: Walk lstat()s every
// entry up front (a stat storm on a PGDATA tree that can hold millions of
// files), whereas WalkDir reads directory entries in bulk and only stats the
// regular files whose size we actually need.
func dirSize(root string) (int64, error) {
	if root == "" {
		return 0, fmt.Errorf("empty path")
	}
	var total int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
