// SPDX-License-Identifier: AGPL-3.0-or-later
// Package workers wires the river job queue. Workers are registered by the
// epic that owns the job (e.g. EPIC-BE-04 storage probes, EPIC-BE-05
// retention, EPIC-BE-07 verification scheduler).
package workers

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/dockerapi"
	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/restores"
	"github.com/pgbelaycrew/console/internal/seal"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
)

// Manager wraps a configured river.Client and exposes it to handlers.
type Manager struct {
	Client *river.Client[pgx.Tx]
}

// NewManager constructs a manager with default queues. Workers are added
// later via the *river.Workers handle exposed by this builder.
//
// RestoreDeps wires the optional restore worker. When DockerSocket is empty
// the worker is not registered (e.g. production deployments where the
// console has no docker socket and dispatches restores via the agent
// instead).
type RestoreDeps struct {
	DockerSocket   string
	WalgConfigDir  string
	PgbcNetwork    string
	AgentImage     string
	SandboxPGImage string
	SandboxTTL     time.Duration
	Store          *restores.Store
	// Storage + Policies let the worker render the wal-g env from the
	// sealed storage_credentials table (same renderer policy.apply
	// already uses to push walg.json to agents). When nil, only the
	// WalgConfigDir override path works — the production code path
	// requires both.
	Storage  *pgbcstorage.Store
	Policies PolicyLookup
}

// VerifyDeps wires the verification worker. Seal is the master-key envelope
// manager used to decrypt the active Ed25519 signing key row; required for
// L2+ runs (L1 runs don't sign). When the system is sealed, signing is
// skipped — the run completes successfully without an attestation, and the
// UI surfaces the missing-attestation state gracefully.
//
// The real L2/L3 pipeline reuses RestoreDeps (docker socket, storage,
// policies, images, network) — see NewManager below — so a deployment that
// can provision sandboxes can also verify into them.
type VerifyDeps struct {
	Seal *seal.Manager
	// Simulate gates the verification SIMULATOR (PGBC_SIMULATE_VERIFY).
	// false (prod default) → real pipeline when docker is configured,
	// honest `simulated` terminal state otherwise; true (dev/validation)
	// → fabricated success + signed attestation so the UI flow can be
	// exercised without a storage backend.
	Simulate bool
}

// `bus` may be nil; pass the in-process events bus when you want workers
// to fan out progress/completion events to SSE consumers (UI live updates).
func NewManager(_ context.Context, pool *pgxpool.Pool, logger *slog.Logger, bus *events.Memory, dispatcher *pgbcagents.Dispatcher, restore RestoreDeps, verify VerifyDeps) (*Manager, *river.Workers, error) {
	driver := riverpgxv5.New(pool)
	workers := river.NewWorkers()

	// EPIC-BE-05: dispatch queued backup_runs to the cluster's primary agent
	// over gRPC and wait for the ack. The actual WAL-G IO happens on the
	// agent. See internal/workers/backup_worker.go.
	backupWorker := &BackupWorker{Pool: pool, Bus: bus, Dispatcher: dispatcher}
	river.AddWorker(workers, backupWorker)

	// EPIC-BE-09 (validation-mode): drive `light` restore-points to status
	// 'valid' by running pg_create_restore_point() against the cluster's
	// PG. safe/paranoid stay marked 'incomplete' until backup-orchestration
	// and L2-verification land. See internal/workers/restore_point_worker.go.
	rpWorker := &RestorePointWorker{Pool: pool, Bus: bus}
	river.AddWorker(workers, rpWorker)

	// One docker client shared by the restore worker and the real
	// verification pipeline; nil when no socket is configured (agent-fed
	// base stack — console never touches docker).
	var docker *dockerapi.Client
	if restore.DockerSocket != "" {
		docker = dockerapi.New(restore.DockerSocket)
	}

	// EPIC-BE-07: drive queued verifications to a terminal state. With a
	// docker socket the real console-driven L2/L3 pipeline runs
	// (verification_real.go); without one, runs end honestly in
	// `simulated` (or fabricate numbers when verify.Simulate is set —
	// dev/validation only). L1 dispatches to the primary agent either way.
	var realVerify *RealVerifier
	if docker != nil {
		realVerify = &RealVerifier{
			Pool:           pool,
			Bus:            bus,
			Docker:         docker,
			Storage:        restore.Storage,
			Policies:       restore.Policies,
			WalgConfigDir:  restore.WalgConfigDir,
			PgbcNetwork:    restore.PgbcNetwork,
			AgentImage:     restore.AgentImage,
			SandboxPGImage: restore.SandboxPGImage,
		}
	}
	river.AddWorker(workers, &VerificationWorker{
		Pool: pool, Bus: bus, Seal: verify.Seal, Simulate: verify.Simulate,
		Dispatcher: dispatcher, Real: realVerify,
	})

	// EPIC-BE-08 (validation-mode): drive restore_runs from `pending` to a
	// terminal state. Only registered when a docker socket is configured —
	// the validation harness always, production via the sandbox-restore
	// overlay opt-in.
	if docker != nil && restore.Store != nil {
		ttl := restore.SandboxTTL
		if ttl <= 0 {
			ttl = 4 * time.Hour
		}
		river.AddWorker(workers, &RestoreWorker{
			Pool:           pool,
			Bus:            bus,
			Store:          restore.Store,
			Docker:         docker,
			Dispatcher:     dispatcher,
			Storage:        restore.Storage,
			Policies:       restore.Policies,
			WalgConfigDir:  restore.WalgConfigDir,
			PgbcNetwork:    restore.PgbcNetwork,
			AgentImage:     restore.AgentImage,
			SandboxPGImage: restore.SandboxPGImage,
			SandboxTTL:     ttl,
		})
	}

	cfg := &river.Config{
		Logger: logger,
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 10},
			"backup":           {MaxWorkers: 5},
			"verify":           {MaxWorkers: 3},
			"restore":          {MaxWorkers: 3},
			"webhook":          {MaxWorkers: 20},
			"compliance":       {MaxWorkers: 4},
		},
		Workers: workers,
	}
	client, err := river.NewClient[pgx.Tx](driver, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("river client: %w", err)
	}
	// Back-edge: the restore-point worker enqueues companion backup +
	// verification jobs for safe/paranoid modes. Wire it after the
	// client exists so workers can fan to siblings on the same queue.
	rpWorker.River = client
	// BE-05 ↔ BE-07 back-edge: the backup worker enqueues an
	// auto-verification (any level with autoTrigger:true) when a full
	// backup completes. The river client must exist first.
	backupWorker.River = client
	return &Manager{Client: client}, workers, nil
}

// Start launches the queue workers.
func (m *Manager) Start(ctx context.Context) error {
	return m.Client.Start(ctx)
}

// Stop gracefully shuts the workers down.
func (m *Manager) Stop(ctx context.Context) error {
	return m.Client.Stop(ctx)
}
