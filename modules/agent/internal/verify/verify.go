// SPDX-License-Identifier: AGPL-3.0-or-later
// Package verify implements the agent's verification pipelines: L1
// (wal-g wal-verify integrity), and L2/L3/L4 with the sandbox runner.
package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/sandbox"
	"github.com/pgbelaycrew/agent/internal/secretscrub"
)

// Verifier wires verification commands to the right pipelines.
type Verifier struct {
	deps    *runtime.Deps
	sandbox *sandbox.Manager

	mu     sync.Mutex
	active map[string]context.CancelFunc
}

// New constructs a Verifier.
func New(d *runtime.Deps, sb *sandbox.Manager) *Verifier {
	return &Verifier{deps: d, sandbox: sb, active: map[string]context.CancelFunc{}}
}

// HandleL1 runs `wal-g wal-verify integrity`, parsing the output and
// reporting completion/failure. No sandbox involved.
func (v *Verifier) HandleL1(ctx context.Context, cmd controlplane.Command) (retErr error) {
	var body struct {
		RunID    string `json:"run_id"`
		BackupID string `json:"backup_id"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	v.runStarted(body.RunID, "L1", "host")
	defer func() { v.runEnded(body.RunID, "L1", retErr) }()
	// #nosec G204 -- BinaryPath comes from agent's own config file, not user input.
	out, err := exec.CommandContext(ctx, v.deps.Config.Get().WalG.BinaryPath, "wal-verify", "integrity").CombinedOutput()
	if err != nil {
		v.deps.Metrics.VerificationTotal.WithLabelValues("L1", "failed").Inc()
		// B17: scrub wal-g output before it leaves the agent in an error.
		return fmt.Errorf("wal-verify: %s: %w", secretscrub.ScrubText(string(out)), err)
	}
	v.deps.Metrics.VerificationTotal.WithLabelValues("L1", "success").Inc()
	v.deps.Logger.Info("L1 verification ok", "run_id", body.RunID, "summary", summary(out))
	return nil
}

// HandleL2 provisions a sandbox, restores the backup, runs smoke checks,
// and reports the RTO breakdown. No assertions.
func (v *Verifier) HandleL2(ctx context.Context, cmd controlplane.Command) error {
	return v.runWithSandbox(ctx, cmd, "L2", nil, "")
}

// HandleL3 runs L2 + executes the assertion list with the SQL whitelist.
func (v *Verifier) HandleL3(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		Assertions []Assertion `json:"assertions"`
	}
	_ = json.Unmarshal(cmd.Payload, &body)
	for _, a := range body.Assertions {
		if !isReadOnly(a.SQL) {
			return fmt.Errorf("assertion %q is not SELECT-only", a.Name)
		}
	}
	return v.runWithSandbox(ctx, cmd, "L3", body.Assertions, "")
}

// HandleL4 runs L2 with a recovery_target_time taken from the command.
func (v *Verifier) HandleL4(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		TargetTime string `json:"target_time"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	return v.runWithSandbox(ctx, cmd, "L4", nil, body.TargetTime)
}

// HandleAbort flips an in-flight verification to cancelled.
func (v *Verifier) HandleAbort(_ context.Context, cmd controlplane.Command) error {
	var body struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if cancel, ok := v.active[body.RunID]; ok {
		cancel()
		delete(v.active, body.RunID)
	}
	return nil
}

// runWithSandbox is the shared pipeline for L2/L3/L4: provision sandbox,
// restore via WAL-G inside, smoke check, then optional assertions/PITR.
func (v *Verifier) runWithSandbox(ctx context.Context, cmd controlplane.Command, level string, assertions []Assertion, targetTime string) (retErr error) {
	var body struct {
		RunID         string `json:"run_id"`
		BackupID      string `json:"backup_id"`
		SandboxDriver string `json:"sandbox_driver"`
		PgVersion     string `json:"target_pg_version"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return err
	}
	if body.RunID == "" {
		body.RunID = uuid.NewString()
	}
	if body.SandboxDriver == "" {
		body.SandboxDriver = "docker"
	}
	rctx, cancel := context.WithCancel(ctx)
	v.runStarted(body.RunID, level, body.SandboxDriver)
	v.mu.Lock()
	v.active[body.RunID] = cancel
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		delete(v.active, body.RunID)
		v.mu.Unlock()
		v.runEnded(body.RunID, level, retErr)
		cancel()
	}()

	// B8: fail fast BEFORE provisioning. Restoring the backup *into* a sandbox
	// (wal-g fetch + WAL apply inside the container) and executing the L3
	// assertions against the restored data are not implemented. The previous
	// code provisioned (image pull + run + sleep + inspect) a full Docker
	// container and then unconditionally returned this not-implemented error,
	// paying full provisioning cost — and earlier still, fabricated a green RTO
	// for a verification that never touched a byte of backup data (DEAD-3).
	// Return the not-implemented error before touching the sandbox so no
	// container is created for a guaranteed failure. A verification that did not
	// verify must never read green.
	_ = rctx
	_ = assertions
	_ = targetTime
	v.deps.Metrics.VerificationTotal.WithLabelValues(level, "failed").Inc()
	v.deps.Logger.Warn("verification not performed: in-sandbox restore/assertions unimplemented",
		"run_id", body.RunID, "level", level)
	return fmt.Errorf("%s verification not implemented: in-sandbox restore is not yet supported; refusing to provision a sandbox or report success", level)
}

// Assertion is the input shape for L3.
type Assertion struct {
	Name     string `json:"name"`
	SQL      string `json:"sql"`
	Expected string `json:"expected"`
	Severity string `json:"severity"`
}

// AssertionResult is the per-assertion outcome.
type AssertionResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
}

// bannedSQLKeyword matches mutating / privileged SQL verbs on word
// boundaries (so a column named "created_at" is not mistaken for CREATE).
var bannedSQLKeyword = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|DROP|ALTER|TRUNCATE|GRANT|REVOKE|CREATE|MERGE|CALL|DO|VACUUM|REINDEX|CLUSTER|COMMENT|LOCK|REFRESH|SECURITY\s+LABEL|SET\b|RESET|COPY)\b`)

// bannedSQLToken matches dangerous functions/constructs that read or execute
// outside the query (filesystem, shell, large objects, network). These cannot
// appear in a legitimate read-only assertion, so a plain substring match is
// sufficient and avoids word-boundary edge cases.
var bannedSQLToken = []string{
	"pg_read_file", "pg_read_binary_file", "pg_ls_dir", "pg_stat_file",
	"lo_import", "lo_export", "dblink", "pg_logdir_ls", "pg_file_",
	"to program", "from program", "copy ", "pg_terminate", "pg_reload",
	"pg_sleep", "set_config", "pg_read_server_files",
	// Sequence mutators (advance state despite a SELECT shape) and
	// functions that execute an arbitrary SQL string passed as text.
	"nextval", "setval", "query_to_xml", "query_to_xmlschema",
	"query_to_xml_and_xmlschema",
}

// sqlCommentStripper removes -- line comments and /* */ block comments so a
// banned construct cannot be smuggled past the keyword/token checks by
// embedding a comment (e.g. `pg_read/**/_file`, or a keyword split in two
// by a `--\n` line comment).
var sqlCommentStripper = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/`)

// dollarQuote matches a PostgreSQL dollar-quote tag opener ($$ or $tag$).
// B10: dollar-quoted bodies ($$ … $$) are opaque to the regex-based comment
// stripper and keyword scanner — a banned construct can hide inside one
// (`DO $$ ... pg_read_file ... $$`), and the body can itself contain `--`
// or `/* */` sequences that would corrupt the stripper's view of the rest of
// the statement. A legitimate single read-only assertion never needs a
// dollar-quoted literal, so we treat their presence as a hard reject rather
// than trying to parse them with a regex (a fool's errand against a real
// lexer). This keeps IsReadOnly's denylist sound where it would otherwise be
// silently bypassable.
var dollarQuote = regexp.MustCompile(`\$[A-Za-z0-9_]*\$`)

// IsReadOnly reports whether sql is a single read-only statement safe to run
// against a sandbox without risking mutation, DDL, or out-of-band file/shell
// access (COPY … TO PROGRAM is RCE). It enforces:
//   - exactly one statement (no `;`-chained injection),
//   - a read-only leading verb (SELECT/WITH/EXPLAIN/SHOW/VALUES/TABLE),
//   - no mutating/privileged keyword anywhere,
//   - no dangerous file/shell/LO function.
//
// Intentionally conservative: a rejected-but-benign query is a false positive
// an operator can rewrite; an accepted dangerous one is an RCE (C7).
func IsReadOnly(sql string) bool {
	s := strings.TrimSpace(sql)
	if s == "" {
		return false
	}
	// B10: reject dollar-quoted bodies up front. They are opaque to the
	// comment stripper and keyword scanner below, so anything inside one
	// ($$ … pg_read_file … $$, or `--`/`/* */` markers that would derail the
	// stripper) could otherwise slip through. Read-only assertions never need
	// them.
	if dollarQuote.MatchString(s) {
		return false
	}
	// Strip comments BEFORE any other check so a banned keyword/token can't
	// be hidden inside a comment (`pg_read/**/_file`, a keyword split by a
	// `--\n` line comment). Replace
	// each comment with a space so token boundaries are preserved.
	s = strings.TrimSpace(sqlCommentStripper.ReplaceAllString(s, " "))
	if s == "" {
		return false
	}
	// Collapse a single optional trailing semicolon; any remaining `;`
	// means multiple statements → reject.
	s = strings.TrimRight(s, "; \t\r\n")
	if strings.Contains(s, ";") {
		return false
	}
	lower := strings.ToLower(s)
	for _, tok := range bannedSQLToken {
		if strings.Contains(lower, tok) {
			return false
		}
	}
	if bannedSQLKeyword.MatchString(s) {
		return false
	}
	upper := strings.ToUpper(s)
	for _, ok := range []string{"SELECT", "WITH", "EXPLAIN", "SHOW", "VALUES", "TABLE"} {
		if strings.HasPrefix(upper, ok) {
			return true
		}
	}
	return false
}

// isReadOnly is retained for in-package callers.
func isReadOnly(sql string) bool { return IsReadOnly(sql) }

func summary(out []byte) string {
	if len(out) > 200 {
		return string(out[len(out)-200:])
	}
	return string(out)
}

func (v *Verifier) runStarted(runID, level, driver string) {
	v.deps.Metrics.VerificationRunning.WithLabelValues(level).Set(1)
	_, _ = v.deps.Store.DB().Exec(
		`INSERT INTO verification_runs_local (run_id, level, backup_id, status, sandbox_driver, started_at)
		 VALUES (?, ?, '', 'running', ?, ?)`,
		runID, level, driver, time.Now().UTC().Format(time.RFC3339),
	)
}

func (v *Verifier) runEnded(runID, level string, runErr error) {
	v.deps.Metrics.VerificationRunning.WithLabelValues(level).Set(0)
	status := "success"
	if runErr != nil {
		status = "failed"
	}
	_, _ = v.deps.Store.DB().Exec(
		`UPDATE verification_runs_local SET status = ?, completed_at = ? WHERE run_id = ?`,
		status, time.Now().UTC().Format(time.RFC3339), runID,
	)
}
