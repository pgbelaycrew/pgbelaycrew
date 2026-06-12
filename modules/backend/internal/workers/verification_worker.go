// SPDX-License-Identifier: AGPL-3.0-or-later
package workers

// VerificationWorker drives a queued `verification_runs` row to a terminal
// state. Three modes, in priority order:
//
//  1. Simulate=true (PGBC_SIMULATE_VERIFY=1, dev/validation only): fabricate
//     plausible RTO numbers and a signed attestation so the UI flow can be
//     exercised end-to-end without a storage backend. Never enable in prod.
//
//  2. Real pipeline (verification_real.go): L1 dispatches wal-verify to the
//     cluster's primary agent; L2/L3 run the console-driven docker restore +
//     smoke + assertions pipeline when PGBC_RESTORE_DOCKER_SOCKET is
//     configured (the sandbox-restore overlay); L4 fails honestly until WAL
//     replay lands.
//
//  3. Honest fallback: neither simulator nor docker available → the run ends
//     in the `simulated` terminal state with an explanatory log line and no
//     attestation. A verification that did not verify must never read green.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/seal"
	pgbcverify "github.com/pgbelaycrew/console/internal/verifications"
)

type VerificationArgs struct {
	RunID uuid.UUID `json:"run_id"`
}

// Kind keeps the historical "verification.simulate" wire name: it is the
// persisted river job identifier, and renaming it would orphan queued jobs
// across an upgrade. The worker has long outgrown the name — see the mode
// list above.
func (VerificationArgs) Kind() string { return "verification.simulate" }

func (VerificationArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "verify"}
}

type VerificationWorker struct {
	river.WorkerDefaults[VerificationArgs]
	Pool *pgxpool.Pool
	Bus  *events.Memory
	// Seal is the master-key envelope manager. The worker decrypts the
	// active attestation signing key through it; when nil (test
	// fixtures) or sealed (operator hasn't unsealed yet) the worker
	// still completes the run but skips attestation insertion.
	Seal *seal.Manager
	// Simulate gates the SIMULATOR. When false (production default) the
	// worker does NOT fabricate success or sign an attestation — it runs
	// the real pipeline when available, or ends the run in the honest
	// `simulated` state. Set from PGBC_SIMULATE_VERIFY, true only in
	// dev/validation to exercise the UI flow end-to-end.
	Simulate bool
	// Dispatcher reaches the cluster's primary agent for L1 (wal-verify
	// runs on the agent host). Nil in test fixtures.
	Dispatcher *pgbcagents.Dispatcher
	// Real is the console-driven L2/L3 docker pipeline; nil when
	// PGBC_RESTORE_DOCKER_SOCKET is not configured (agent-fed base stack).
	Real *RealVerifier
}

// Timeout extends the per-job ctx beyond river's 1-minute default: the real
// pipeline does a full wal-g backup-fetch + sandbox PG boot. Sized like the
// RestoreWorker's, plus headroom for the readiness poll.
func (*VerificationWorker) Timeout(_ *river.Job[VerificationArgs]) time.Duration {
	return 20 * time.Minute
}

func (w *VerificationWorker) Work(ctx context.Context, job *river.Job[VerificationArgs]) error {
	id := job.Args.RunID

	var level string
	var clusterID, backupID uuid.UUID
	if err := w.Pool.QueryRow(ctx,
		`SELECT level, cluster_id, backup_id FROM verification_runs WHERE id=$1`, id,
	).Scan(&level, &clusterID, &backupID); err != nil {
		return fmt.Errorf("read run: %w", err)
	}

	// L1 runs on the agent host; everything else in a docker sandbox.
	driver := "docker"
	if !w.Simulate && level == "L1" {
		driver = "host"
	}
	// Mark running; published immediately so the UI's "verification.started"
	// listener can flip the row state. The status='queued' guard makes a
	// duplicate delivery (or a run aborted while queued) a clean no-op.
	tag, err := w.Pool.Exec(ctx, `
		UPDATE verification_runs SET status='running', started_at=now(),
		       sandbox_driver=$2::sandbox_driver_kind
		WHERE id=$1 AND status='queued'`, id, driver,
	)
	if err != nil {
		return fmt.Errorf("mark running: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	w.publish("verification.started", map[string]any{"id": id, "level": level})

	if !w.Simulate {
		// ---- REAL PIPELINE (see verification_real.go) ----
		if level == "L1" {
			return w.runL1(ctx, id, clusterID, backupID)
		}
		if w.Real == nil {
			// HONEST FALLBACK: no docker, no simulator. Do NOT fabricate
			// success or sign an attestation — end in the `simulated`
			// terminal state so the run plainly reads "did not actually
			// verify this backup".
			return w.markSimulated(ctx, id, level)
		}
		if level == "L4" {
			return w.failRun(ctx, id, level, nil,
				"L4 PITR verification requires WAL replay to a recovery target, which the console-driven pipeline does not perform yet — refusing to attest what was not tested (use L2/L3 for basebackup restorability)")
		}
		return w.Real.run(ctx, w, id, clusterID, backupID, level)
	}

	// ---- SIMULATOR (dev/validation only, PGBC_SIMULATE_VERIFY=1) ----
	// Wait a beat so the running state is observable from the UI.
	time.Sleep(2 * time.Second)

	// Fake RTO numbers per level — these match the rough order of magnitude
	// the real pipeline would measure on a tiny dev DB.
	var rtoSec int
	switch level {
	case "L1":
		rtoSec = 5 + rand.Intn(5) //nolint:gosec
	case "L2":
		rtoSec = 30 + rand.Intn(30) //nolint:gosec
	case "L3":
		rtoSec = 60 + rand.Intn(60) //nolint:gosec
	default: // L4
		rtoSec = 120 + rand.Intn(180) //nolint:gosec
	}
	durSec := rtoSec + 5
	breakdown := map[string]int{
		"provision": rtoSec / 4,
		"restore":   rtoSec / 2,
		"replay":    rtoSec / 8,
		"smoke":     rtoSec / 8,
	}
	logLines := simulatedLogLines(level, breakdown)
	logLinesJSON, _ := json.Marshal(logLines)

	// Persist the simulated diagnostics while still running; the completion
	// step below flips status to success.
	if _, err := w.Pool.Exec(ctx, `
		UPDATE verification_runs SET log_lines=$2::jsonb, scenario_version=1
		WHERE id=$1 AND status='running'`, id, logLinesJSON,
	); err != nil {
		return fmt.Errorf("persist sim diagnostics: %w", err)
	}

	// L1 is integrity-only and never gets an attestation.
	if level == "L1" {
		if err := w.completeWithoutAttestation(ctx, id, rtoSec, durSec, breakdown); err != nil {
			return err
		}
		w.publish("verification.completed", map[string]any{
			"id": id, "level": level, "rto_seconds": rtoSec, "status": "success",
		})
		return nil
	}

	// L2+ sign through the canonical signer (verifications.Store.Complete),
	// whose attestation insert is uniqueness-guarded by
	// idx_attestations_verification_unique. When the system is sealed or no
	// seal manager is wired, the run still completes — just without an
	// attestation (the UI hides the download button gracefully).
	store := pgbcverify.NewStore(w.Pool)
	if w.Seal == nil {
		return w.completeNoAttestationPublish(ctx, id, level, rtoSec, durSec, breakdown, "seal manager not configured")
	}
	key, err := pgbcverify.LoadOrCreateSigningKey(ctx, w.Pool, w.Seal)
	if err != nil {
		return w.completeNoAttestationPublish(ctx, id, level, rtoSec, durSec, breakdown, err.Error())
	}
	if _, err := store.Complete(ctx, id, rtoSec, breakdown, nil, key.Private, key.ID); err != nil {
		return fmt.Errorf("complete+sign: %w", err)
	}
	w.publish("verification.completed", map[string]any{
		"id": id, "level": level, "rto_seconds": rtoSec, "status": "success",
	})
	return nil
}

// markSimulated ends a run in the honest `simulated` state with a single
// explanatory log line and no attestation.
func (w *VerificationWorker) markSimulated(ctx context.Context, id uuid.UUID, level string) error {
	note := []map[string]any{{
		"seq": 1, "ts": time.Now().UTC().Format(time.RFC3339),
		"stage": "provision", "level": "warn",
		"line": "verification pipeline not enabled: no restore performed, no attestation issued. L2/L3 need the console docker socket (PGBC_RESTORE_DOCKER_SOCKET, via the docker-compose.sandbox-restore.yml overlay); L1 needs an enrolled primary agent. PGBC_SIMULATE_VERIFY=1 is the dev-only simulator.",
	}}
	noteJSON, _ := json.Marshal(note)
	if _, err := w.Pool.Exec(ctx, `
		UPDATE verification_runs SET status='simulated', completed_at=now(), log_lines=$2::jsonb
		WHERE id=$1 AND status='running'`, id, noteJSON,
	); err != nil {
		return fmt.Errorf("mark simulated: %w", err)
	}
	w.publish("verification.completed", map[string]any{"id": id, "level": level, "status": "simulated"})
	return nil
}

// completeWithoutAttestation flips a (simulated) run to success with RTO
// numbers but no attestation row.
func (w *VerificationWorker) completeWithoutAttestation(ctx context.Context, id uuid.UUID, rtoSec, durSec int, breakdown map[string]int) error {
	bd, _ := json.Marshal(breakdown)
	if _, err := w.Pool.Exec(ctx, `
		UPDATE verification_runs SET status='success', completed_at=now(),
			rto_measured_seconds=$2, duration_seconds=$3, rto_breakdown=$4::jsonb
		WHERE id=$1 AND status='running'`, id, rtoSec, durSec, bd,
	); err != nil {
		return fmt.Errorf("mark success: %w", err)
	}
	return nil
}

func (w *VerificationWorker) completeNoAttestationPublish(ctx context.Context, id uuid.UUID, level string, rtoSec, durSec int, breakdown map[string]int, attErr string) error {
	if err := w.completeWithoutAttestation(ctx, id, rtoSec, durSec, breakdown); err != nil {
		return err
	}
	w.publish("verification.completed", map[string]any{
		"id": id, "level": level, "rto_seconds": rtoSec, "status": "success",
		"attestation_error": attErr,
	})
	return nil
}

// simulatedLogLines fabricates a small, level-appropriate buffer of log
// lines that mirrors what the real sandbox driver would emit. Each line
// matches the fields LogStream renders (seq, ts, stage, level, line).
func simulatedLogLines(level string, breakdown map[string]int) []map[string]any {
	now := time.Now().UTC()
	lines := []map[string]any{}
	seq := int64(0)
	add := func(stage, lvl, line string, offset time.Duration) {
		seq++
		lines = append(lines, map[string]any{
			"seq":   seq,
			"ts":    now.Add(offset).Format(time.RFC3339),
			"stage": stage,
			"level": lvl,
			"line":  line,
		})
	}
	add("provision", "info", fmt.Sprintf("level=%s scenario=v1 sandbox=docker", level), 0)
	add("provision", "info", "pulling postgres:16-alpine image", 200*time.Millisecond)
	add("provision", "info", fmt.Sprintf("sandbox container ready in %ds", breakdown["provision"]), 800*time.Millisecond)
	add("restore", "info", "fetching base backup via wal-g", 1100*time.Millisecond)
	add("restore", "info", fmt.Sprintf("restored base in %ds", breakdown["restore"]), 1500*time.Millisecond)
	add("replay", "info", fmt.Sprintf("replaying WAL — %ds", breakdown["replay"]), 1700*time.Millisecond)
	add("smoke", "info", "running smoke assertions", 1900*time.Millisecond)
	if level == "L3" || level == "L4" {
		add("smoke", "info", "row counts: ok", 1950*time.Millisecond)
		add("smoke", "info", "schema hash: matched", 1980*time.Millisecond)
	}
	if level == "L4" {
		add("smoke", "info", "PITR target reached", 2010*time.Millisecond)
	}
	add("smoke", "success", fmt.Sprintf("verification complete (rto=%ds)", breakdown["smoke"]+breakdown["replay"]+breakdown["restore"]+breakdown["provision"]), 2020*time.Millisecond)
	return lines
}

func (w *VerificationWorker) publish(typ string, payload map[string]any) {
	if w.Bus == nil {
		return
	}
	_ = w.Bus.Publish(context.Background(), events.Event{Type: typ, Payload: payload})
}
