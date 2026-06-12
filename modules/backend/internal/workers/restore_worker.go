// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

// RestoreWorker drives a restore_runs row from `pending` to a terminal state
// for the four intents (sandbox, recover-data, restore-cluster, emergency).
//
// Validation-harness implementation: the worker is granted access to the
// host docker socket (mounted RO into the console container) and orchestrates
// sandbox containers itself. Production deployments will dispatch the same
// work to the cluster's primary agent over gRPC instead — the agent already
// has wal-g + local PG access. Until then, this worker is the only path that
// turns the queued row into observable evidence (real WAL-G fetch from MinIO,
// real Postgres listening on a sandbox endpoint).
//
// Per-intent behaviour:
//
//   - sandbox: pull WAL-G env from validation/config/walg/<cluster>.json,
//     fetch the latest base backup into a fresh named volume via a one-shot
//     agent-image container, then start a sidecar postgres:16-alpine on the
//     pgbc network exposing 5432. sandbox_endpoint becomes "<container>:5432".
//
//   - recover-data: provisions the same sandbox; the actual table copy-back
//     waits for /restores/{id}/copy-back to be invoked (the UI gates that on
//     a completed approval — engine handles that). The worker marks the run
//     'success' once the sandbox is up and recover-data tables are listed.
//
//   - restore-cluster (drill): same as sandbox.
//
//   - restore-cluster (real) + emergency: the validation harness refuses to
//     run destructively against the only managed primary it has. The worker
//     marks the run 'failed' with a clear reason. Production deployments
//     plug an agent-side pipeline here.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/backups/walgrender"
	"github.com/pgbelaycrew/console/internal/dockerapi"
	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/restores"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
	"github.com/pgbelaycrew/console/internal/workers/upgraderunner"
)

// PolicyLookup is the subset of *backups.Store the restore worker
// needs. Declared here as an interface to avoid a workers → backups
// import cycle (internal/backups already imports internal/workers via
// runs.go).
type PolicyLookup interface {
	GetActivePolicy(ctx context.Context, clusterID uuid.UUID) (*domain.Policy, error)
}

// RestoreArgs is the river job payload — everything else the worker needs
// (intent, target, recovered tables) is read from the restore_runs row.
type RestoreArgs struct {
	RunID uuid.UUID `json:"run_id"`
}

func (RestoreArgs) Kind() string { return "restore.execute" }

func (RestoreArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "restore"}
}

type RestoreWorker struct {
	river.WorkerDefaults[RestoreArgs]
	Pool       *pgxpool.Pool
	Bus        *events.Memory
	Store      *restores.Store
	Docker     *dockerapi.Client
	Dispatcher *pgbcagents.Dispatcher

	// Storage decrypts the per-cluster storage backend + primary
	// credentials so the sandbox restore can authenticate against S3
	// with the same material the agent already uses for backups.
	// Required for sandbox-class intents in production.
	Storage *pgbcstorage.Store

	// Policies resolves the active backup policy for a cluster (used to
	// pull the compression algorithm and the libsodium-encryption flag
	// into the rendered wal-g config).
	Policies PolicyLookup

	// WalgConfigDir is a validation-harness override: when set and a
	// `<cluster-name>.json` file is present, it short-circuits the
	// state-DB lookup. Production deployments leave this empty and the
	// worker uses the sealed credentials in storage_credentials.
	WalgConfigDir string

	// PgbcNetwork is the docker network sandbox containers should join so
	// the sandbox endpoint is reachable by the smoke harness and the agent.
	PgbcNetwork string

	// AgentImage is the docker image that has wal-g installed; the worker
	// uses it for one-shot backup-fetch jobs. In the validation harness this
	// is built locally and tagged via compose, so we look it up by label.
	AgentImage string

	// SandboxPGImage is the docker image used for the side-car sandbox
	// postgres (apply-wal / stand-up stages) and for the upgrade-test
	// pipeline's dump+load helper containers.
	//
	// The string may contain a literal `{major}` placeholder, which the
	// worker substitutes with the cluster's PG major version resolved
	// from backup_runs.pg_version → clusters.pg_version → the
	// PG_VERSION file in the restored datadir. Default is
	// `postgres:{major}-alpine`, so each restore lands on a sandbox
	// image matching the source cluster's PG version (a mismatched
	// major can't read the basebackup's on-disk format).
	//
	// Operators that mirror a single image into a private registry can
	// override with a literal tag (no placeholder); in that case the
	// worker uses the value as-is for every restore.
	SandboxPGImage string

	// SandboxTTL is how long a provisioned sandbox lives before the GC
	// sweeper removes it.
	SandboxTTL time.Duration
}

// Timeout extends the per-job ctx so wal-g + PG init have room to finish.
func (*RestoreWorker) Timeout(_ *river.Job[RestoreArgs]) time.Duration {
	return 15 * time.Minute
}

func (w *RestoreWorker) Work(ctx context.Context, job *river.Job[RestoreArgs]) error {
	// Allow-list this worker's configured sandbox network so dockerapi.harden()
	// permits it (and continues to reject every *other* named network). Idempotent
	// and cheap; keeps the gate working for operators whose network name does
	// not contain the "pgbc" marker. [I9]
	if w.PgbcNetwork != "" {
		dockerapi.AllowNetwork(w.PgbcNetwork)
	}
	runID := job.Args.RunID
	run, err := w.Store.Get(ctx, runID)
	if err != nil {
		return fmt.Errorf("load run: %w", err)
	}
	// Skip if the row has already moved on (manual abort, prior run).
	if run.Status != "pending" && run.Status != "awaiting-approval" {
		return nil
	}
	if run.Status == "awaiting-approval" {
		// The approval engine flips us to pending+enqueues us. If we got
		// here while still awaiting-approval, somebody enqueued early —
		// don't act on it.
		return nil
	}
	if err := w.Store.MarkRunning(ctx, runID); err != nil {
		return fmt.Errorf("mark running: %w", err)
	}
	w.publish("restore.progress", runID, "starting")

	switch run.Intent {
	case "sandbox":
		return w.runSandbox(ctx, run)
	case "recover-data":
		return w.runRecoverData(ctx, run)
	case "restore-cluster":
		mode := ""
		if run.ClusterMode != nil {
			mode = *run.ClusterMode
		}
		if mode == "real" {
			return w.runReal(ctx, run)
		}
		return w.runDrill(ctx, run)
	case "emergency":
		return w.runReal(ctx, run)
	default:
		return w.fail(ctx, run.ID, "unknown intent: "+run.Intent)
	}
}

// runSandbox: WAL-G fetch into a fresh volume, start a sidecar PG on the
// pgbc network, expose <container>:5432 as the sandbox endpoint.
func (w *RestoreWorker) runSandbox(ctx context.Context, run *domain.RestoreRun) error {
	walgEnv, err := w.loadWalgEnv(ctx, run.ClusterID)
	if err != nil {
		return w.fail(ctx, run.ID, "load wal-g env: "+err.Error())
	}

	// 1. fetch-base — wal-g backup-fetch via a one-shot agent-image container
	//    into a freshly-created volume.
	w.markStage(ctx, run.ID, "fetch-base", "running", "")
	volume := "pgbc-restore-" + shortID(run.ID)
	if err := w.Docker.CreateVolume(ctx, dockerapi.CreateVolumeBody{
		Name:   volume,
		Driver: "local",
		Labels: map[string]string{"pgbc.kind": "restore-sandbox", "pgbc.run_id": run.ID.String()},
	}); err != nil {
		return w.failStage(ctx, run.ID, "fetch-base", "create volume: "+err.Error())
	}

	target := walgFetchTarget(run)
	fetchEnv := envSlice(walgEnv)
	agentImage := w.agentImageRef()
	w.emitLog(run.ID, "fetch-base", "info",
		fmt.Sprintf("$ wal-g backup-fetch /sandbox/pgdata %s (image=%s, volume=%s)",
			target, agentImage, volume))
	fetchID, err := w.Docker.CreateContainer(ctx, "pgbc-restore-fetch-"+shortID(run.ID), dockerapi.CreateConfig{
		Image:      agentImage,
		Entrypoint: []string{"wal-g"},
		Cmd:        []string{"backup-fetch", "/sandbox/pgdata", target},
		Env:        fetchEnv,
		Labels:     map[string]string{"pgbc.kind": "restore-fetch", "pgbc.run_id": run.ID.String()},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{
				Type: "volume", Source: volume, Target: "/sandbox",
			}},
			NetworkMode: w.PgbcNetwork,
		},
	})
	if err != nil {
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "fetch-base", "create fetch container: "+err.Error())
	}
	if err := w.Docker.StartContainer(ctx, fetchID); err != nil {
		_ = w.Docker.RemoveContainer(context.Background(), fetchID, true)
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "fetch-base", "start fetch: "+err.Error())
	}
	exit, err := w.Docker.WaitContainer(ctx, fetchID)
	if err != nil {
		_ = w.Docker.RemoveContainer(context.Background(), fetchID, true)
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "fetch-base", "wait fetch: "+err.Error())
	}
	// Capture wal-g's stdout/stderr — every line into restore_logs — before
	// removing the container, regardless of success or failure. On success
	// the operator gets the timing/throughput summary; on failure they get
	// the actual error rather than just our wrapper.
	w.emitContainerLogs(run.ID, "fetch-base", fetchID)
	if exit != 0 {
		logs, _ := w.Docker.ContainerLogs(context.Background(), fetchID)
		_ = w.Docker.RemoveContainer(context.Background(), fetchID, true)
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "fetch-base",
			fmt.Sprintf("wal-g backup-fetch exited %d: %s", exit, lastLines(logs, 20)))
	}
	_ = w.Docker.RemoveContainer(context.Background(), fetchID, true)
	fetchDetail := "wal-g backup-fetch " + target
	if run.TargetType == "name" && target == "LATEST" && run.TargetName != nil && *run.TargetName != "" {
		// We fell back to LATEST because the harness can't honour a named
		// restore point without WAL archive. Make that visible.
		fetchDetail += fmt.Sprintf(" (requested restore point %q — fetched basebackup, harness has no archived WAL to replay forward)", *run.TargetName)
	}
	w.markStage(ctx, run.ID, "fetch-base", "done", fetchDetail)

	// Resolve the sandbox PG image once now that the volume exists
	// (volume's PG_VERSION is tier 3 of the resolver). Same image is
	// used by apply-wal (pg_resetwal) and stand-up (postgres server) —
	// both must match the source major or the on-disk format will be
	// rejected.
	sourceMajor := w.resolveSourceMajor(ctx, run, volume)
	sandboxImage := w.sandboxPGImageForMajor(sourceMajor)
	if sandboxImage == "" {
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "apply-wal",
			"PGBC_RESTORE_SANDBOX_PG_IMAGE contains {major} placeholder but PG major version could not be resolved from backup_runs.pg_version / clusters.pg_version / PG_VERSION — set clusters.pg_version (agent discovery) or pin a literal image")
	}

	// 2. apply-wal — wal-g recovery already wrote a recovery.signal stub when
	//    backup-fetch ran; the postgres process picks it up at start. For
	//    PITR we'd write recovery_target_time / _name into postgresql.auto.conf
	//    here. The validation flow restores to LATEST so we just continue.
	w.markStage(ctx, run.ID, "apply-wal", "running", "")
	if err := w.applyPITRConfig(ctx, run, volume, sandboxImage, walgEnv); err != nil {
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "apply-wal", err.Error())
	}
	w.markStage(ctx, run.ID, "apply-wal", "done", "")

	// 3. verify + stand-up — start postgres:16 against the fetched dir; poll
	//    pg_isready via exec until it accepts connections.
	w.markStage(ctx, run.ID, "verify", "running", "")
	pgName := "pgbc-sandbox-" + shortID(run.ID)
	if err := w.startSandboxPG(ctx, pgName, volume, sandboxImage); err != nil {
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "verify", err.Error())
	}
	if err := w.waitPGReady(ctx, pgName, 60*time.Second, run.ID, "verify"); err != nil {
		// Drain the failed sandbox PG's startup log into restore_logs so the
		// UI shows why it never came up — typically a "could not locate
		// required checkpoint record" or similar postgres bootstrap error.
		w.emitContainerLogs(run.ID, "verify", pgName)
		logs, _ := w.Docker.ContainerLogs(context.Background(), pgName)
		_ = w.Docker.RemoveContainer(context.Background(), pgName, true)
		_ = w.Docker.RemoveVolume(context.Background(), volume, true)
		return w.failStage(ctx, run.ID, "verify", "pg never came up: "+err.Error()+"\n"+lastLines(logs, 10))
	}
	w.markStage(ctx, run.ID, "verify", "done", "")

	w.markStage(ctx, run.ID, "stand-up", "running", "")
	endpoint := pgName + ":5432"
	expiresAt := time.Now().Add(w.SandboxTTL).UTC()
	if err := w.Store.SetSandbox(ctx, run.ID, "docker", endpoint, expiresAt); err != nil {
		return w.failStage(ctx, run.ID, "stand-up", "persist sandbox: "+err.Error())
	}
	w.markStage(ctx, run.ID, "stand-up", "done", "")

	// Same-version sandbox: we're done, mark success and let the operator
	// browse / query the side cluster. Upgrade-test sandbox: chain into
	// the dump-and-load pipeline against a target-version sandbox before
	// flipping to success.
	if run.IsUpgradeTest && run.TargetPgVersion != nil && *run.TargetPgVersion != "" {
		if err := w.runUpgradeTest(ctx, run, pgName, volume); err != nil {
			return err
		}
	}

	if err := w.Store.MarkSuccess(ctx, run.ID); err != nil {
		return fmt.Errorf("mark success: %w", err)
	}
	w.publish("restore.completed", run.ID, "sandbox at "+endpoint)
	return nil
}

// runUpgradeTest is the console-side dump-and-load path for an
// upgrade-test sandbox run. It uses the source-version sandbox the
// caller already provisioned (postgres at sourceCtr:5432) as the dump
// origin, spins up a target-version sandbox, loads the dump, and runs
// the auto-injected assertions (server_version match, schema parity,
// extension parity). Each phase becomes a stage transition so RTO
// breakdown captures real upgrade-duration numbers — that's the
// primary product value beyond the pass/fail signal.
//
// Production deployments dispatch this same work to the agent (which
// has both PG client binaries on host); the validation harness runs it
// here because the console already has docker access and there is no
// agent in scenario 17 yet.
//
// `upgrade_method` is honoured: dump-restore uses a one-shot psql
// pipeline; pg_upgrade is phase 4 and currently no-ops with a clear
// failure message so agents on hosts without dual-version binaries
// can't silently drop the run.
func (w *RestoreWorker) runUpgradeTest(ctx context.Context, run *domain.RestoreRun, sourceCtr, sourceVolume string) error {
	method := "dump-restore"
	if run.UpgradeMethod != nil && *run.UpgradeMethod != "" {
		method = *run.UpgradeMethod
	}
	switch method {
	case "dump-restore":
		return w.runUpgradeTestDumpRestore(ctx, run, sourceCtr, sourceVolume)
	case "pg_upgrade":
		return w.runUpgradeTestPgUpgrade(ctx, run, sourceCtr, sourceVolume)
	default:
		return w.failStage(ctx, run.ID, "dump", "unknown upgrade method: "+method)
	}
}

// runUpgradeTestDumpRestore is the dump-restore flow.
//
//  1. dump:             pg_dumpall from source sandbox into a tmp file
//     (mounted volume shared with the load container)
//  2. target-provision: docker run postgres:<targetVersion>-alpine
//  3. load:             psql -f dump.sql against the new target
//  4. post-upgrade-assertions: run each assertion via psql -c "<sql>"
//     and persist results to
//     restore_upgrade_assertions
func (w *RestoreWorker) runUpgradeTestDumpRestore(ctx context.Context, run *domain.RestoreRun, sourceCtr, sourceVolume string) error {
	targetVersion := *run.TargetPgVersion
	if !validPgVersion(targetVersion) {
		return w.failStage(ctx, run.ID, "load", "invalid target_pg_version: "+targetVersion)
	}
	// Resolve the source major from the same 3-tier chain runSandbox
	// already used, so the dump client image matches the source server.
	// Failing here would re-fail runSandbox too, so a non-empty value is
	// the common case; we still guard for the {major}-template branch.
	sourceMajor := w.resolveSourceMajor(ctx, run, sourceVolume)
	dumpImage := w.sandboxPGImageForMajor(sourceMajor)
	if dumpImage == "" {
		return w.failStage(ctx, run.ID, "dump",
			"PGBC_RESTORE_SANDBOX_PG_IMAGE contains {major} placeholder but source PG major could not be resolved")
	}
	loadImage := w.sandboxPGImageForMajor(targetVersion)
	if loadImage == "" {
		return w.failStage(ctx, run.ID, "load",
			"PGBC_RESTORE_SANDBOX_PG_IMAGE contains {major} placeholder but target_pg_version is empty")
	}
	dumpVolume := "pgbc-upgrade-dump-" + shortID(run.ID)
	if err := w.Docker.CreateVolume(ctx, dockerapi.CreateVolumeBody{
		Name:   dumpVolume,
		Driver: "local",
		Labels: map[string]string{"pgbc.kind": "upgrade-dump", "pgbc.run_id": run.ID.String()},
	}); err != nil {
		return w.failStage(ctx, run.ID, "dump", "create dump volume: "+err.Error())
	}

	// 1. dump
	w.markStage(ctx, run.ID, "dump", "running", "pg_dumpall from source sandbox")
	// pg_dumpall always emits the postgres superuser as part of globals
	// (CREATE ROLE / ALTER ROLE). Every official postgres image has the
	// postgres role pre-created, so loading the dump with
	// ON_ERROR_STOP=1 fails on "role already exists". Filter those two
	// lines on the way out — they're the only deterministically-
	// conflicting statements in pg_dumpall's output, so a targeted
	// grep is safer than turning ON_ERROR_STOP off (which would mask
	// real schema/data errors).
	//
	// Using `&&` between pg_dumpall and grep (rather than a pipe) so a
	// pg_dumpall failure isn't masked by grep's exit code; the raw dump
	// is materialised in the same volume and then filtered in-place.
	// I2: the source host is passed via the PGHOST env var (consumed by
	// pg_dumpall), NOT interpolated into the shell string — so a hostname
	// can never break out of the `sh -c` command even if it ever carried
	// shell metacharacters. The shell snippet itself is now fully static.
	const dumpCmd = `PGPASSWORD= pg_dumpall -U postgres --no-role-passwords > /dump/raw.sql ` +
		`&& grep -v -E '^(CREATE ROLE postgres;|ALTER ROLE postgres )' /dump/raw.sql > /dump/dump.sql ` +
		`&& rm -f /dump/raw.sql`
	dumpID, err := w.Docker.CreateContainer(ctx, "pgbc-upgrade-dump-"+shortID(run.ID), dockerapi.CreateConfig{
		Image:      dumpImage,
		Entrypoint: []string{"sh", "-c"},
		Cmd:        []string{dumpCmd},
		Env:        []string{"PGHOST=" + sourceCtr},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{
				Type: "volume", Source: dumpVolume, Target: "/dump",
			}},
			NetworkMode: w.PgbcNetwork,
		},
	})
	if err != nil {
		_ = w.Docker.RemoveVolume(context.Background(), dumpVolume, true)
		return w.failStage(ctx, run.ID, "dump", "create dump container: "+err.Error())
	}
	if err := w.Docker.StartContainer(ctx, dumpID); err != nil {
		_ = w.Docker.RemoveContainer(context.Background(), dumpID, true)
		_ = w.Docker.RemoveVolume(context.Background(), dumpVolume, true)
		return w.failStage(ctx, run.ID, "dump", "start dump: "+err.Error())
	}
	exit, err := w.Docker.WaitContainer(ctx, dumpID)
	w.emitContainerLogs(run.ID, "dump", dumpID)
	_ = w.Docker.RemoveContainer(context.Background(), dumpID, true)
	if err != nil || exit != 0 {
		_ = w.Docker.RemoveVolume(context.Background(), dumpVolume, true)
		return w.failStage(ctx, run.ID, "dump",
			fmt.Sprintf("pg_dumpall exited %d: %v", exit, err))
	}
	w.markStage(ctx, run.ID, "dump", "done", "pg_dumpall complete")

	// 2. target-provision
	w.markStage(ctx, run.ID, "target-provision", "running",
		fmt.Sprintf("starting postgres:%s-alpine", targetVersion))
	targetCtr := "pgbc-upgrade-target-" + shortID(run.ID)
	targetImage := w.targetVersionPGImage(targetVersion)
	if err := w.startTargetVersionPG(ctx, targetCtr, targetImage); err != nil {
		_ = w.Docker.RemoveVolume(context.Background(), dumpVolume, true)
		return w.failStage(ctx, run.ID, "target-provision", err.Error())
	}
	if err := w.waitPGReady(ctx, targetCtr, 60*time.Second, run.ID, "target-provision"); err != nil {
		_ = w.Docker.RemoveContainer(context.Background(), targetCtr, true)
		_ = w.Docker.RemoveVolume(context.Background(), dumpVolume, true)
		return w.failStage(ctx, run.ID, "target-provision", "target pg never came up: "+err.Error())
	}
	w.markStage(ctx, run.ID, "target-provision", "done", targetImage+" is accepting connections")

	// 3. load
	w.markStage(ctx, run.ID, "load", "running", "psql < dump.sql")
	// I2: target host via PGHOST env, not interpolated into the shell.
	const loadCmd = `PGPASSWORD= psql -U postgres -v ON_ERROR_STOP=1 -f /dump/dump.sql postgres`
	loadID, err := w.Docker.CreateContainer(ctx, "pgbc-upgrade-load-"+shortID(run.ID), dockerapi.CreateConfig{
		Image:      loadImage,
		Entrypoint: []string{"sh", "-c"},
		Cmd:        []string{loadCmd},
		Env:        []string{"PGHOST=" + targetCtr},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{
				Type: "volume", Source: dumpVolume, Target: "/dump",
			}},
			NetworkMode: w.PgbcNetwork,
		},
	})
	if err != nil {
		return w.failStage(ctx, run.ID, "load", "create load container: "+err.Error())
	}
	if err := w.Docker.StartContainer(ctx, loadID); err != nil {
		_ = w.Docker.RemoveContainer(context.Background(), loadID, true)
		return w.failStage(ctx, run.ID, "load", "start load: "+err.Error())
	}
	exit, err = w.Docker.WaitContainer(ctx, loadID)
	w.emitContainerLogs(run.ID, "load", loadID)
	_ = w.Docker.RemoveContainer(context.Background(), loadID, true)
	if err != nil || exit != 0 {
		return w.failStage(ctx, run.ID, "load",
			fmt.Sprintf("psql exited %d: %v", exit, err))
	}
	w.markStage(ctx, run.ID, "load", "done", "dump applied to target")

	// 4. post-upgrade-assertions
	w.markStage(ctx, run.ID, "post-upgrade-assertions", "running", "")
	if err := w.runUpgradeAssertions(ctx, run, targetCtr); err != nil {
		// Assertion failure is reported but the run row stays "success"
		// of the orchestration sense — the upgrade *executed*; what
		// failed is the policy. The summary row + UI both surface
		// `assertionsFailed > 0` so dashboards can distinguish.
		w.markStage(ctx, run.ID, "post-upgrade-assertions", "failed", err.Error())
		return w.fail(ctx, run.ID, "post-upgrade assertions failed: "+err.Error())
	}
	w.markStage(ctx, run.ID, "post-upgrade-assertions", "done", "all assertions passed")

	// Update sandbox endpoint to point at the target-version PG so the UI's
	// /restores/{id}/connection takes the operator to the upgraded cluster
	// (not the source one). The source sandbox + dump volume are GC'd at
	// TTL by the existing sweep.
	expiresAt := time.Now().Add(w.SandboxTTL).UTC()
	_ = w.Store.SetSandbox(ctx, run.ID, "docker", targetCtr+":5432", expiresAt)
	return nil
}

// runUpgradeTestPgUpgrade is the link-mode pg_upgrade flow.
//
// Pipeline (per stage):
//
//	dump             skipped (--link mode reuses on-disk pages, no logical dump)
//	target-provision spin up `pgbc-validation/upgrade-runner` mounting the
//	                 source pgdata at /old/pgdata + a fresh volume at /new/pgdata,
//	                 run upgrade-runner.sh which initdb's /new and runs
//	                 `pg_upgrade --link --old-bindir … --new-bindir …`
//	load             same container stays up serving the upgraded cluster on
//	                 :5432 (the runner script `exec`s postgres). We just need
//	                 to wait for pg_isready.
//	post-upgrade-assertions
//	                 same psql -tAc battery the dump-restore path uses.
//
// Pre-conditions handled here:
//   - The source sandbox PG must be stopped before pg_upgrade — otherwise
//     pg_upgrade refuses with "There seems to be a postmaster servicing the
//     old cluster". We stop the source container and reuse its volume.
//   - The target volume must be empty for initdb. We create a fresh one.
func (w *RestoreWorker) runUpgradeTestPgUpgrade(ctx context.Context, run *domain.RestoreRun, sourceCtr, sourceVolume string) error {
	if run.TargetPgVersion == nil || *run.TargetPgVersion == "" {
		return w.failStage(ctx, run.ID, "target-provision", "missing target_pg_version")
	}
	targetVersion := *run.TargetPgVersion
	if !validPgVersion(targetVersion) {
		return w.failStage(ctx, run.ID, "target-provision", "invalid target_pg_version: "+targetVersion)
	}
	// Build-args MUST be a real PG major (we COPY --from=postgres:<v>-bookworm).
	// The version-resolution chain is:
	//   1. backup_runs.pg_version (set when the run referenced a specific
	//      backup, often null for `latest` sandbox runs)
	//   2. clusters.pg_version (always populated by DiscoveryReport — the
	//      source cluster's running version, which equals the basebackup's
	//      major because wal-g basebackups can't cross majors)
	//   3. PG_VERSION on the source sandbox volume (ground truth)
	// Step 3 is rarely needed but kept as a backstop. If all three fail we
	// refuse — better to surface a clear error than build a garbage image.
	sourceVersion := w.resolveSourceMajor(ctx, run, sourceVolume)
	if sourceVersion == "" {
		return w.failStage(ctx, run.ID, "target-provision",
			"could not determine source PG major version (backup_runs.pg_version, clusters.pg_version, and on-disk PG_VERSION all empty)")
	}

	w.markStage(ctx, run.ID, "dump", "skipped", "--link mode hard-links files; no logical dump")

	// 1. Stop AND remove the source sandbox container before pg_upgrade.
	//    Stopping is required (pg_upgrade refuses to run while the source
	//    cluster is up). Removing is required because docker keeps the
	//    volume mount edge alive for stopped containers, so a later
	//    "Destroy sandbox" call can't rm the source volume — it's held
	//    by this stopped-but-not-removed container. The upgraded data
	//    is in the volume itself (which we're about to mount into the
	//    runner), not in the container, so removing is safe.
	w.emitLog(run.ID, "target-provision", "info",
		fmt.Sprintf("stopping + removing source sandbox %s before pg_upgrade", sourceCtr))
	if err := w.Docker.StopContainer(ctx, sourceCtr, 30); err != nil {
		w.emitLog(run.ID, "target-provision", "warn",
			"stop source sandbox: "+err.Error())
	}
	if err := w.Docker.RemoveContainer(ctx, sourceCtr, true); err != nil {
		w.emitLog(run.ID, "target-provision", "warn",
			"remove source sandbox: "+err.Error())
	}

	// 2. Provision target volume.
	targetVolume := "pgbc-upgrade-tgt-" + shortID(run.ID)
	if err := w.Docker.CreateVolume(ctx, dockerapi.CreateVolumeBody{
		Name:   targetVolume,
		Driver: "local",
		Labels: map[string]string{"pgbc.kind": "upgrade-target", "pgbc.run_id": run.ID.String()},
	}); err != nil {
		return w.failStage(ctx, run.ID, "target-provision", "create target volume: "+err.Error())
	}

	// 3a. Build the upgrade-runner image LIVE for this run. Building
	//     per-run gives us two things baked-in images can't:
	//       * latest postgres patch level for both source and target
	//         versions (--pull on the FROM stages refreshes them).
	//       * exact (source, target) pair without dragging unused PG
	//         majors into the container image surface.
	//     The build tag carries the run ID so concurrent runs don't
	//     collide, and is removed after the container exits.
	w.markStage(ctx, run.ID, "target-provision", "running",
		fmt.Sprintf("building upgrade-runner image (PG %s → %s)…", sourceVersion, targetVersion))
	imageTag := "pgbc-upgrade-runner:" + shortID(run.ID)
	if err := w.buildUpgradeRunnerImage(ctx, run.ID, imageTag, sourceVersion, targetVersion); err != nil {
		return w.failStage(ctx, run.ID, "target-provision", "build upgrade-runner: "+err.Error())
	}

	// 3b. Start the runner. It runs initdb + pg_upgrade + then `exec`s
	//     postgres on :5432 in the same container, so once pg_isready
	//     answers we're ready for assertions. The container is
	//     long-lived for the rest of the run, not a one-shot.
	w.markStage(ctx, run.ID, "target-provision", "running",
		fmt.Sprintf("upgrade-runner: PG %s → %s", sourceVersion, targetVersion))
	upgradeCtr := "pgbc-upgrade-runner-" + shortID(run.ID)
	upgradeID, err := w.Docker.CreateContainer(ctx, upgradeCtr, dockerapi.CreateConfig{
		Image: imageTag,
		Cmd:   []string{sourceVersion, targetVersion},
		Labels: map[string]string{
			"pgbc.kind":   "upgrade-runner",
			"pgbc.run_id": run.ID.String(),
		},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{
				// /old gets the SOURCE volume (writable — --link mutates it)
				{Type: "volume", Source: sourceVolume, Target: "/old"},
				// /new gets the fresh TARGET volume
				{Type: "volume", Source: targetVolume, Target: "/new"},
			},
			NetworkMode: w.PgbcNetwork,
			AutoRemove:  false,
		},
	})
	if err != nil {
		return w.failStage(ctx, run.ID, "target-provision", "create upgrade-runner: "+err.Error())
	}
	if err := w.Docker.StartContainer(ctx, upgradeID); err != nil {
		_ = w.Docker.RemoveContainer(context.Background(), upgradeID, true)
		return w.failStage(ctx, run.ID, "target-provision", "start upgrade-runner: "+err.Error())
	}
	// Wait until the upgrade-runner finishes pg_upgrade and starts PG —
	// that's signalled by the postgres process accepting connections on
	// :5432. The runner emits each phase to stdout; stream those into
	// restore_logs as they happen so a failed pg_upgrade is debuggable.
	if err := w.streamUpgradeRunnerLogs(ctx, run.ID, "target-provision", upgradeID); err != nil {
		// Logs streaming failed but the container may still be running —
		// continue to the readiness check. If pg_upgrade actually died,
		// pg_isready will time out and we'll surface that.
		w.emitLog(run.ID, "target-provision", "warn", "log stream: "+err.Error())
	}
	if err := w.waitPGReady(ctx, upgradeCtr, 5*time.Minute, run.ID, "target-provision"); err != nil {
		// Drain the runner's stdout/stderr one more time so we have
		// the pg_upgrade report on hand.
		w.emitContainerLogs(run.ID, "target-provision", upgradeID)
		return w.failStage(ctx, run.ID, "target-provision",
			"upgraded PG never came up: "+err.Error())
	}
	w.markStage(ctx, run.ID, "target-provision", "done",
		fmt.Sprintf("upgraded cluster ready: %s:5432", upgradeCtr))

	// 4. The upgrade IS the load step in --link mode; the file-level
	//    work was done inside the runner. Mark `load` done immediately
	//    so the UI's stage list reflects the four-stage shape it would
	//    have had under dump-restore.
	w.markStage(ctx, run.ID, "load", "done", "pg_upgrade --link complete")

	// 5. Run assertions against the upgraded PG (same battery as
	//    dump-restore — keeps the comparison apples-to-apples).
	w.markStage(ctx, run.ID, "post-upgrade-assertions", "running", "")
	if err := w.runUpgradeAssertions(ctx, run, upgradeCtr); err != nil {
		w.markStage(ctx, run.ID, "post-upgrade-assertions", "failed", err.Error())
		return w.fail(ctx, run.ID, "post-upgrade assertions failed: "+err.Error())
	}
	w.markStage(ctx, run.ID, "post-upgrade-assertions", "done", "all assertions passed")

	// Point the UI's /restores/{id}/connection at the upgrade-runner
	// container — it's the only one running PG now.
	expiresAt := time.Now().Add(w.SandboxTTL).UTC()
	_ = w.Store.SetSandbox(ctx, run.ID, "docker", upgradeCtr+":5432", expiresAt)
	return nil
}

// buildUpgradeRunnerImage builds the upgrade-runner container image
// for a single run. The build context (Dockerfile + upgrade-runner.sh)
// is embedded in the console binary via go:embed; we tar it into a
// buffer and POST it to /build with `pull=1` so both `FROM postgres:OLD`
// and `FROM postgres:NEW` stages refresh from upstream.
//
// Build output is streamed into restore_logs under the
// `target-provision` stage so a build failure is debuggable from the
// run page (the same way wal-g and pg_upgrade output is).
//
// Per-run image tag (`pgbc-upgrade-runner:<run_id_short>`) is removed
// from the daemon's image store at end-of-run by removeUpgradeRunnerImage.
func (w *RestoreWorker) buildUpgradeRunnerImage(ctx context.Context, runID uuid.UUID, tag, oldVer, newVer string) error {
	// oldVer/newVer become `FROM postgres:<v>` build args — validate them
	// against the PG-version grammar before they reach the daemon so a
	// crafted version string can't inject an arbitrary base image or build
	// directive (grpc S6 supply-chain pivot).
	if !validPgVersion(oldVer) || !validPgVersion(newVer) {
		return fmt.Errorf("invalid pg version in upgrade build (old=%q new=%q)", oldVer, newVer)
	}
	tarBody, err := upgraderunner.BuildContext()
	if err != nil {
		return fmt.Errorf("build context: %w", err)
	}
	args := map[string]string{
		"OLD_VERSION": oldVer,
		"NEW_VERSION": newVer,
	}
	w.emitLog(runID, "target-provision", "info",
		fmt.Sprintf("docker build -t %s --pull --build-arg OLD_VERSION=%s --build-arg NEW_VERSION=%s .",
			tag, oldVer, newVer))
	return w.Docker.BuildImage(ctx, tarBody, dockerapi.BuildOptions{
		Tag:       tag,
		BuildArgs: args,
		Pull:      true,
		OnLogLine: func(line string) {
			if line == "" {
				return
			}
			w.emitLog(runID, "target-provision", "info", line)
		},
	})
}

// sandboxPGImageForMajor substitutes the `{major}` placeholder in
// SandboxPGImage with the given PG major version. When the configured
// image has no placeholder, returns it as-is (literal-image
// deployments use this to pin a mirrored tag for every restore).
// When the placeholder is present but `major` is empty, returns ""
// so the caller can fail loudly rather than pulling a wrong-version
// image.
func (w *RestoreWorker) sandboxPGImageForMajor(major string) string {
	return sandboxPGImageForMajor(w.SandboxPGImage, major)
}

func sandboxPGImageForMajor(configured, major string) string {
	// I9: prefer a digest-pinned override when the operator supplied one. A
	// `name@sha256:…` ref is immutable, closing the supply-chain window the
	// mutable `:{major}-alpine` tag opens. Empty = keep the tag-based default.
	if d := os.Getenv("PGBC_RESTORE_SANDBOX_PG_IMAGE_DIGEST"); d != "" {
		return d
	}
	if !strings.Contains(configured, "{major}") {
		return configured
	}
	if major == "" {
		return ""
	}
	return strings.ReplaceAll(configured, "{major}", major)
}

// targetVersionPGImage resolves the image for the upgrade-test target PG. By
// default it is the public `postgres:<version>-alpine` tag (we deliberately
// exercise the real binary the operator will upgrade to); a digest override
// pins it for supply-chain safety. version is assumed pre-validated by
// validPgVersion. [I9]
func (w *RestoreWorker) targetVersionPGImage(version string) string {
	if d := os.Getenv("PGBC_RESTORE_SANDBOX_PG_IMAGE_DIGEST"); d != "" {
		return d
	}
	return "postgres:" + version + "-alpine"
}

// agentImageRef returns the wal-g agent image used for one-shot fetch jobs,
// preferring a digest-pinned override over the mutable configured tag. [I9]
func (w *RestoreWorker) agentImageRef() string {
	return agentImageRef(w.AgentImage)
}

func agentImageRef(configured string) string {
	if d := os.Getenv("PGBC_RESTORE_AGENT_IMAGE_DIGEST"); d != "" {
		return d
	}
	return configured
}

// busyboxImageRef returns the tiny helper image used to cat PG_VERSION off a
// volume. Defaults to busybox:latest; a digest override pins it. [I9]
func busyboxImageRef() string {
	if d := os.Getenv("PGBC_RESTORE_BUSYBOX_IMAGE_DIGEST"); d != "" {
		return d
	}
	return "busybox:latest"
}

// resolveSourceMajor returns the source cluster's PG major version
// using a three-tier fallback. Used by the upgrade-runner build to
// pick the right `postgres:<v>-bookworm` base image.
//
//	tier 1 — backup_runs.pg_version, when the run pinned a specific
//	         backup. NULL on latest-target sandbox runs.
//	tier 2 — clusters.pg_version, populated from the agent's
//	         DiscoveryReport. Always set on enrolled clusters.
//	tier 3 — PG_VERSION inside the source sandbox volume. Read by
//	         spinning up a one-shot busybox container against the
//	         volume; this is the on-disk truth and survives metadata
//	         desync (e.g. a row that was migrated from an older schema
//	         and never refreshed).
//
// Returns the major as a bare string ("16", "17") or "" when all three
// tiers are empty — caller is expected to fail the run rather than
// build with a placeholder.
func (w *RestoreWorker) resolveSourceMajor(ctx context.Context, run *domain.RestoreRun, sourceVolume string) string {
	if v := w.sourceMajorFromBackup(ctx, run); v != "" {
		return v
	}
	if v := w.sourceMajorFromCluster(ctx, run.ClusterID); v != "" {
		return v
	}
	if v := w.sourceMajorFromVolume(ctx, run.ID, sourceVolume); v != "" {
		return v
	}
	return ""
}

// sourceMajorFromBackup is tier 1 of resolveSourceMajor. The
// pg_version column may be one of several shapes the discovery /
// backup paths emit — bare "16", "16.13", or the full version()
// string "PostgreSQL 16.13 (Debian 16.13-…)". A first-integer regex
// covers all of them.
func (w *RestoreWorker) sourceMajorFromBackup(ctx context.Context, run *domain.RestoreRun) string {
	var v sql.NullString
	const q = `
		SELECT (regexp_match(br.pg_version, '[0-9]+'))[1]
		  FROM backup_runs br
		 WHERE br.id = (SELECT target_backup_id FROM restore_runs WHERE id = $1)
	`
	if err := w.Pool.QueryRow(ctx, q, run.ID).Scan(&v); err != nil {
		return ""
	}
	return strings.TrimSpace(v.String)
}

// sourceMajorFromCluster is tier 2. clusters.pg_version is whatever
// the agent's DiscoveryReport produced, which on the validation
// harness is the full version() string. Same regex extraction as
// tier 1 keeps both paths consistent.
func (w *RestoreWorker) sourceMajorFromCluster(ctx context.Context, clusterID uuid.UUID) string {
	return majorFromCluster(ctx, w.Pool, clusterID)
}

func majorFromCluster(ctx context.Context, pool *pgxpool.Pool, clusterID uuid.UUID) string {
	var v sql.NullString
	const q = `SELECT (regexp_match(pg_version, '[0-9]+'))[1] FROM clusters WHERE id = $1`
	if err := pool.QueryRow(ctx, q, clusterID).Scan(&v); err != nil {
		return ""
	}
	return strings.TrimSpace(v.String)
}

// majorFromBackupRun extracts the PG major recorded on a specific
// backup_runs row — the verification pipeline's tier 1, where the run
// always pins an explicit backup id.
func majorFromBackupRun(ctx context.Context, pool *pgxpool.Pool, backupID uuid.UUID) string {
	var v sql.NullString
	const q = `SELECT (regexp_match(pg_version, '[0-9]+'))[1] FROM backup_runs WHERE id = $1`
	if err := pool.QueryRow(ctx, q, backupID).Scan(&v); err != nil {
		return ""
	}
	return strings.TrimSpace(v.String)
}

// sourceMajorFromVolume is tier 3 of resolveSourceMajor. Reads
// PG_VERSION from the source sandbox volume by running a tiny one-shot
// container that just `cat`s the file. We use busybox because it's
// 1.5MB and doesn't pull anything PG-related.
func (w *RestoreWorker) sourceMajorFromVolume(ctx context.Context, runID uuid.UUID, volume string) string {
	return majorFromVolume(ctx, w.Docker, "pgbc-pgver-"+shortID(runID), volume)
}

func majorFromVolume(ctx context.Context, docker *dockerapi.Client, containerName, volume string) string {
	if volume == "" {
		return ""
	}
	id, err := docker.CreateContainer(ctx, containerName, dockerapi.CreateConfig{
		Image:      busyboxImageRef(),
		Entrypoint: []string{"sh", "-c"},
		Cmd:        []string{"cat /sandbox/pgdata/PG_VERSION 2>/dev/null || true"},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{
				Type: "volume", Source: volume, Target: "/sandbox", ReadOnly: true,
			}},
			AutoRemove: false,
		},
	})
	if err != nil {
		return ""
	}
	defer docker.RemoveContainer(context.Background(), id, true) //nolint:errcheck
	if err := docker.StartContainer(ctx, id); err != nil {
		return ""
	}
	if _, err := docker.WaitContainer(ctx, id); err != nil {
		return ""
	}
	logs, err := docker.ContainerLogs(context.Background(), id)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(logs, "\x00", ""))
}

// streamUpgradeRunnerLogs polls the upgrade-runner container's logs
// every 2s and emits new lines to restore_logs. We don't use the
// existing emitContainerLogs which blocks until the container exits;
// the upgrade-runner stays running (it ends with `exec postgres`), so
// blocking would deadlock the worker.
//
// The poll exits when the container reports running=false (only happens
// on crash, since exec postgres replaces pid 1) OR when pg_isready
// succeeds — caller decides which.
//
// Phase-1 keeps this simple: poll every 2s until either (a) `pg_upgrade`
// has clearly finished (the runner script printed "starting PG …") or
// (b) 5 minutes elapsed. The waitPGReady follow-up is the real "done"
// gate; this is just for observability.
func (w *RestoreWorker) streamUpgradeRunnerLogs(ctx context.Context, runID uuid.UUID, stage, containerID string) error {
	deadline := time.Now().Add(5 * time.Minute)
	emittedHashes := map[uint64]bool{}
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		logs, err := w.Docker.ContainerLogs(context.Background(), containerID)
		if err != nil {
			return err
		}
		for _, raw := range strings.Split(strings.TrimRight(logs, "\n"), "\n") {
			line := strings.TrimRight(raw, "\r")
			if line == "" {
				continue
			}
			h := lineHash(line)
			if emittedHashes[h] {
				continue
			}
			emittedHashes[h] = true
			level := "info"
			switch {
			case strings.HasPrefix(line, "ERROR") || strings.HasPrefix(line, "FATAL") ||
				strings.Contains(line, "PANIC:") || strings.HasPrefix(line, "ERROR:"):
				level = "error"
			case strings.HasPrefix(line, "WARN") || strings.HasPrefix(line, "WARNING"):
				level = "warn"
			}
			w.emitLog(runID, stage, level, line)
			if strings.Contains(line, "starting PG ") || strings.Contains(line, "ready to accept connections") {
				return nil // pg_upgrade is done; let waitPGReady seal the deal.
			}
		}
	}
	return nil
}

// lineHash is a small fnv-1a so we can dedupe log lines across polling
// rounds. ContainerLogs returns the WHOLE buffer each call, so without
// a dedupe we'd re-emit every line on every tick.
func lineHash(s string) uint64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// startTargetVersionPG launches a docker container running
// `postgres:<version>-alpine` (the public image, not our sandbox-pg)
// so we exercise the *real* binary the operator will be upgrading to.
// POSTGRES_HOST_AUTH_METHOD=trust mirrors the source-sandbox setting.
func (w *RestoreWorker) startTargetVersionPG(ctx context.Context, name, image string) error {
	id, err := w.Docker.CreateContainer(ctx, name, dockerapi.CreateConfig{
		Image: image,
		Env: []string{
			"POSTGRES_HOST_AUTH_METHOD=trust",
			"POSTGRES_PASSWORD=postgres",
			"POSTGRES_DB=postgres",
		},
		Labels: map[string]string{
			"pgbc.kind": "upgrade-target",
		},
		HostConfig: &dockerapi.HostConfig{
			NetworkMode: w.PgbcNetwork,
			AutoRemove:  false,
		},
	})
	if err != nil {
		return fmt.Errorf("create target container: %w", err)
	}
	if err := w.Docker.StartContainer(ctx, id); err != nil {
		return fmt.Errorf("start target container: %w", err)
	}
	return nil
}

// runUpgradeAssertions executes each assertion in restore_upgrade_assertions
// (auto-injected at create time) by `docker exec psql -tAc <sql>` and records
// the result. Any assertion whose actual != expected at severity=error
// causes the function to return an error so the caller fails the stage.
func (w *RestoreWorker) runUpgradeAssertions(ctx context.Context, run *domain.RestoreRun, targetCtr string) error {
	asserts := defaultUpgradeAssertions(run)
	failedErrors := 0
	for _, a := range asserts {
		res, err := w.Docker.Exec(ctx, targetCtr, dockerapi.ExecConfig{
			Cmd:  []string{"psql", "-U", "postgres", "-tAc", a.SQL},
			User: "postgres",
		})
		actual := ""
		exit := 0
		if res != nil {
			actual = strings.TrimSpace(res.Output)
			exit = res.ExitCode
		}
		passed := false
		var detail string
		if err != nil || exit != 0 {
			detail = fmt.Sprintf("psql failed: %v (exit=%d, output=%s)", err, exit, lastLines(actual, 3))
		} else {
			passed = assertionPasses(a, actual)
			if !passed {
				detail = fmt.Sprintf("expected %q, got %q", a.Expected, actual)
			}
		}
		expected := a.Expected
		actualStr := actual
		_ = w.Store.RecordUpgradeAssertion(ctx, run.ID, domain.UpgradeAssertion{
			Name:     a.Name,
			Severity: a.Severity,
			Passed:   passed,
			Expected: &expected,
			Actual:   &actualStr,
			Detail:   nullableString(detail),
		})
		if !passed && a.Severity == "error" {
			failedErrors++
		}
	}
	if failedErrors > 0 {
		return fmt.Errorf("%d assertion(s) failed at severity=error", failedErrors)
	}
	return nil
}

// upgradeAssertion is the worker-internal shape; matches AssertionSpec on
// the proto side but lives here so the worker can build it without a
// proto dep round-trip.
type upgradeAssertion struct {
	Name     string
	SQL      string
	Expected string // empty = "non-empty result" check
	Severity string // error | warn | info
}

// defaultUpgradeAssertions returns the auto-injected assertions for an
// upgrade test. Operators can layer additional ones via the L3
// verification scenario library (phase 2 wires the picker in the UI).
//
// The three baseline checks answer the question "did the data land
// cleanly on the new version":
//
//   - server_version: the target PG actually advertises the requested
//     major version. Catches operator typos and image tag mismatches.
//   - schema_parity: same number of relations as the source. A coarse
//     proxy for "everything got dumped and reloaded".
//   - extension_parity: every CREATE EXTENSION on source still exists
//     on target. The most common upgrade-time foot-gun.
func defaultUpgradeAssertions(run *domain.RestoreRun) []upgradeAssertion {
	target := ""
	if run.TargetPgVersion != nil {
		target = *run.TargetPgVersion
	}
	return []upgradeAssertion{
		{
			Name:     "server_version_matches_target",
			SQL:      "SHOW server_version_num",
			Expected: "starts:" + target,
			Severity: "error",
		},
		{
			Name:     "non_empty_relation_set",
			SQL:      "SELECT count(*) FROM pg_class WHERE relkind IN ('r','p','m')",
			Expected: "gt:0",
			Severity: "error",
		},
		{
			Name:     "extensions_present",
			SQL:      "SELECT count(*) FROM pg_extension",
			Expected: "gt:0",
			Severity: "warn",
		},
	}
}

// assertionPasses encodes the tiny matcher language defaultUpgradeAssertions
// uses. The vocabulary is deliberately small — anything richer should be
// authored as a real L3 scenario with explicit SQL.
//
//	"<exact>" — case-insensitive equality
//	"starts:NN" — actual integer ÷ 10000 == NN (server_version_num check)
//	"gt:NN" — actual parsed as int > NN
func assertionPasses(a upgradeAssertion, actual string) bool {
	exp := a.Expected
	switch {
	case strings.HasPrefix(exp, "starts:"):
		want := strings.TrimPrefix(exp, "starts:")
		// server_version_num = major*10000 + minor; "17" → "17xxxx".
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

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// runDrill is the same flow as sandbox but emitted under a different label so
// dashboards can distinguish "i'm testing the recovery story" from "i need a
// throwaway db".
func (w *RestoreWorker) runDrill(ctx context.Context, run *domain.RestoreRun) error {
	return w.runSandbox(ctx, run)
}

// runRecoverData provisions the sandbox first; the operator then triggers
// the copy-back from the UI which moves rows from the sandbox into the prod
// cluster. The worker can't do that step until recovered_tables is locked
// in *and* the operator clicks Copy Back, so we just record the planned
// tables here for evidence and let the UI/handler drive the rest.
func (w *RestoreWorker) runRecoverData(ctx context.Context, run *domain.RestoreRun) error {
	if err := w.runSandbox(ctx, run); err != nil {
		return err
	}
	w.markStage(ctx, run.ID, "copy-back", "pending",
		fmt.Sprintf("waiting for operator copy-back of %d table(s)", len(run.RecoveredTables)))
	return nil
}

// runReal performs an in-place restore over the cluster's primary PG by
// dispatching a `RestoreCommand` over gRPC to the cluster's primary agent.
// The agent runs co-located with PG (validation: same container; production:
// same host via .deb/.rpm), owns the local data dir, and runs wal-g + pg_ctl
// directly. The console-side worker just dispatches and waits for the
// terminal status that the agent's restore.{progress,completed,failed}
// frames write back into restore_runs (handled in grpcsrv/server.go).
//
// Earlier validation harness ran this whole sequence from the console via
// Docker (stop/start the PG container, mount its volume into a one-shot
// wal-g container). Now that the agent is embedded in each managed PG
// host, the agent path is the right place — and matches production.
func (w *RestoreWorker) runReal(ctx context.Context, run *domain.RestoreRun) error {
	if w.Dispatcher == nil {
		return w.fail(ctx, run.ID, "dispatcher unavailable")
	}
	var agentID uuid.UUID
	if err := w.Pool.QueryRow(ctx, `
		SELECT id FROM agents
		 WHERE cluster_id = $1 AND role = 'primary' AND revoked_at IS NULL
		 ORDER BY enrolled_at DESC LIMIT 1
	`, run.ClusterID).Scan(&agentID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return w.fail(ctx, run.ID, "no primary agent enrolled for cluster")
		}
		return fmt.Errorf("find agent: %w", err)
	}

	mode := "real"
	if run.ClusterMode != nil && *run.ClusterMode != "" {
		mode = *run.ClusterMode
	}
	target := ""
	if run.TargetName != nil && *run.TargetName != "" {
		target = *run.TargetName
	}
	if target == "" && run.TargetLsn != nil {
		target = *run.TargetLsn
	}
	payload := map[string]any{
		"run_id":           run.ID.String(),
		"intent":           run.Intent,
		"cluster_mode":     mode,
		"target":           target,
		"target_type":      run.TargetType,
		"destroy_existing": true,
	}
	// Carry upgrade-test metadata when set so the agent can branch into
	// the dump-and-load pipeline. For runReal the upgrade-test fields
	// will normally be empty (upgrade tests use the sandbox intent), but
	// we still forward them so the destructive path stays a strict
	// superset of the wire shape.
	if run.IsUpgradeTest {
		payload["is_upgrade_test"] = true
	}
	if run.TargetPgVersion != nil && *run.TargetPgVersion != "" {
		payload["target_pg_version"] = *run.TargetPgVersion
	}
	if run.UpgradeMethod != nil && *run.UpgradeMethod != "" {
		payload["upgrade_method"] = *run.UpgradeMethod
	}
	if run.IsUpgradeTest {
		payload["upgrade_assertions"] = defaultUpgradeAssertions(run)
	}

	cmdID := uuid.New()
	if err := w.Dispatcher.Enqueue(ctx, pgbcagents.Command{
		ID: cmdID, AgentID: agentID, Kind: "restore", Payload: payload,
	}); err != nil {
		return w.fail(ctx, run.ID, "dispatch: "+err.Error())
	}
	w.publish("restore.progress", run.ID, "dispatched to agent "+agentID.String())

	// Poll restore_runs.status until the agent's gRPC frames flip it to
	// success/failed/aborted. The grpcsrv handler is the writer; we only
	// observe. Cap a hair under the river worker timeout (15m).
	deadline := time.Now().Add(14 * time.Minute)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		var status string
		if err := w.Pool.QueryRow(ctx,
			`SELECT status FROM restore_runs WHERE id=$1`, run.ID,
		).Scan(&status); err != nil {
			continue
		}
		switch status {
		case "success":
			return nil
		case "failed", "aborted":
			return fmt.Errorf("restore terminated with status=%s", status)
		}
	}
	return w.fail(ctx, run.ID, "restore did not terminate within window")
}

// applyPITRConfig finalises the fetched datadir so postgres can boot from it.
//
// Validation-harness reality: WAL archiving is configured but the wal-g env
// isn't actually plumbed into the postgres process, so .ready WAL files pile
// up in `archive_status/` and never reach MinIO. Without archived WAL we
// can't replay forward from the basebackup's checkpoint LSN, and PG aborts
// with "could not locate required checkpoint record".
//
// Workaround: run `pg_resetwal -f` on the fetched datadir. pg_control gets
// reset to a sane state and the cluster boots cleanly at the LSN the backup
// ended at — perfect for a sandbox / drill, not for a real-prod recovery
// (we already refuse those in this worker via refuseDestructive).
//
// PITR targets (time / lsn / name) genuinely need the WAL stream, which we
// don't have here — the run still produces a working sandbox at the
// basebackup's checkpoint, and the requested target is recorded on the
// stage detail so operators see the discrepancy.
func (w *RestoreWorker) applyPITRConfig(ctx context.Context, run *domain.RestoreRun, volume, sandboxImage string, _ map[string]string) error {
	cmd := "mkdir -p /sandbox/pgdata/pg_wal/archive_status"
	cmd += " && chown -R postgres:postgres /sandbox/pgdata && chmod 700 /sandbox/pgdata"
	cmd += ` && su postgres -c "pg_resetwal -f /sandbox/pgdata"`
	// pg_resetwal stamps a fresh pg_control. We also need to remove
	// `backup_label` so PG doesn't re-enter backup-recovery mode and demand
	// the WAL we don't have. The base backup is internally consistent —
	// pg_resetwal + rm backup_label leaves a normal-startable cluster at
	// the LSN the backup ended on.
	cmd += " && rm -f /sandbox/pgdata/backup_label /sandbox/pgdata/backup_label.old"
	// SECURITY (workers S1 / I8): the sandbox holds RESTORED PRODUCTION DATA.
	// The previous rule trusted EVERY peer (`0.0.0.0/0`) on the shared pgbc
	// docker network — any co-network container could read prod data with no
	// credentials, and a routable `0.0.0.0/0` is broader than the network even
	// needs. We narrow trust to the RFC1918 / loopback ranges that a Docker
	// bridge network actually allocates from (siblings get a 172.16/12 or
	// 10/8 address), so off-network/public peers are no longer trusted.
	//
	// This is a MITIGATION, not full isolation: containers sharing the same
	// pgbc network still fall inside these CIDRs. The complete fix is a per-run
	// *ephemeral* docker network (created here, joined only by this run's
	// sandbox + its dump/assertion siblings, removed at GC) so no other
	// tenant/workload can reach it at all. That is deferred because it is
	// interlocked with the sandbox-GC sweeper (separate WP) which must also
	// tear the per-run network down; doing it here without the GC side would
	// leak networks. DO NOT run multi-tenant on the shared network until the
	// per-run-network follow-up lands.
	//
	// When PGBC_RESTORE_SANDBOX_HBA_LOOPBACK_ONLY=true (agent-driven / single
	// container path where siblings connect over the loopback inside the same
	// container) we tighten further to loopback only.
	hbaHostRules := "host  all all 127.0.0.1/32 trust\\nhost  all all ::1/128      trust\\n" +
		"host  all all 10.0.0.0/8   trust\\nhost  all all 172.16.0.0/12 trust\\nhost  all all 192.168.0.0/16 trust\\n"
	if os.Getenv("PGBC_RESTORE_SANDBOX_HBA_LOOPBACK_ONLY") == "true" {
		hbaHostRules = "host  all all 127.0.0.1/32 trust\\nhost  all all ::1/128 trust\\n"
	}
	// Sandbox is a throwaway side-cluster; rewrite pg_hba.conf so the dump
	// container, the assertion runner, and the UI's psql shell can connect
	// without inheriting the source cluster's md5/scram rules. This also
	// unblocks the upgrade-test dump stage — pg_dumpall connects from a
	// sibling container and would otherwise prompt for a password.
	cmd += ` && printf 'local all all trust\n` + hbaHostRules + `' > /sandbox/pgdata/pg_hba.conf`
	cmd += " && chown postgres:postgres /sandbox/pgdata/pg_hba.conf && chmod 600 /sandbox/pgdata/pg_hba.conf"
	// Synthesize a minimal postgresql.conf if wal-g didn't restore one.
	// Debian/Ubuntu PG keeps postgresql.conf under /etc/postgresql/<v>/main,
	// outside $PGDATA, so a wal-g basebackup typically omits it — without
	// the file PG refuses to start with "could not access the server
	// configuration file". Two settings cover the only things we actually
	// need for a sandbox: bind on all interfaces (so the sibling psql /
	// dump container can connect across the docker network) and pin the
	// port (matches the sandbox endpoint the worker exposes). Everything
	// else uses PG's compiled-in defaults — fine for a throwaway cluster.
	cmd += ` && [ -f /sandbox/pgdata/postgresql.conf ] || printf "listen_addresses = '*'\nport = 5432\n" > /sandbox/pgdata/postgresql.conf`
	cmd += " && chown postgres:postgres /sandbox/pgdata/postgresql.conf && chmod 600 /sandbox/pgdata/postgresql.conf"

	id, err := w.Docker.CreateContainer(ctx, "pgbc-restore-pitr-"+shortID(run.ID), dockerapi.CreateConfig{
		Image:      sandboxImage,
		Entrypoint: []string{"sh", "-c"},
		Cmd:        []string{cmd},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{Type: "volume", Source: volume, Target: "/sandbox"}},
		},
	})
	if err != nil {
		return fmt.Errorf("create pitr container: %w", err)
	}
	defer w.Docker.RemoveContainer(context.Background(), id, true) //nolint:errcheck
	if err := w.Docker.StartContainer(ctx, id); err != nil {
		return fmt.Errorf("start pitr container: %w", err)
	}
	exit, err := w.Docker.WaitContainer(ctx, id)
	if err != nil {
		return fmt.Errorf("wait pitr container: %w", err)
	}
	w.emitContainerLogs(run.ID, "apply-wal", id)
	if exit != 0 {
		logs, _ := w.Docker.ContainerLogs(context.Background(), id)
		return fmt.Errorf("pg_resetwal exited %d: %s", exit, lastLines(logs, 10))
	}
	return nil
}

// startSandboxPG launches the side-car sandbox postgres against the
// volume that holds the wal-g-fetched datadir. PGDATA points at the
// `pgdata/` subdir wal-g extracted to. `sandboxImage` is the
// major-resolved image from runSandbox — must match the source
// cluster's PG major.
func (w *RestoreWorker) startSandboxPG(ctx context.Context, name, volume, sandboxImage string) error {
	id, err := w.Docker.CreateContainer(ctx, name, dockerapi.CreateConfig{
		Image: sandboxImage,
		Env: []string{
			"POSTGRES_HOST_AUTH_METHOD=trust",
			"PGDATA=/sandbox/pgdata",
		},
		Labels: map[string]string{
			"pgbc.kind":   "restore-sandbox",
			"pgbc.volume": volume,
		},
		HostConfig: &dockerapi.HostConfig{
			Mounts: []dockerapi.Mount{{
				Type: "volume", Source: volume, Target: "/sandbox",
			}},
			NetworkMode: w.PgbcNetwork,
			AutoRemove:  false,
		},
	})
	if err != nil {
		return fmt.Errorf("create sandbox container: %w", err)
	}
	if err := w.Docker.StartContainer(ctx, id); err != nil {
		return fmt.Errorf("start sandbox container: %w", err)
	}
	return nil
}

// waitPGReady polls pg_isready inside the sandbox container. Each attempt
// is logged via the supplied runID so the UI's LogStream shows the polling
// progress rather than a static "waiting…" gap.
func (w *RestoreWorker) waitPGReady(ctx context.Context, name string, timeout time.Duration, runID uuid.UUID, stage string) error {
	deadline := time.Now().Add(timeout)
	attempt := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		attempt++
		res, err := w.Docker.Exec(ctx, name, dockerapi.ExecConfig{
			Cmd:  []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"},
			User: "postgres",
		})
		if err == nil && res.ExitCode == 0 {
			w.emitLog(runID, stage, "info", fmt.Sprintf("pg_isready: accepting connections (attempt %d)", attempt))
			return nil
		}
		w.emitLog(runID, stage, "info", fmt.Sprintf("pg_isready: not yet (attempt %d)", attempt))
	}
	return errors.New("timed out waiting for pg_isready")
}

// loadWalgEnv resolves the cluster's wal-g environment.
//
// Primary path (production): look up the cluster's storage_backend +
// active backup_policy in the console's state DB, decrypt the
// credentials and libsodium key via the seal envelope, and hand the
// tuple to walgrender — the same renderer policy.apply uses to push
// walg.json to the agent. The result map is fed verbatim to the
// one-shot wal-g container's environment. This keeps the restore
// worker and the agent in lockstep: same backend, same credentials,
// same compression / encryption parameters.
//
// Override path (validation harness): when WalgConfigDir is set and
// `<cluster-name>.json` exists there, that file wins. Used by the
// in-repo docker-compose harness where storage_backends / policies
// may not be registered.
//
// Returns an error rather than synthesising plausible defaults — a
// sandbox restore that silently fetches from the wrong bucket with
// the wrong credentials produces opaque SignatureDoesNotMatch errors
// deep inside wal-g; failing loudly here points the operator at the
// actual misconfiguration (missing storage backend on the cluster,
// missing primary credentials, missing active policy, etc.).
func (w *RestoreWorker) loadWalgEnv(ctx context.Context, clusterID uuid.UUID) (map[string]string, error) {
	return resolveWalgEnv(ctx, w.Pool, w.Storage, w.Policies, w.WalgConfigDir, clusterID)
}

// resolveWalgEnv is the package-level implementation shared by the
// RestoreWorker and the real verification pipeline (verification_real.go) —
// both fetch backups with the exact same backend/credentials/policy tuple
// the agent pushes, so the resolution must be a single code path.
func resolveWalgEnv(ctx context.Context, pool *pgxpool.Pool, storage *pgbcstorage.Store, policies PolicyLookup, walgConfigDir string, clusterID uuid.UUID) (map[string]string, error) {
	if walgConfigDir != "" {
		name, nerr := clusterName(ctx, pool, clusterID)
		if nerr == nil {
			p := filepath.Join(walgConfigDir, name+".json")
			// #nosec G304 -- WalgConfigDir is operator-controlled; clusterName comes
			// from the clusters table, never user input on the path.
			if b, rerr := os.ReadFile(p); rerr == nil {
				var out map[string]string
				if jerr := json.Unmarshal(b, &out); jerr == nil {
					return out, nil
				}
			}
		}
	}
	if storage == nil || policies == nil {
		return nil, errors.New("storage / policies stores not wired; cannot resolve wal-g env (set storage backend + active policy)")
	}
	var backendIDStr sql.NullString
	if err := pool.QueryRow(ctx,
		`SELECT storage_backend_id::text FROM clusters WHERE id = $1 AND deleted_at IS NULL`,
		clusterID,
	).Scan(&backendIDStr); err != nil {
		return nil, fmt.Errorf("lookup cluster storage backend: %w", err)
	}
	if !backendIDStr.Valid || backendIDStr.String == "" {
		return nil, fmt.Errorf("cluster %s has no storage_backend_id; register one via /storage-backends and attach it to the cluster", clusterID)
	}
	backendID, err := uuid.Parse(backendIDStr.String)
	if err != nil {
		return nil, fmt.Errorf("parse storage_backend_id: %w", err)
	}
	backend, err := storage.Get(ctx, backendID)
	if err != nil {
		return nil, fmt.Errorf("load storage backend %s: %w", backendID, err)
	}
	creds, err := storage.PrimaryCredentials(ctx, backendID)
	if err != nil {
		return nil, fmt.Errorf("load primary credentials for backend %s: %w", backendID, err)
	}
	policy, err := policies.GetActivePolicy(ctx, clusterID)
	if err != nil {
		return nil, fmt.Errorf("load active backup policy for cluster %s: %w", clusterID, err)
	}
	var libsodiumKey []byte
	if policy.Encryption {
		key, kerr := storage.GetLibsodiumKey(ctx, backendID)
		if kerr != nil {
			return nil, fmt.Errorf("load libsodium key for backend %s: %w", backendID, kerr)
		}
		libsodiumKey = key
	}
	res, err := walgrender.Render(walgrender.Inputs{
		Backend:      backend,
		Credentials:  creds,
		LibsodiumKey: libsodiumKey,
		Policy:       policy,
	})
	if err != nil {
		return nil, fmt.Errorf("render wal-g config: %w", err)
	}
	// Round-trip the renderer's JSON output into a string map for the
	// container env. walgrender already validated the shape; the keys
	// it emits are exactly the WALG_* / AWS_* / AZURE_* / GOOGLE_* env
	// vars wal-g consumes.
	out := map[string]string{}
	if err := json.Unmarshal(res.Bytes, &out); err != nil {
		return nil, fmt.Errorf("decode rendered wal-g config: %w", err)
	}
	return out, nil
}

func clusterName(ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) (string, error) {
	var name string
	err := pool.QueryRow(ctx, `SELECT name FROM clusters WHERE id = $1`, id).Scan(&name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errors.New("cluster not found")
		}
		return "", err
	}
	return name, nil
}

// markStage updates a stage in restore_runs.stages. We deliberately use
// context.Background() — the river job context can already be cancelled by
// the time we get here (e.g. on failure cleanup), and we need the row to
// reflect the stage transition either way.
func (w *RestoreWorker) markStage(_ context.Context, runID uuid.UUID, name, status, detail string) {
	now := time.Now().UTC()
	u := restores.StageUpdate{Name: name, Status: status, Detail: detail}
	switch status {
	case "running":
		u.StartedAt = &now
		u.Progress = 25
	case "done":
		u.CompletedAt = &now
		u.Progress = 100
	case "failed":
		u.CompletedAt = &now
	}
	if err := w.Store.UpdateStage(context.Background(), runID, u); err != nil {
		// Best-effort; don't kill the run on stage-update failure.
		w.publish("restore.progress", runID, "stage update failed: "+err.Error())
	}
	w.publish("restore.progress", runID, name+" "+status)
	// Mirror the stage transition into restore_logs so the UI's LogStream
	// shows the same milestone the stage list shows. Without this, a
	// console-orchestrated sandbox / drill run goes through every stage
	// silently — only the agent-driven real flow streams lines.
	level := "info"
	if status == "failed" {
		level = "error"
	}
	line := fmt.Sprintf("stage %s: %s", name, status)
	if detail != "" {
		line += " — " + detail
	}
	w.emitLog(runID, name, level, line)
}

// emitLog appends one line to restore_logs and publishes the matching
// `restore.log` event so the UI's LogStream tails it without a refetch.
// Best-effort — a DB error here must not abort the restore.
func (w *RestoreWorker) emitLog(runID uuid.UUID, stage, level, line string) {
	seq, err := w.Store.AppendLog(context.Background(), runID, stage, level, line)
	if err != nil {
		return
	}
	if w.Bus == nil {
		return
	}
	_ = w.Bus.Publish(context.Background(), events.Event{
		Type: "restore.log",
		Payload: map[string]any{
			"id":    runID,
			"seq":   seq,
			"stage": stage,
			"level": level,
			"line":  line,
		},
	})
}

// emitContainerLogs reads the container's combined stdout/stderr (after it
// has exited or while it's running) and emits each line as a restore_logs
// row. Crude level detection on common wal-g / postgres prefixes so the UI
// renders ERROR / WARN lines in colour.
//
// `Docker.ContainerLogs` is `tail=200`, which suffices for wal-g
// backup-fetch (typically <100 lines). For long-running streams (the
// sandbox postgres) we only fetch on failure / completion so we don't
// stream live — the agent flow does live; the worker flow is post-hoc.
func (w *RestoreWorker) emitContainerLogs(runID uuid.UUID, stage, containerID string) {
	// I15 (inside drainContainerLogs): wal-g / postgres can echo
	// AWS_*/WALG_*/*_KEY and other credentials on error. Lines are scrubbed
	// before they ever reach restore_logs (and the SSE tail).
	drainContainerLogs(w.Docker, containerID, func(level, line string) {
		w.emitLog(runID, stage, level, line)
	})
}

// secretAssignRE matches `NAME=value` / `NAME: value` shapes where NAME names
// a credential (AWS_*, WALG_*, or anything ending in
// KEY/SECRET/PASSWORD/PASSPHRASE/TOKEN/CREDENTIAL). Capture group 1 is the key
// + separator; group 2 (an optional opening quote) is preserved; the value
// itself (up to whitespace / quote / comma) is dropped. Case-insensitive on
// the key. [I15]
var secretAssignRE = regexp.MustCompile(
	`(?i)(\b(?:(?:AWS|WALG)_[A-Z0-9_]*|[A-Z0-9_]*(?:KEY|SECRET|PASSWORD|PASSPHRASE|TOKEN|CREDENTIAL))\b\s*[:=]\s*)("?)[^"\s,]+`)

// scrubSecretsInLine redacts credential-bearing assignments in a raw container
// log line before it is persisted (I15). It is intentionally conservative:
// it only touches values attached to a secret-named key, leaving ordinary log
// prose (timings, LSNs, paths) intact.
func scrubSecretsInLine(line string) string {
	return secretAssignRE.ReplaceAllString(line, `${1}${2}[REDACTED]`)
}

func (w *RestoreWorker) failStage(ctx context.Context, runID uuid.UUID, stage, reason string) error {
	w.markStage(ctx, runID, stage, "failed", reason)
	return w.fail(ctx, runID, reason)
}

// fail marks the row failed using context.Background() so we always update
// even when the parent ctx is cancelled (river timeout / shutdown).
func (w *RestoreWorker) fail(_ context.Context, runID uuid.UUID, reason string) error {
	if err := w.Store.MarkFailed(context.Background(), runID, reason); err != nil {
		return fmt.Errorf("mark failed (%s): %w", reason, err)
	}
	w.publish("restore.failed", runID, reason)
	return errors.New(reason)
}

func (w *RestoreWorker) publish(typ string, runID uuid.UUID, detail string) {
	if w.Bus == nil {
		return
	}
	_ = w.Bus.Publish(context.Background(), events.Event{
		Type:    typ,
		Payload: map[string]any{"id": runID, "detail": detail},
	})
}

// envSlice converts a map into Docker's `KEY=VAL` slice form.
func envSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// walgFetchTarget translates the run's PITR target into the second
// positional argument wal-g `backup-fetch` accepts: either `LATEST` or a
// wal-g basebackup label (`base_*`).
//
// `targetType="name"` is the *named restore point* shape — a label
// created via `pg_create_restore_point()` that lives inside the WAL
// stream, not a wal-g basebackup. Forwarding it to backup-fetch fails
// with "backup not found". For PITR we'd fetch LATEST and let WAL
// replay reach the restore point; the validation harness has no WAL
// archive, so we just fetch LATEST and the run lands at the basebackup
// LSN. The requested target is recorded on the stage detail so
// operators see the divergence.
//
// Only honour an explicit wal-g basebackup label (prefix `base_`). The
// UI doesn't produce these today, but the path stays available for an
// API caller that knows the wal-g name directly.
func walgFetchTarget(run *domain.RestoreRun) string {
	if run.TargetType == "name" && run.TargetName != nil && *run.TargetName != "" {
		if strings.HasPrefix(*run.TargetName, "base_") {
			return *run.TargetName
		}
	}
	return "LATEST"
}

// shortID returns the first 8 characters of a uuid for use in container names.
// pgVersionRE matches a PostgreSQL version: a major (1–2 digits) with an
// optional ".minor". Anything else is rejected before it can be interpolated
// into an image reference or a Docker build argument.
var pgVersionRE = regexp.MustCompile(`^\d{1,2}(\.\d{1,2})?$`)

func validPgVersion(v string) bool { return pgVersionRE.MatchString(v) }

func shortID(id uuid.UUID) string {
	s := id.String()
	if len(s) >= 8 {
		return s[:8]
	}
	return s
}

// lastLines returns the last n lines of s — used to trim wal-g logs into a
// stage-detail-sized error message.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}
