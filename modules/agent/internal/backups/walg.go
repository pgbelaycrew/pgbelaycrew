// SPDX-License-Identifier: AGPL-3.0-or-later
package backups

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/pgbelaycrew/agent/internal/config"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/secretscrub"
)

// runWalg executes a wal-g sub-command, captures stdout/stderr, parses
// progress JSON when present, and feeds metrics. Throttling caps progress
// emission to 1 per 5s.
// defaultWalgMaxDuration bounds a single wal-g invocation when the operator
// has not pinned walg.max_duration in agent.toml. It must be generous enough
// for a large full backup over a slow link but small enough that a truly
// hung wal-g eventually releases the backup lock (B13).
const defaultWalgMaxDuration = 6 * time.Hour

func runWalg(ctx context.Context, deps *runtime.Deps, args []string, env map[string]string) error {
	return runWalgTap(ctx, deps, args, env, nil)
}

// runWalgTap is runWalg with an optional per-line stderr tap. The tap sees
// the same secret-scrubbed lines the logger does; backup-push callers use it
// to capture the `Wrote backup with name base_…` line wal-g emits on success.
func runWalgTap(ctx context.Context, deps *runtime.Deps, args []string, env map[string]string, stderrTap func(string)) error {
	cfg := deps.Config.Get()
	// Cap the invocation independently of the caller's ctx so a hung wal-g
	// (S3 stall with no timeout) can't wedge the per-cluster backup lock
	// forever (B13). The operator can tune via walg.max_duration.
	maxDur := cfg.WalG.MaxDuration
	if maxDur <= 0 {
		maxDur = defaultWalgMaxDuration
	}
	ctx, cancel := context.WithTimeout(ctx, maxDur)
	defer cancel()
	// #nosec G204 -- BinaryPath comes from agent's own config file, not user input.
	cmd := exec.CommandContext(ctx, cfg.WalG.BinaryPath, args...)
	cmd.Env = mergedEnv(withPGEnv(cfg, env))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start wal-g: %w", err)
	}
	// WaitDelay bounds how long Wait blocks on the stdout/stderr pipes after
	// the process dies. Without it, a child wal-g leaves behind (or the
	// orphaned children of a CommandContext kill at MaxDuration) inherits
	// the pipes and keeps them open, wedging the per-cluster backup lock for
	// the child's lifetime — exactly what the B13 cap was meant to prevent.
	cmd.WaitDelay = 10 * time.Second
	var wg sync.WaitGroup
	wg.Add(2)
	// Keep a bounded tail of scrubbed stderr so a failure error carries the
	// actual wal-g complaint (S3 auth, missing PGDATA, …) up the ack chain
	// to the console instead of a bare exit status. The lines are already
	// secret-scrubbed by pumpOutput before they reach the buffer.
	var tail stderrTail
	collectStderr := tail.add
	if stderrTap != nil {
		collectStderr = func(line string) {
			tail.add(line)
			stderrTap(line)
		}
	}
	go func() { defer wg.Done(); pumpOutput(deps, stdout, "stdout", nil) }()
	go func() { defer wg.Done(); pumpOutput(deps, stderr, "stderr", collectStderr) }()
	err = cmd.Wait()
	wg.Wait()
	if err != nil {
		// Surface the deadline distinctly so the caller logs "timed out"
		// rather than an opaque "signal: killed" from CommandContext.
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("wal-g exceeded max duration %s: %w", maxDur, ctx.Err())
		}
		if t := tail.String(); t != "" {
			return fmt.Errorf("wal-g exited %w: %s", err, t)
		}
		return fmt.Errorf("wal-g exited %w", err)
	}
	return nil
}

// runWalgOut executes a wal-g sub-command whose stdout is data (e.g.
// `backup-list --detail --json`) and returns that stdout raw, bounded at
// walgStdoutCap. stderr still flows through the scrubbed logger pipeline.
// Reuses runWalg's timeout/WaitDelay hardening rather than a bare exec so a
// hung S3 listing can't wedge the caller either.
const walgStdoutCap = 8 << 20 // 8 MiB; backup-list JSON is a few KiB per backup

func runWalgOut(ctx context.Context, deps *runtime.Deps, args []string, env map[string]string) ([]byte, error) {
	cfg := deps.Config.Get()
	maxDur := cfg.WalG.MaxDuration
	if maxDur <= 0 {
		maxDur = defaultWalgMaxDuration
	}
	ctx, cancel := context.WithTimeout(ctx, maxDur)
	defer cancel()
	// #nosec G204 -- BinaryPath comes from agent's own config file, not user input.
	cmd := exec.CommandContext(ctx, cfg.WalG.BinaryPath, args...)
	cmd.Env = mergedEnv(withPGEnv(cfg, env))
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, n: walgStdoutCap}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start wal-g: %w", err)
	}
	cmd.WaitDelay = 10 * time.Second
	var wg sync.WaitGroup
	wg.Add(1)
	var tail stderrTail
	go func() { defer wg.Done(); pumpOutput(deps, stderr, "stderr", tail.add) }()
	err = cmd.Wait()
	wg.Wait()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("wal-g exceeded max duration %s: %w", maxDur, ctx.Err())
		}
		if t := tail.String(); t != "" {
			return nil, fmt.Errorf("wal-g exited %w: %s", err, t)
		}
		return nil, fmt.Errorf("wal-g exited %w", err)
	}
	return out.Bytes(), nil
}

// limitedWriter caps how much of wal-g's stdout we buffer; overflow is
// dropped silently (the JSON parse will then fail and the caller degrades
// to name-only reporting, which is still correct).
type limitedWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if rem := l.n - l.w.Len(); rem > 0 {
		if len(p) > rem {
			l.w.Write(p[:rem])
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}

// stderrTail retains the last few scrubbed stderr lines (bounded in both
// line count and bytes) for inclusion in the failure error.
type stderrTail struct {
	mu    sync.Mutex
	lines []string
}

const (
	stderrTailMaxLines     = 5
	stderrTailMaxLineBytes = 300
)

func (t *stderrTail) add(line string) {
	if len(line) > stderrTailMaxLineBytes {
		line = line[:stderrTailMaxLineBytes] + "…"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > stderrTailMaxLines {
		t.lines = t.lines[len(t.lines)-stderrTailMaxLines:]
	}
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, " | ")
}

// pumpOutput streams wal-g stdout/stderr line-by-line into the agent
// logger. Every line passes through secretscrub before being logged so
// nothing wal-g spills (S3 access keys in error strings, encryption-key
// hex blobs, postgres URIs with passwords) ends up in journald or
// downstream log aggregators. JSON progress lines are parsed and run
// through the same per-key redaction taxonomy used for the config
// snapshot — the structured progress fields stay readable, the
// secret-bearing fields are replaced by sha256:<hex>.
func pumpOutput(deps *runtime.Deps, r io.Reader, stream string, collect func(string)) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	last := time.Time{}
	for scanner.Scan() {
		line := scanner.Text()
		// JSON line — parse + per-key redact if it looks like one.
		if strings.HasPrefix(line, "{") {
			var snapshot map[string]any
			if err := json.Unmarshal([]byte(line), &snapshot); err == nil {
				if time.Since(last) > 5*time.Second {
					deps.Logger.Info("walg progress",
						"stream", stream,
						"snapshot", secretscrub.RedactMap(snapshot))
					last = time.Now()
				}
				continue
			}
		}
		// Plain text line — heuristic scrub before logging.
		scrubbed := secretscrub.ScrubText(line)
		if collect != nil {
			collect(scrubbed)
		}
		if stream == "stderr" {
			deps.Logger.Warn("walg", "line", scrubbed)
		} else {
			deps.Logger.Debug("walg", "line", scrubbed)
		}
	}
	// B18: a line longer than the 1 MiB cap stops Scan early and the rest
	// of the stream would be silently discarded. Surface it (and any other
	// read error) so a truncated/over-long wal-g error line is at least
	// visible in the agent log rather than swallowed.
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			deps.Logger.Warn("walg output line exceeded buffer; remainder discarded",
				"stream", stream)
		} else {
			deps.Logger.Warn("walg output read error", "stream", stream, "err", err)
		}
	}
}

func mergedEnv(extra map[string]string) []string {
	baseline := envBaseline()
	out := make([]string, 0, len(baseline)+len(extra))
	out = append(out, baseline...)
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func envBaseline() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
}

// withPGEnv layers PG connection env (PGHOST/PGPORT/PGUSER/PGPASSWORD/
// PGDATABASE) into the per-call extras the agent passes to wal-g.
//
// Why: console-managed walg.json doesn't carry PG creds (they're
// host-local — peer-auth via socket, an admin role configured per host),
// so wal-g would have nowhere to read them from when it shells out for
// backup-push. The agent already knows its local PG via cfg.Postgres,
// so it injects the connection block here.
//
// Resolution order, most specific wins:
//  1. Caller-supplied extras (e.g. WALG_S3_PREFIX) — left untouched. If
//     they already pin a PG key the caller wins.
//  2. cfg.WalG.Env entries that look like PG* keys — operator-pinned in
//     agent.toml's [walg.env]. Useful when wal-g needs a different
//     identity than the observer (replication role with a password).
//  3. cfg.Postgres.DSN parsed into the standard libpq vars — covers the
//     "wal-g connects over the network" case.
//  4. Peer-auth defaults from cfg.Postgres.SocketDir with PGUSER=postgres
//     — the bare-minimum local install where no PG creds were set up
//     and wal-g talks to the local cluster via the Unix socket.
//
// Keys the operator never set stay unset. wal-g (libpq) then falls back
// to whatever PG* lives in the agent's process env, which we don't touch
// from this path; nothing the renderer omits gets accidentally
// reintroduced from a stale environment.
func withPGEnv(cfg *config.Config, extras map[string]string) map[string]string {
	pg := map[string]string{}

	// Layer 4 — peer-auth default (lowest priority).
	if cfg.Postgres.SocketDir != "" {
		pg["PGHOST"] = cfg.Postgres.SocketDir
		pg["PGUSER"] = "postgres"
	}

	// Layer 3 — agent.toml [postgres].dsn.
	if cfg.Postgres.DSN != "" {
		if parsed := parsePGDsn(cfg.Postgres.DSN); len(parsed) > 0 {
			for k, v := range parsed {
				pg[k] = v
			}
		}
	}

	// Layer 2 — agent.toml [walg.env] PG keys (operator override).
	for k, v := range cfg.WalG.Env {
		if isPGEnvKey(k) {
			pg[k] = v
		}
	}

	// Layer 1 — caller-supplied extras (highest priority). Merge them
	// on top *and* return them so non-PG keys (WALG_*, AWS_*) still
	// flow through to mergedEnv.
	out := make(map[string]string, len(pg)+len(extras))
	for k, v := range pg {
		out[k] = v
	}
	for k, v := range extras {
		out[k] = v
	}
	return out
}

// isPGEnvKey matches the libpq env vars that affect connection. We
// intentionally restrict to the connection-meaningful ones — PGOPTIONS
// and friends affect behaviour rather than connection routing and stay
// caller-controlled.
func isPGEnvKey(k string) bool {
	switch k {
	case "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSSLMODE":
		return true
	default:
		return false
	}
}

// parsePGDsn accepts both libpq URI form (postgres://user:pw@host:port/db?...)
// and key=value form (host=… user=… …). Anything we can't parse cleanly
// returns an empty map and the caller falls back to layer 4. We
// deliberately don't import a full DSN library: libpq's URI grammar is
// covered by net/url and the key=value form is a trivial split.
func parsePGDsn(dsn string) map[string]string {
	out := map[string]string{}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil
		}
		if u.Host != "" {
			h := u.Hostname()
			if h != "" {
				out["PGHOST"] = h
			}
			if p := u.Port(); p != "" {
				out["PGPORT"] = p
			}
		}
		if u.User != nil {
			if name := u.User.Username(); name != "" {
				out["PGUSER"] = name
			}
			if pw, ok := u.User.Password(); ok {
				out["PGPASSWORD"] = pw
			}
		}
		if db := strings.TrimPrefix(u.Path, "/"); db != "" {
			out["PGDATABASE"] = db
		}
		if mode := u.Query().Get("sslmode"); mode != "" {
			out["PGSSLMODE"] = mode
		}
		return out
	}
	// key=value form.
	for _, tok := range strings.Fields(dsn) {
		kv := strings.SplitN(tok, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "host":
			out["PGHOST"] = kv[1]
		case "port":
			out["PGPORT"] = kv[1]
		case "user":
			out["PGUSER"] = kv[1]
		case "password":
			out["PGPASSWORD"] = kv[1]
		case "dbname":
			out["PGDATABASE"] = kv[1]
		case "sslmode":
			out["PGSSLMODE"] = kv[1]
		}
	}
	return out
}
