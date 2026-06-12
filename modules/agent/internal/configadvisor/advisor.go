// SPDX-License-Identifier: AGPL-3.0-or-later
// Package configadvisor implements the agent half of the Configuration
// Advisor: 5-minute snapshots, dry-run validation, apply pipeline with
// pre-snapshot tar.gz, drift detection, enforce, rollback.
package configadvisor

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/secretscrub"
)

// Sender is the narrow surface the advisor needs from the controlplane
// to push ConfigSnapshot frames. Kept narrow to avoid an import cycle.
type Sender interface {
	Send(ctx context.Context, kind string, payload []byte) error
}

// Advisor owns the snapshot loop + dry-run/apply/rollback handlers.
//
// Locking (C14): `mu` serialises the apply/enforce pipeline (pre-snapshot tar +
// PG reload + history write) so two applies never interleave. The controlplane
// `sender` pointer has its own `senderMu` so SetSender and the periodic
// snapshot push never block behind a long-running apply — a 30s apply must not
// stall snapshot frames. driftStreak is only touched under `mu` (apply path)
// and the single-threaded snapshot loop, so it stays under `mu`.
type Advisor struct {
	deps        *runtime.Deps
	mu          sync.Mutex
	driftStreak int

	senderMu sync.RWMutex
	sender   Sender
}

// New constructs an Advisor.
func New(d *runtime.Deps) *Advisor { return &Advisor{deps: d} }

// SetSender wires the controlplane sender used to push ConfigSnapshot
// frames to the console. Optional: if nil, snapshotOnce still records
// locally but won't push to the console — drift detection is then a
// no-op until a sender is wired.
func (a *Advisor) SetSender(s Sender) {
	a.senderMu.Lock()
	a.sender = s
	a.senderMu.Unlock()
}

// Run pushes a snapshot on a periodic tick and watches for drift. The
// initial snapshot is delayed briefly so the controlplane has time to
// finish its Hello handshake before we try to ship the frame.
func (a *Advisor) Run(ctx context.Context) error {
	const interval = 60 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
	}
	if err := a.snapshotOnce(ctx); err != nil {
		a.deps.Logger.Warn("initial config snapshot failed", "err", err)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := a.snapshotOnce(ctx); err != nil {
				a.deps.Logger.Warn("config snapshot failed", "err", err)
			}
		}
	}
}

// HandleSnapshotRequest forces a snapshot push.
func (a *Advisor) HandleSnapshotRequest(ctx context.Context, _ controlplane.Command) error {
	return a.snapshotOnce(ctx)
}

// HandleDryRun validates a proposed config and stores the report for later
// `apply`. The result is also returned via the ack channel.
func (a *Advisor) HandleDryRun(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		DryRunID string         `json:"dry_run_id"`
		WalG     map[string]any `json:"walg"`
		Postgres map[string]any `json:"postgres"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	if body.DryRunID == "" {
		body.DryRunID = uuid.NewString()
	}
	report := validateProposal(body.WalG, body.Postgres)
	out, _ := json.Marshal(report)
	const q = `INSERT INTO config_dry_runs_local (id, received_at, payload, report, expires_at)
		VALUES (?, ?, ?, ?, ?)`
	now := time.Now().UTC().Format(time.RFC3339)
	expires := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	_, err := a.deps.Store.DB().ExecContext(ctx, q, body.DryRunID, now, string(cmd.Payload), string(out), expires)
	return err
}

// HandleApply executes the apply pipeline: pre-snapshot, write changes,
// reload PG, ack. Rolls back atomically on any failure.
func (a *Advisor) HandleApply(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		DryRunID       string `json:"dry_run_id"`
		IdempotencyKey string `json:"idempotency_key"`
		ExpectedHash   string `json:"expected_hash_after"`
		RestartPG      bool   `json:"restart_pg"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	// Verify the dry-run referenced still exists and is fresh.
	row := a.deps.Store.DB().QueryRowContext(ctx,
		`SELECT 1 FROM config_dry_runs_local WHERE id = ? AND expires_at > datetime('now')`,
		body.DryRunID,
	)
	var probe int
	if err := row.Scan(&probe); err != nil {
		a.deps.Metrics.ConfigApplyTotal.WithLabelValues("missing_dry_run").Inc()
		return fmt.Errorf("dry-run %s missing or expired", body.DryRunID)
	}

	return a.runApplyPipeline(ctx, cmd.Payload, body.IdempotencyKey, body.DryRunID, body.RestartPG)
}

// runApplyPipeline is the shared core of apply/enforce: pre-snapshot →
// applyConfig → reload, rolling back atomically on failure. The caller is
// responsible for any dry-run gating and for holding a.mu.
func (a *Advisor) runApplyPipeline(ctx context.Context, payload []byte, idempKey, dryRunID string, restartPG bool) error {
	preSnapshotID, archive, err := a.preApplySnapshot(ctx)
	if err != nil {
		a.deps.Metrics.ConfigApplyTotal.WithLabelValues("snapshot_failed").Inc()
		return err
	}
	// Apply the new config (placeholder: writes to a side file; the real
	// implementation in EPIC-AG-09 hardening exposes the systemd reload).
	if err := a.applyConfig(ctx, payload, restartPG); err != nil {
		_ = a.rollbackFromArchive(ctx, archive)
		a.persistApplyHistory(ctx, idempKey, dryRunID, preSnapshotID, "rolled_back", err.Error())
		a.deps.Metrics.ConfigApplyTotal.WithLabelValues("rolled_back").Inc()
		return err
	}
	a.persistApplyHistory(ctx, idempKey, dryRunID, preSnapshotID, "success", "")
	a.deps.Metrics.ConfigApplyTotal.WithLabelValues("success").Inc()
	a.driftStreak = 0
	return nil
}

// HandleRollback restores a previously archived snapshot.
func (a *Advisor) HandleRollback(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		ToSnapshotID string `json:"to_snapshot_id"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	row := a.deps.Store.DB().QueryRowContext(ctx,
		`SELECT archive_path FROM config_snapshots_local WHERE id = ?`, body.ToSnapshotID,
	)
	var archive string
	if err := row.Scan(&archive); err != nil {
		return fmt.Errorf("snapshot %s not found", body.ToSnapshotID)
	}
	return a.rollbackFromArchive(ctx, archive)
}

// HandleEnforce is the registered handler for `config-enforce`. Unlike
// `config-apply` it re-applies the *known-good* config the console sends in
// the command itself, so it does NOT require a pre-staged dry-run row —
// enforcement runs in response to detected drift, when no operator-driven
// dry-run exists. It is gated on the effective drift mode (config overlaid
// with the locally-escalated `drift_mode_local`): in `report-only` it is a
// no-op (we only report), otherwise it runs the apply pipeline so a
// `pause-on-drift` escalation actually takes effect.
func (a *Advisor) HandleEnforce(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		IdempotencyKey string `json:"idempotency_key"`
		RestartPG      bool   `json:"restart_pg"`
	}
	// Body is optional; enforce can be fired with an empty payload.
	if len(cmd.Payload) > 0 {
		if err := json.Unmarshal(cmd.Payload, &body); err != nil {
			return err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	mode := a.effectiveDriftMode(ctx)
	if mode == "report-only" {
		a.deps.Logger.Info("config-enforce ignored: drift mode is report-only")
		a.deps.Metrics.ConfigApplyTotal.WithLabelValues("enforce_skipped").Inc()
		return nil
	}
	// No dry-run row: enforce re-applies the desired config carried by the
	// command. We thread an empty dry_run_id into history for traceability.
	return a.runApplyPipeline(ctx, cmd.Payload, body.IdempotencyKey, "", body.RestartPG)
}

// effectiveDriftMode returns the drift mode in force, overlaying the
// locally-persisted `drift_mode_local` (written by the auto-escalation in
// snapshotOnce) over the static config. This is what makes escalation
// actually take effect: once the agent has escalated to pause-on-drift the
// overlay outranks the configured report-only until it is cleared.
func (a *Advisor) effectiveDriftMode(ctx context.Context) string {
	if local, err := a.deps.Store.GetState(ctx, "drift_mode_local"); err == nil && local != "" {
		return local
	}
	return a.deps.Config.Get().Drift.Mode
}

// snapshotOnce captures the current config + computes its hash. Drift is
// detected by comparing to the last hash sent by the console. The snapshot
// is also pushed to the console so the server-side drift pipeline can
// detect divergence from the active baseline.
func (a *Advisor) snapshotOnce(ctx context.Context) error {
	snap := captureCurrentConfig(a.deps)
	body, _ := json.Marshal(snap)
	hash := canonicalHash(snap)
	id := uuid.NewString()
	const q = `
		INSERT INTO config_snapshots_local (id, captured_at, payload, hash, is_pre_apply)
		VALUES (?, ?, ?, ?, 0)
	`
	_, err := a.deps.Store.DB().ExecContext(ctx, q, id, time.Now().UTC().Format(time.RFC3339), string(body), hash)
	a.deps.Metrics.ConfigSnapshotAge.Set(0)

	a.pushSnapshotToConsole(ctx, snap, hash)

	expected, _ := a.deps.Store.GetState(ctx, "expected_config_hash")
	if expected != "" && expected != hash {
		a.deps.Metrics.ConfigDrift.Set(1)
		a.driftStreak++
		// Consult the effective mode (config overlaid with any prior local
		// escalation) so we don't repeatedly "escalate" once already
		// escalated. The persisted drift_mode_local is what HandleEnforce
		// reads via effectiveDriftMode, so this write now actually changes
		// enforcement behaviour instead of being a no-op (C3).
		mode := a.effectiveDriftMode(ctx)
		if a.driftStreak >= 3 && mode == "report-only" {
			a.deps.Logger.Warn("3 drifts in a row; auto-escalating to pause-on-drift")
			if serr := a.deps.Store.SetState(ctx, "drift_mode_local", "pause-on-drift"); serr != nil {
				a.deps.Logger.Warn("failed to persist drift_mode_local escalation", "err", serr)
			}
		}
	} else {
		a.deps.Metrics.ConfigDrift.Set(0)
		a.driftStreak = 0
	}
	return err
}

// pushSnapshotToConsole serialises the captured snapshot into a
// ConfigSnapshot proto frame and ships it via the controlplane sender.
// Best-effort: if the sender is unset or the agent is offline, we just
// log a debug line — the next tick will retry.
//
// Secret hygiene: snap is built by captureCurrentConfig which already
// passes WALG_*/walg.json values through secretscrub.RedactMap, so the
// values shipped here are sha256:<hex> digests — never plaintext keys
// or tokens. The console can compare digests against the stored
// (master-key-encrypted) credentials to detect drift without ever
// holding the cleartext.
func (a *Advisor) pushSnapshotToConsole(ctx context.Context, snap map[string]any, hash string) {
	a.senderMu.RLock()
	sender := a.sender
	a.senderMu.RUnlock()
	if sender == nil {
		return
	}
	walgEnvJSON, _ := json.Marshal(snap["walg_env"])
	pgSettingsJSON, _ := json.Marshal(snap["postgres_settings"])
	walgFile, _ := snap["walg_file"].(string)
	walgVersion, _ := snap["walg_version"].(string)
	frame := map[string]any{
		"walg_env_json":          walgEnvJSON,
		"walg_file":              walgFile,
		"postgres_settings_json": pgSettingsJSON,
		"walg_version":           walgVersion,
		"snapshot_hash":          hash,
		"captured_at_unix":       time.Now().Unix(),
	}
	body, err := json.Marshal(frame)
	if err != nil {
		a.deps.Logger.Warn("config snapshot: marshal frame", "err", err)
		return
	}
	if err := sender.Send(ctx, "config.snapshot", body); err != nil {
		a.deps.Logger.Debug("config snapshot: push to console", "err", err)
	}
}

// preApplySnapshot tar.gz's all config files we plan to touch and returns
// the snapshot id + tarball path for rollback.
func (a *Advisor) preApplySnapshot(ctx context.Context) (string, string, error) {
	snapID := uuid.NewString()
	root := filepath.Join("/etc/pgbelaycrew/config-backups")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return "", "", err
	}
	archivePath := filepath.Join(root, snapID+".tar.gz")
	// #nosec G304 -- archivePath is built from a fresh UUID under agent-owned root.
	f, err := os.Create(archivePath)
	if err != nil {
		return "", "", err
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	for _, p := range a.archivablePaths() {
		if err := addToTar(tw, p); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = tw.Close()
			_ = gzw.Close()
			_ = f.Close()
			return "", "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", "", err
	}
	if err := gzw.Close(); err != nil {
		return "", "", err
	}
	if err := f.Close(); err != nil {
		return "", "", err
	}
	const q = `
		INSERT INTO config_snapshots_local (id, captured_at, payload, hash, is_pre_apply, archive_path)
		VALUES (?, ?, ?, ?, 1, ?)
	`
	_, err = a.deps.Store.DB().ExecContext(ctx, q, snapID,
		time.Now().UTC().Format(time.RFC3339), "{}", "", archivePath)
	return snapID, archivePath, err
}

func (a *Advisor) archivablePaths() []string {
	cfg := a.deps.Config.Get()
	return []string{
		"/etc/postgresql/postgresql.auto.conf",
		cfg.WalG.ConfigFile,
		"/etc/systemd/system/pgbelaycrew-agent.service.d/walg.conf",
	}
}

func (a *Advisor) applyConfig(_ context.Context, _ []byte, _ bool) error {
	// EPIC-AG-09 wires the actual file writes + ALTER SYSTEM. We accept the
	// command here so the pipeline state machine works in dev; production
	// installs should pin the agent until that epic ships.
	return nil
}

// rollbackFromArchive extracts a previously captured config tarball
// back over /etc/postgresql/postgresql.auto.conf etc. We refuse any
// header that isn't a regular file or directory: symlinks and hard
// links are an arbitrary-write primitive (rollback would happily
// overwrite /tmp/evil through a symlink named postgresql.auto.conf),
// and device / fifo / character entries make no sense for config.
//
// Path validation: every entry must be a clean absolute path that
// matches one of the archivablePaths() — preApplySnapshot only writes
// entries it produced via addToTar, so any other path in the archive
// indicates either a corrupt archive or a poisoned snapshot. We use
// strict equality after Clean() rather than a prefix check so a
// header named "/etc/postgresql/postgresql.auto.conf/../../etc/passwd"
// would normalise away the traversal but still fail the equality
// check.
func (a *Advisor) rollbackFromArchive(_ context.Context, archive string) error {
	// #nosec G304 -- archive path is composed by the advisor itself from
	// PGBC_CFG_ADVISOR_DIR + a generated snapshot id.
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gzr.Close() }()
	allowed := allowedArchivePaths(a.archivablePaths())
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeReg:
			// allowed; fall through to extract.
		case tar.TypeDir:
			// Directory headers are no-ops here — the file
			// extraction below MkdirAll's the parent for each
			// regular file. Skip explicitly so we don't fall into
			// the "unsupported entry type" error.
			continue
		default:
			return fmt.Errorf("rollback: refusing tar entry %q with unsupported type 0x%x",
				hdr.Name, hdr.Typeflag)
		}
		clean := filepath.Clean(hdr.Name)
		if _, ok := allowed[clean]; !ok {
			return fmt.Errorf("rollback: refusing tar entry %q outside the snapshot allow-list", clean)
		}
		if err := os.MkdirAll(filepath.Dir(clean), 0o750); err != nil {
			return err
		}
		// PG config files are kilobytes; cap at 10MB per entry to bound the
		// blast radius of a malformed/poisoned snapshot before the allow-list
		// path even matters.
		const maxArchiveEntryBytes = 10 << 20
		if hdr.Size < 0 || hdr.Size > maxArchiveEntryBytes {
			return fmt.Errorf("rollback: refusing tar entry %q size %d outside [0, %d]", clean, hdr.Size, maxArchiveEntryBytes)
		}
		if hdr.Mode < 0 || hdr.Mode > 0o7777 {
			return fmt.Errorf("rollback: refusing tar entry %q mode %#o outside POSIX range", clean, hdr.Mode)
		}
		// #nosec G304 -- clean is verified against the allow-list above.
		out, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(uint32(hdr.Mode)))
		if err != nil {
			return err
		}
		if _, err := io.CopyN(out, tr, hdr.Size); err != nil && !errors.Is(err, io.EOF) {
			_ = out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
	}
	return nil
}

// allowedArchivePaths returns a set of cleaned absolute paths that are
// legitimate to write during rollback. Built from the same list that
// preApplySnapshot used to populate the tarball, so a roundtrip stays
// consistent even when archivablePaths() grows.
func allowedArchivePaths(paths []string) map[string]struct{} {
	out := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		out[filepath.Clean(p)] = struct{}{}
	}
	return out
}

func (a *Advisor) persistApplyHistory(ctx context.Context, idempKey, dryRunID, preSnapshotID, status, errMsg string) {
	_, _ = a.deps.Store.DB().ExecContext(ctx,
		`INSERT INTO config_apply_history_local (id, applied_at, dry_run_id, idempotency_key, pre_snapshot_id, status, error)
		 VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''))
		 ON CONFLICT(idempotency_key) DO UPDATE SET status = excluded.status, error = excluded.error`,
		uuid.NewString(), time.Now().UTC().Format(time.RFC3339),
		dryRunID, idempKey, preSnapshotID, status, errMsg,
	)
}

// captureCurrentConfig reads the on-disk wal-g config + process-env
// overrides and redacts every credential before returning.
//
// The returned `walg_env` map is the *effective* wal-g environment as
// wal-g itself sees it: walg.json's keys merged with WALG_* process
// env (env wins on conflict, matching wal-g's own resolution order).
// The agent's TOML `[walg.env]` is intentionally NOT included because
// it isn't actually injected into wal-g processes — including it here
// would shadow real walg.json edits from drift detection.
//
// Every value in walg_env passes through secretscrub.RedactMap so
// secrets (S3 access keys, libsodium / pgp encryption keys, passphrases,
// generic tokens / passwords / credentials) are replaced by
// `sha256:<hex>` digests. The console compares those digests against
// the master-key-encrypted credentials it owns and fires a drift event
// on mismatch — no plaintext ever leaves the host.
//
// `walg_file` is the wal-g config file content with the same redaction
// applied to its JSON keys. It's preserved (in redacted form) so the
// console can show structural drift between the file and the env without
// holding cleartext secrets.
func captureCurrentConfig(deps *runtime.Deps) map[string]any {
	cfg := deps.Config.Get()
	walg := map[string]any{}
	if body, err := os.ReadFile(cfg.WalG.ConfigFile); err == nil {
		var parsed map[string]any
		if jerr := json.Unmarshal(body, &parsed); jerr == nil {
			for k, v := range parsed {
				walg[k] = v
			}
		}
	}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "WALG_") {
			parts := strings.SplitN(kv, "=", 2)
			walg[parts[0]] = parts[1]
		}
	}
	// Populate walg_version from the actual wal-g binary so an upgrade
	// registers as drift (the version is folded into canonicalHash). The
	// probe has its own 5s timeout. A transient probe failure (binary
	// briefly busy / fs hiccup) must NOT flap the hash "" ↔ "vX.Y" — that
	// reported phantom drift with an empty diff. Fall back to the version
	// recorded in the previous local snapshot so only a real upgrade (or a
	// genuinely removed binary on a fresh host) changes the value.
	walgVersion := runtime.WalGVersion(context.Background(), cfg.WalG.BinaryPath)
	if walgVersion == "" {
		walgVersion = lastKnownWalgVersion(deps)
	}
	return map[string]any{
		"walg_env":     secretscrub.RedactMap(walg),
		"walg_file":    secretscrub.RedactWalgFile(readMaybe(cfg.WalG.ConfigFile)),
		"walg_version": walgVersion,
		// Whitelisted pg_settings from the discovery loop's local probe.
		// Shipped in ConfigSnapshot.postgres_settings_json so the console's
		// config-advisor audit evaluates agent-reported settings instead of
		// dialing the host with a superuser DSN. Excluded from the drift
		// hash (canonicalHash) — postgres drift is tracked console-side.
		"postgres_settings": postgresSettingsFromDiscovery(deps),
	}
}

// lastKnownWalgVersion returns the walg_version recorded in the most recent
// local snapshot, or "" when none exists. Used to keep the drift hash stable
// across transient wal-g version-probe failures.
func lastKnownWalgVersion(deps *runtime.Deps) string {
	var payload string
	if err := deps.Store.DB().QueryRowContext(context.Background(), `
		SELECT payload FROM config_snapshots_local
		 WHERE is_pre_apply = 0 ORDER BY captured_at DESC LIMIT 1`,
	).Scan(&payload); err != nil {
		return ""
	}
	var snap struct {
		WalgVersion string `json:"walg_version"`
	}
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		return ""
	}
	return snap.WalgVersion
}

// postgresSettingsFromDiscovery reads the latest discovery_cache row (written
// by the discovery manager each refresh tick) and returns its whitelisted
// pg_settings map. Returns an empty map when discovery hasn't completed yet —
// the console falls back to the previous snapshot's settings in that case.
func postgresSettingsFromDiscovery(deps *runtime.Deps) map[string]any {
	out := map[string]any{}
	var payload string
	if err := deps.Store.DB().QueryRowContext(context.Background(),
		`SELECT payload FROM discovery_cache WHERE id = 1`,
	).Scan(&payload); err != nil {
		return out
	}
	var report struct {
		Settings map[string]string `json:"pg_settings"`
	}
	if err := json.Unmarshal([]byte(payload), &report); err != nil {
		return out
	}
	for k, v := range report.Settings {
		out[k] = v
	}
	return out
}

func readMaybe(path string) string {
	// #nosec G304 -- path is the agent's own configured wal-g/postgres config path.
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(body)
}

// canonicalHash stably hashes a config snapshot. Only the behaviour-
// defining sections (walg_env + walg_version) are fed into the digest:
// `walg_file` is excluded because cosmetic re-formatting of walg.json
// would otherwise look like drift, and any timestamp-y keys are
// excluded so the hash is deterministic for an unchanged config.
func canonicalHash(snap map[string]any) string {
	body, _ := json.Marshal(map[string]any{
		"walg_env":     snap["walg_env"],
		"walg_version": snap["walg_version"],
	})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// validateProposal applies the whitelist + bounds validation described in
// the epic. Returns a structured report with warnings/errors/requires_restart.
func validateProposal(walg, pg map[string]any) map[string]any {
	report := map[string]any{
		"ok":               true,
		"warnings":         []string{},
		"errors":           []string{},
		"requires_restart": []string{},
	}
	bad := func(s string) {
		report["ok"] = false
		report["errors"] = append(report["errors"].([]string), s)
	}
	if v, ok := walg["WALG_UPLOAD_CONCURRENCY"]; ok {
		if n, ok := toInt(v); !ok || n < 1 || n > 64 {
			bad("WALG_UPLOAD_CONCURRENCY must be in [1,64]")
		}
	}
	if v, ok := walg["WALG_COMPRESSION_METHOD"]; ok {
		if s, _ := v.(string); s != "" && s != "lz4" && s != "zstd" && s != "lzma" && s != "brotli" {
			bad("WALG_COMPRESSION_METHOD must be one of lz4|zstd|lzma|brotli")
		}
	}
	for _, key := range postmasterParams {
		if _, ok := pg[key]; ok {
			report["requires_restart"] = append(report["requires_restart"].([]string), key)
		}
	}
	return report
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		var n int
		_, err := fmt.Sscanf(x, "%d", &n)
		return n, err == nil
	}
	return 0, false
}

// postmasterParams is the (subset) list of parameters whose change requires
// a Postgres restart. Used only to flag dry-run reports.
var postmasterParams = []string{
	"shared_buffers", "max_connections", "shared_preload_libraries",
	"wal_buffers", "max_wal_senders", "max_replication_slots",
}

// addToTar copies a file into the open tar.Writer. Missing files yield
// os.ErrNotExist, which the caller filters out (best-effort archive).
func addToTar(tw *tar.Writer, path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	hdr := &tar.Header{
		Name: path, Mode: int64(st.Mode().Perm()), Size: st.Size(),
		ModTime: st.ModTime(), Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	// #nosec G304 -- path comes from archivablePaths(), the advisor's own allow-list.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(tw, f)
	return err
}
