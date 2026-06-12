// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

// Real (non-simulated) verification pipeline — the WP-B work the C1 honest-
// status gate was holding the door open for.
//
// Two execution paths, selected per level in VerificationWorker.Work:
//
//   - L1 (integrity): dispatched to the cluster's primary agent over gRPC
//     (Kind "verify-l1" → agent runs `wal-g wal-verify integrity` on host).
//     No sandbox, no docker, works in every deployment that has an enrolled
//     agent.
//
//   - L2/L3 (restore + smoke / + assertions): console-driven, reusing the
//     RestoreWorker's docker machinery — a REAL `wal-g backup-fetch` of the
//     run's pinned backup from the cluster's storage backend into a fresh
//     volume, a sandbox postgres booted against the fetched datadir, smoke
//     checks, and (L3) the operator assertions executed read-only. RTO is
//     measured wall-clock from job start to the sandbox accepting
//     connections; the attestation is signed through the canonical
//     verifications.Store.Complete path.
//
//   - L4 (PITR): refused with an honest failure. PITR verification needs
//     genuine WAL replay to recovery_target_time, and the sandbox boot
//     below uses pg_resetwal (no restore_command / WAL stream inside the
//     sandbox container). Until replay lands, an L4 "success" would attest
//     something the pipeline did not test — so it must not read green.
//
// HONESTY NOTE (recorded in the run's log lines too): the L2/L3 sandbox
// boots at the basebackup checkpoint via pg_resetwal, exactly like the
// sandbox-restore intent. The attestation therefore covers *basebackup
// restorability* (fetchable, bootable, queryable, assertions pass) — it does
// not exercise WAL-archive continuity. That is the documented v1 scope.
//
// Verification sandboxes are ephemeral: torn down at the end of the run,
// success or failure. Containers/volumes are labeled pgbc.kind=verify-* so
// the SandboxGC sweeper reclaims them if the console crashes mid-run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/dockerapi"
	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/events"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
	pgbcverify "github.com/pgbelaycrew/console/internal/verifications"
)

// verifyReadyTimeout bounds how long the sandbox postgres may take to accept
// connections after boot. Larger than the restore worker's 60s: verification
// runs against arbitrary production backups whose recovery at checkpoint can
// take a while on big datadirs.
const verifyReadyTimeout = 3 * time.Minute

// RealVerifier executes L2/L3 verifications on the console's docker host.
// Wired in pool.go from the same RestoreDeps the RestoreWorker uses; nil on
// deployments without PGBC_RESTORE_DOCKER_SOCKET (the agent-fed base stack),
// where the worker falls back to the honest `simulated` terminal state.
type RealVerifier struct {
	Pool           *pgxpool.Pool
	Bus            *events.Memory
	Docker         *dockerapi.Client
	Storage        *pgbcstorage.Store
	Policies       PolicyLookup
	WalgConfigDir  string
	PgbcNetwork    string
	AgentImage     string
	SandboxPGImage string
}

// appendVerifyLog appends one line to verification_runs.log_lines (the JSONB
// the UI's LogStream renders) and publishes a `verification.log` event for
// live tails. Best-effort: a log failure must never abort the run. Secrets
// are scrubbed before persistence, same as restore_logs.
func appendVerifyLog(pool *pgxpool.Pool, bus *events.Memory, runID uuid.UUID, stage, level, line string) {
	line = scrubSecretsInLine(line)
	_, err := pool.Exec(context.Background(), `
		UPDATE verification_runs
		SET log_lines = COALESCE(log_lines, '[]'::jsonb) || jsonb_build_object(
			'seq',   COALESCE(jsonb_array_length(log_lines), 0) + 1,
			'ts',    $2::text,
			'stage', $3::text,
			'level', $4::text,
			'line',  $5::text)
		WHERE id = $1`,
		runID, time.Now().UTC().Format(time.RFC3339), stage, level, line)
	if err != nil || bus == nil {
		return
	}
	_ = bus.Publish(context.Background(), events.Event{
		Type: "verification.log",
		Payload: map[string]any{
			"id": runID, "stage": stage, "level": level, "line": line,
		},
	})
}

// drainContainerLogs reads a container's combined stdout/stderr and feeds
// each scrubbed line to emit with a crudely-detected level. Shared by the
// restore worker (→ restore_logs) and the verification pipeline (→
// verification_runs.log_lines).
func drainContainerLogs(docker *dockerapi.Client, containerID string, emit func(level, line string)) {
	logs, err := docker.ContainerLogs(context.Background(), containerID)
	if err != nil || logs == "" {
		return
	}
	for _, raw := range strings.Split(strings.TrimRight(logs, "\n"), "\n") {
		line := strings.TrimRight(raw, "\r")
		if line == "" {
			continue
		}
		line = scrubSecretsInLine(line)
		level := "info"
		switch {
		case strings.HasPrefix(line, "ERROR") || strings.HasPrefix(line, "FATAL") ||
			strings.Contains(line, "PANIC:"):
			level = "error"
		case strings.HasPrefix(line, "WARN") || strings.HasPrefix(line, "WARNING"):
			level = "warn"
		}
		emit(level, line)
	}
}

// runL1 dispatches `wal-g wal-verify integrity` to the cluster's primary
// agent and waits for the command ack — the same dispatch/poll contract the
// backup worker uses. L1 never produces an attestation.
func (w *VerificationWorker) runL1(ctx context.Context, id, clusterID, backupID uuid.UUID) error {
	start := time.Now()
	vlog := func(level, line string) { appendVerifyLog(w.Pool, w.Bus, id, "provision", level, line) }

	if w.Dispatcher == nil {
		return w.failRun(ctx, id, "L1", nil, "dispatcher unavailable: cannot reach the cluster's agent for wal-verify")
	}
	var agentID uuid.UUID
	if err := w.Pool.QueryRow(ctx, `
		SELECT id FROM agents
		WHERE cluster_id = $1 AND role = 'primary' AND revoked_at IS NULL
		ORDER BY enrolled_at DESC LIMIT 1`, clusterID,
	).Scan(&agentID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return w.failRun(ctx, id, "L1", nil, "no primary agent enrolled for cluster: L1 integrity runs wal-g wal-verify on the agent host")
		}
		return fmt.Errorf("find agent: %w", err)
	}

	cmdID := uuid.New()
	vlog("info", fmt.Sprintf("dispatching wal-g wal-verify integrity to primary agent %s", agentID))
	if err := w.Dispatcher.Enqueue(ctx, pgbcagents.Command{
		ID:      cmdID,
		AgentID: agentID,
		Kind:    "verify-l1",
		Payload: map[string]any{"run_id": id.String(), "backup_id": backupID.String()},
	}); err != nil {
		return w.failRun(ctx, id, "L1", nil, "dispatch verify-l1: "+err.Error())
	}

	deadline := time.Now().Add(ackTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		var status string
		var errMsg *string
		if err := w.Pool.QueryRow(ctx,
			`SELECT status, error_message FROM agent_commands WHERE id=$1`, cmdID,
		).Scan(&status, &errMsg); err != nil {
			continue
		}
		switch status {
		case "acked":
			elapsed := int(time.Since(start).Seconds())
			vlog("success", fmt.Sprintf("wal-verify integrity ok (%ds)", elapsed))
			if err := w.completeWithoutAttestation(ctx, id, elapsed, elapsed, map[string]int{"integrity": elapsed}); err != nil {
				return err
			}
			w.publish("verification.completed", map[string]any{
				"id": id, "level": "L1", "rto_seconds": elapsed, "status": "success",
			})
			return nil
		case "failed":
			msg := "agent reported wal-verify failure"
			if errMsg != nil && *errMsg != "" {
				msg = *errMsg
			}
			return w.failRun(ctx, id, "L1", nil, msg)
		}
	}
	return w.failRun(ctx, id, "L1", nil, fmt.Sprintf("agent did not complete verify-l1 within %s", ackTimeout))
}

// failRun flips the run to failed with an explanatory log line, persisting
// any assertion results gathered before the failure. Returns nil — a failed
// verification is a legitimate terminal outcome, not a retryable job error
// (a river retry would re-run the whole restore against a row that is no
// longer 'running' and no-op anyway).
func (w *VerificationWorker) failRun(_ context.Context, id uuid.UUID, level string, results []domain.AssertionResult, reason string) error {
	// All writes use context.Background(): the river job ctx may already be
	// cancelled (timeout / shutdown) and the row must reflect the failure
	// either way.
	appendVerifyLog(w.Pool, w.Bus, id, "smoke", "error", reason)
	if len(results) > 0 {
		res, _ := json.Marshal(results)
		_, _ = w.Pool.Exec(context.Background(),
			`UPDATE verification_runs SET assertion_results = $2 WHERE id = $1`, id, res)
	}
	store := pgbcverify.NewStore(w.Pool)
	if err := store.Fail(context.Background(), id, reason); err != nil {
		return fmt.Errorf("mark failed (%s): %w", reason, err)
	}
	w.publish("verification.completed", map[string]any{
		"id": id, "level": level, "status": "failed", "error": reason,
	})
	return nil
}

// run is the console-driven L2/L3 pipeline. See the file header for scope.
func (v *RealVerifier) run(ctx context.Context, w *VerificationWorker, id, clusterID, backupID uuid.UUID, level string) error {
	if v.PgbcNetwork != "" {
		dockerapi.AllowNetwork(v.PgbcNetwork)
	}
	short := shortID(id)
	volume := "pgbc-verify-" + short
	sandboxCtr := "pgbc-verify-sandbox-" + short
	labels := func(kind string) map[string]string {
		return map[string]string{"pgbc.kind": kind, "pgbc.run_id": id.String()}
	}
	vlog := func(stage, lvl, line string) { appendVerifyLog(v.Pool, v.Bus, id, stage, lvl, line) }

	start := time.Now()
	breakdown := map[string]int{}
	stageStart := time.Now()
	stageDone := func(name string) {
		breakdown[name] = int(time.Since(stageStart).Seconds())
		stageStart = time.Now()
	}

	// The sandbox is ephemeral: torn down whatever the outcome. The GC
	// sweeper (verify-* aware) is the backstop for a crashed console.
	defer func() {
		_ = v.Docker.RemoveContainer(context.Background(), sandboxCtr, true)
		_ = v.Docker.RemoveVolume(context.Background(), volume, true)
	}()

	// ---- provision ----
	vlog("provision", "info", fmt.Sprintf("level=%s backup=%s sandbox=docker (console-driven)", level, backupID))
	walgEnv, err := resolveWalgEnv(ctx, v.Pool, v.Storage, v.Policies, v.WalgConfigDir, clusterID)
	if err != nil {
		return w.failRun(ctx, id, level, nil, "resolve wal-g env: "+err.Error())
	}
	if err := v.Docker.CreateVolume(ctx, dockerapi.CreateVolumeBody{
		Name: volume, Driver: "local", Labels: labels("verify-sandbox"),
	}); err != nil {
		return w.failRun(ctx, id, level, nil, "create volume: "+err.Error())
	}
	stageDone("provision")

	// ---- restore (wal-g backup-fetch of the pinned backup) ----
	target := v.fetchTarget(ctx, backupID, vlog)
	agentImage := agentImageRef(v.AgentImage)
	vlog("restore", "info", fmt.Sprintf("$ wal-g backup-fetch /sandbox/pgdata %s (image=%s, volume=%s)", target, agentImage, volume))
	fetchID, err := v.Docker.CreateContainer(ctx, "pgbc-verify-fetch-"+short, dockerapi.CreateConfig{
		Image:      agentImage,
		Entrypoint: []string{"wal-g"},
		Cmd:        []string{"backup-fetch", "/sandbox/pgdata", target},
		Env:        envSlice(walgEnv),
		Labels:     labels("verify-fetch"),
		HostConfig: &dockerapi.HostConfig{
			Mounts:      []dockerapi.Mount{{Type: "volume", Source: volume, Target: "/sandbox"}},
			NetworkMode: v.PgbcNetwork,
		},
	})
	if err != nil {
		return w.failRun(ctx, id, level, nil, "create fetch container: "+err.Error())
	}
	if err := v.Docker.StartContainer(ctx, fetchID); err != nil {
		_ = v.Docker.RemoveContainer(context.Background(), fetchID, true)
		return w.failRun(ctx, id, level, nil, "start fetch: "+err.Error())
	}
	exit, err := v.Docker.WaitContainer(ctx, fetchID)
	if err != nil {
		_ = v.Docker.RemoveContainer(context.Background(), fetchID, true)
		return w.failRun(ctx, id, level, nil, "wait fetch: "+err.Error())
	}
	drainContainerLogs(v.Docker, fetchID, func(lvl, line string) { vlog("restore", lvl, line) })
	logs, _ := v.Docker.ContainerLogs(context.Background(), fetchID)
	_ = v.Docker.RemoveContainer(context.Background(), fetchID, true)
	if exit != 0 {
		return w.failRun(ctx, id, level, nil,
			fmt.Sprintf("wal-g backup-fetch exited %d: %s", exit, lastLines(logs, 20)))
	}
	stageDone("restore")

	// ---- replay (boot prep at basebackup checkpoint) ----
	major := majorFromBackupRun(ctx, v.Pool, backupID)
	if major == "" {
		major = majorFromCluster(ctx, v.Pool, clusterID)
	}
	if major == "" {
		major = majorFromVolume(ctx, v.Docker, "pgbc-verify-pgver-"+short, volume)
	}
	sandboxImage := sandboxPGImageForMajor(v.SandboxPGImage, major)
	if sandboxImage == "" {
		return w.failRun(ctx, id, level, nil,
			"sandbox PG image contains {major} placeholder but the PG major version could not be resolved from backup_runs.pg_version / clusters.pg_version / PG_VERSION")
	}
	vlog("replay", "warn", "WAL replay is not performed: sandbox boots at the basebackup checkpoint (pg_resetwal); this run attests basebackup restorability, not WAL-archive continuity")
	if err := v.bootPrep(ctx, id, short, volume, sandboxImage, vlog); err != nil {
		return w.failRun(ctx, id, level, nil, err.Error())
	}
	stageDone("replay")

	// ---- smoke (boot + readiness + sanity queries) ----
	vlog("smoke", "info", fmt.Sprintf("starting sandbox postgres (image=%s)", sandboxImage))
	if _, err := v.Docker.CreateContainer(ctx, sandboxCtr, dockerapi.CreateConfig{
		Image: sandboxImage,
		Env: []string{
			"POSTGRES_HOST_AUTH_METHOD=trust",
			"PGDATA=/sandbox/pgdata",
		},
		Labels: labels("verify-sandbox"),
		HostConfig: &dockerapi.HostConfig{
			Mounts:      []dockerapi.Mount{{Type: "volume", Source: volume, Target: "/sandbox"}},
			NetworkMode: v.PgbcNetwork,
			AutoRemove:  false,
		},
	}); err != nil {
		return w.failRun(ctx, id, level, nil, "create sandbox container: "+err.Error())
	}
	if err := v.Docker.StartContainer(ctx, sandboxCtr); err != nil {
		return w.failRun(ctx, id, level, nil, "start sandbox container: "+err.Error())
	}
	if err := v.waitReady(ctx, sandboxCtr, id); err != nil {
		drainContainerLogs(v.Docker, sandboxCtr, func(lvl, line string) { vlog("smoke", lvl, line) })
		return w.failRun(ctx, id, level, nil, "sandbox postgres never came up: "+err.Error())
	}
	// RTO: wall-clock from job start to a sandbox accepting connections —
	// the number an operator would live through on a real restore.
	rto := int(time.Since(start).Seconds())
	vlog("smoke", "info", fmt.Sprintf("sandbox accepting connections (rto=%ds)", rto))

	for _, chk := range []struct{ name, sql, expect string }{
		{"select-1", "SELECT 1", "1"},
		{"databases-present", "SELECT count(*) > 0 FROM pg_database WHERE NOT datistemplate", "t"},
		{"catalog-readable", "SELECT count(*) > 0 FROM pg_class", "t"},
		{"not-in-recovery", "SELECT NOT pg_is_in_recovery()", "t"},
	} {
		out, err := v.psql(ctx, sandboxCtr, chk.sql)
		if err != nil {
			return w.failRun(ctx, id, level, nil, fmt.Sprintf("smoke check %s: %v", chk.name, err))
		}
		if out != chk.expect {
			return w.failRun(ctx, id, level, nil, fmt.Sprintf("smoke check %s: got %q, want %q", chk.name, out, chk.expect))
		}
		vlog("smoke", "info", fmt.Sprintf("smoke check %s: ok", chk.name))
	}
	stageDone("smoke")

	// ---- assertions (L3) ----
	results := []domain.AssertionResult{}
	if level == "L3" {
		var criticalFailures []string
		results, criticalFailures, err = v.runAssertions(ctx, clusterID, level, sandboxCtr, vlog)
		if err != nil {
			return w.failRun(ctx, id, level, results, "run assertions: "+err.Error())
		}
		if len(criticalFailures) > 0 {
			return w.failRun(ctx, id, level, results,
				"critical assertion(s) failed: "+strings.Join(criticalFailures, ", "))
		}
	}

	// ---- complete + attest (canonical signer path) ----
	durSec := int(time.Since(start).Seconds())
	vlog("smoke", "success", fmt.Sprintf("verification complete (rto=%ds, duration=%ds)", rto, durSec))
	store := pgbcverify.NewStore(v.Pool)
	if w.Seal == nil {
		return w.completeNoAttestationPublishWithResults(ctx, id, level, rto, durSec, breakdown, results, "seal manager not configured")
	}
	key, err := pgbcverify.LoadOrCreateSigningKey(ctx, v.Pool, w.Seal)
	if err != nil {
		return w.completeNoAttestationPublishWithResults(ctx, id, level, rto, durSec, breakdown, results, err.Error())
	}
	if _, err := store.Complete(ctx, id, rto, breakdown, results, key.Private, key.ID); err != nil {
		return fmt.Errorf("complete+sign: %w", err)
	}
	w.publish("verification.completed", map[string]any{
		"id": id, "level": level, "rto_seconds": rto, "status": "success",
	})
	return nil
}

// realWalgBackupNameRE matches the labels wal-g actually produces: `base_`
// + the 24-hex WAL segment file name, with an optional `_D_<parent>` delta
// suffix. The backup worker's ack-time placeholder (`base_` + LSN with the
// slash swapped for an underscore, e.g. `base_1_62000000`) deliberately
// fails this — feeding it to backup-fetch guarantees a "Backup does not
// exist" failure against the real archive.
var realWalgBackupNameRE = regexp.MustCompile(`^base_[0-9A-F]{24}(_D_[0-9A-F]{24})?$`)

// fetchTarget maps the run's pinned backup to the wal-g backup-fetch label.
// backup_runs.walg_backup_name is authoritative when the agent reported a
// real wal-g label; a missing OR synthesized/malformed name falls back to
// LATEST and says so loudly — the run then verifies the latest basebackup
// in the archive, which may be newer than the pinned row.
func (v *RealVerifier) fetchTarget(ctx context.Context, backupID uuid.UUID, vlog func(stage, lvl, line string)) string {
	var name string
	_ = v.Pool.QueryRow(ctx,
		`SELECT COALESCE(walg_backup_name, '') FROM backup_runs WHERE id = $1`, backupID,
	).Scan(&name)
	if realWalgBackupNameRE.MatchString(name) {
		return name
	}
	vlog("restore", "warn", fmt.Sprintf(
		"backup %s has no usable wal-g backup label (walg_backup_name=%q is missing or not a wal-g-produced name); fetching LATEST basebackup instead — the verified artifact may be newer than the pinned backup row", backupID, name))
	return "LATEST"
}

// bootPrep finalises the fetched datadir so the sandbox postgres can boot:
// pg_resetwal at the basebackup checkpoint, trust-based pg_hba for the smoke
// checks, and a minimal postgresql.conf when wal-g didn't restore one. Same
// recipe as the restore worker's applyPITRConfig (see its comments for the
// security rationale on the hba CIDRs).
func (v *RealVerifier) bootPrep(ctx context.Context, id uuid.UUID, short, volume, sandboxImage string, vlog func(stage, lvl, line string)) error {
	cmd := "mkdir -p /sandbox/pgdata/pg_wal/archive_status"
	cmd += " && chown -R postgres:postgres /sandbox/pgdata && chmod 700 /sandbox/pgdata"
	cmd += ` && su postgres -c "pg_resetwal -f /sandbox/pgdata"`
	cmd += " && rm -f /sandbox/pgdata/backup_label /sandbox/pgdata/backup_label.old"
	hbaHostRules := "host  all all 127.0.0.1/32 trust\\nhost  all all ::1/128      trust\\n" +
		"host  all all 10.0.0.0/8   trust\\nhost  all all 172.16.0.0/12 trust\\nhost  all all 192.168.0.0/16 trust\\n"
	cmd += ` && printf 'local all all trust\n` + hbaHostRules + `' > /sandbox/pgdata/pg_hba.conf`
	cmd += " && chown postgres:postgres /sandbox/pgdata/pg_hba.conf && chmod 600 /sandbox/pgdata/pg_hba.conf"
	cmd += ` && [ -f /sandbox/pgdata/postgresql.conf ] || printf "listen_addresses = '*'\nport = 5432\n" > /sandbox/pgdata/postgresql.conf`
	cmd += " && chown postgres:postgres /sandbox/pgdata/postgresql.conf && chmod 600 /sandbox/pgdata/postgresql.conf"

	ctrID, err := v.Docker.CreateContainer(ctx, "pgbc-verify-prep-"+short, dockerapi.CreateConfig{
		Image:      sandboxImage,
		Entrypoint: []string{"sh", "-c"},
		Cmd:        []string{cmd},
		Labels:     map[string]string{"pgbc.kind": "verify-fetch", "pgbc.run_id": id.String()},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{Type: "volume", Source: volume, Target: "/sandbox"}},
		},
	})
	if err != nil {
		return fmt.Errorf("create boot-prep container: %w", err)
	}
	defer v.Docker.RemoveContainer(context.Background(), ctrID, true) //nolint:errcheck
	if err := v.Docker.StartContainer(ctx, ctrID); err != nil {
		return fmt.Errorf("start boot-prep container: %w", err)
	}
	exit, err := v.Docker.WaitContainer(ctx, ctrID)
	if err != nil {
		return fmt.Errorf("wait boot-prep container: %w", err)
	}
	drainContainerLogs(v.Docker, ctrID, func(lvl, line string) { vlog("replay", lvl, line) })
	if exit != 0 {
		logs, _ := v.Docker.ContainerLogs(context.Background(), ctrID)
		return fmt.Errorf("pg_resetwal boot-prep exited %d: %s", exit, lastLines(logs, 10))
	}
	return nil
}

// waitReady polls pg_isready inside the sandbox container, logging attempts
// into the run's log lines.
func (v *RealVerifier) waitReady(ctx context.Context, name string, runID uuid.UUID) error {
	deadline := time.Now().Add(verifyReadyTimeout)
	attempt := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		attempt++
		res, err := v.Docker.Exec(ctx, name, dockerapi.ExecConfig{
			Cmd:  []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"},
			User: "postgres",
		})
		if err == nil && res.ExitCode == 0 {
			appendVerifyLog(v.Pool, v.Bus, runID, "smoke", "info",
				fmt.Sprintf("pg_isready: accepting connections (attempt %d)", attempt))
			return nil
		}
		if attempt%5 == 0 {
			appendVerifyLog(v.Pool, v.Bus, runID, "smoke", "info",
				fmt.Sprintf("pg_isready: not yet (attempt %d)", attempt))
		}
	}
	return errors.New("timed out waiting for pg_isready")
}

// psql runs one statement inside the sandbox container and returns the
// trimmed -At output. default_transaction_read_only is forced as a backstop
// behind the IsReadOnly gate — even a query the denylist missed cannot
// mutate the restored data the smoke checks are about to attest.
func (v *RealVerifier) psql(ctx context.Context, container, sql string) (string, error) {
	res, err := v.Docker.Exec(ctx, container, dockerapi.ExecConfig{
		Cmd:  []string{"psql", "-U", "postgres", "-X", "-A", "-t", "-c", sql},
		User: "postgres",
		Env:  []string{"PGOPTIONS=-c default_transaction_read_only=on"},
	})
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(res.Output)
	if res.ExitCode != 0 {
		return out, fmt.Errorf("psql exited %d: %s", res.ExitCode, out)
	}
	return out, nil
}

// runAssertions executes the cluster's enabled assertions for this level
// against the sandbox. Returns the per-assertion results and the names of
// failed critical assertions (which fail the run); important/info failures
// are recorded but do not flip the run red.
func (v *RealVerifier) runAssertions(ctx context.Context, clusterID uuid.UUID, level, container string, vlog func(stage, lvl, line string)) ([]domain.AssertionResult, []string, error) {
	rows, err := v.Pool.Query(ctx, `
		SELECT name, sql, expected::text, severity FROM verification_assertions
		WHERE cluster_id = $1 AND enabled AND levels @> to_jsonb(ARRAY[$2::text])
		ORDER BY name`, clusterID, level)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type assertion struct{ name, sql, expected, severity string }
	var asserts []assertion
	for rows.Next() {
		var a assertion
		if err := rows.Scan(&a.name, &a.sql, &a.expected, &a.severity); err != nil {
			return nil, nil, err
		}
		asserts = append(asserts, a)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(asserts) == 0 {
		vlog("smoke", "info", "no enabled assertions configured for "+level)
		return []domain.AssertionResult{}, nil, nil
	}

	results := make([]domain.AssertionResult, 0, len(asserts))
	var critical []string
	for _, a := range asserts {
		r := domain.AssertionResult{Name: a.name, SQL: a.sql, Expected: normalizeExpected(a.expected)}
		switch {
		case !pgbcverify.IsReadOnly(a.sql):
			r.Actual = "rejected: not a single read-only statement"
		default:
			out, qerr := v.psql(ctx, container, a.sql)
			if qerr != nil {
				r.Actual = "error: " + qerr.Error()
			} else {
				r.Actual = out
				r.Passed = out == r.Expected
			}
		}
		lvl := "success"
		if !r.Passed {
			lvl = "error"
			if a.severity != "critical" {
				lvl = "warn"
			}
		}
		vlog("smoke", lvl, fmt.Sprintf("assertion %s (%s): passed=%v expected=%q actual=%q",
			a.name, a.severity, r.Passed, r.Expected, truncate(r.Actual, 200)))
		if !r.Passed && a.severity == "critical" {
			critical = append(critical, a.name)
		}
		results = append(results, r)
	}
	return results, critical, nil
}

// completeNoAttestationPublishWithResults mirrors
// completeNoAttestationPublish but also persists assertion results (the
// simulator variant never has any).
func (w *VerificationWorker) completeNoAttestationPublishWithResults(ctx context.Context, id uuid.UUID, level string, rtoSec, durSec int, breakdown map[string]int, results []domain.AssertionResult, attErr string) error {
	if len(results) > 0 {
		res, _ := json.Marshal(results)
		_, _ = w.Pool.Exec(ctx, `UPDATE verification_runs SET assertion_results = $2 WHERE id = $1`, id, res)
	}
	return w.completeNoAttestationPublish(ctx, id, level, rtoSec, durSec, breakdown, attErr)
}

// normalizeExpected unwraps a JSONB scalar's text form: `"42"` → `42`. The
// expected column is JSONB; operators almost always store the scalar the
// query returns, which serialises with surrounding quotes.
func normalizeExpected(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var u string
		if json.Unmarshal([]byte(s), &u) == nil {
			return u
		}
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "… (" + strconv.Itoa(len(s)) + " bytes)"
}
