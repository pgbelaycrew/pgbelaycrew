// SPDX-License-Identifier: AGPL-3.0-or-later
// Package main is the pgBelayCrew console entrypoint.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/api"
	"github.com/pgbelaycrew/console/internal/api/handlers"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	pgbcauth "github.com/pgbelaycrew/console/internal/auth"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	pgbcoidc "github.com/pgbelaycrew/console/internal/auth/oidc"
	"github.com/pgbelaycrew/console/internal/auth/pki"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	"github.com/pgbelaycrew/console/internal/auth/sessions"
	pgbcbackups "github.com/pgbelaycrew/console/internal/backups"
	pgbcclusters "github.com/pgbelaycrew/console/internal/clusters"
	pgbccompliance "github.com/pgbelaycrew/console/internal/compliance"
	"github.com/pgbelaycrew/console/internal/config"
	pgbcadvisor "github.com/pgbelaycrew/console/internal/configadvisor"
	"github.com/pgbelaycrew/console/internal/dockerapi"
	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/grpcsrv"
	"github.com/pgbelaycrew/console/internal/leaderlock"
	"github.com/pgbelaycrew/console/internal/migrate"
	pgbcnotif "github.com/pgbelaycrew/console/internal/notifications"
	"github.com/pgbelaycrew/console/internal/observability"
	pgbcrp "github.com/pgbelaycrew/console/internal/restorepoints"
	pgbcrestores "github.com/pgbelaycrew/console/internal/restores"
	"github.com/pgbelaycrew/console/internal/retention"
	"github.com/pgbelaycrew/console/internal/seal"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
	"github.com/pgbelaycrew/console/internal/store"
	pgbcteam "github.com/pgbelaycrew/console/internal/team"
	pgbcverify "github.com/pgbelaycrew/console/internal/verifications"
	"github.com/pgbelaycrew/console/internal/workers"
	pgbcgrpcv1 "github.com/pgbelaycrew/console/proto/pgbelaycrewv1"
)

// Build metadata, populated by goreleaser/Makefile.
var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := observability.NewLogger(cfg.LogLevel, cfg.Env)
	logger.Info("starting console",
		"env", cfg.Env,
		"http_addr", cfg.HTTPAddr,
		"grpc_addr", cfg.GRPCAddr,
		"version", version,
		"commit", commit,
	)

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := store.NewPoolWithConfig(rootCtx, cfg.DatabaseURL, store.PoolConfig{
		MaxConns:        cfg.DBMaxConns,
		MinConns:        cfg.DBMinConns,
		MaxConnLifetime: cfg.DBMaxConnLifetime,
		MaxConnIdleTime: cfg.DBMaxConnIdleTime,
	})
	if err != nil {
		return fmt.Errorf("connect db: %w", err)
	}
	defer pool.Close()

	// Bring the state DB up to schema in-process before anything touches it.
	// This replaces the one-shot console-migrate container; the console
	// refuses to run against a stale schema by simply migrating it first.
	if cfg.AutoMigrate {
		logger.Info("applying database migrations")
		if err := migrate.Run(rootCtx, cfg.DatabaseURL, pool, logger); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		logger.Info("database migrations up to date")
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := observability.NewMetrics(registry)

	bus := events.NewMemory()
	dispatcher := pgbcagents.NewDispatcher(pool)

	// Restore store needs to be available to both the worker (NewManager
	// below) and the HTTP handler (further down). Build it once here.
	restoreStore := pgbcrestores.NewStore(pool)

	// Audit logger and seal manager are constructed up-front so every
	// other subsystem (PKI CA, signing keys, storage credentials,
	// webhook secrets) wraps its at-rest material through the seal
	// manager rather than holding the raw 32-byte master key. Boot
	// always succeeds — the manager reports `uninitialized` on a
	// fresh DB and `sealed` after a restart; the HTTP plane comes up
	// in either case so the operator can complete Init / Unseal via
	// the UI.
	auditLogger := audit.NewLogger(pool)
	sealMgr, err := seal.NewManager(rootCtx, pool, logger, auditLogger)
	if err != nil {
		return fmt.Errorf("seal manager: %w", err)
	}
	logger.Info("seal manager ready", "state", sealMgr.State())

	// storage + policy stores are constructed here (rather than after
	// NewManager) so the RestoreWorker can resolve the per-cluster
	// wal-g env from the sealed storage_credentials table — same
	// renderer policy.apply uses to push walg.json to agents.
	storageStore := pgbcstorage.NewStore(pool, sealMgr)
	policyStore := pgbcbackups.NewStore(pool)
	mgr, _, err := workers.NewManager(rootCtx, pool, logger, bus, dispatcher, workers.RestoreDeps{
		DockerSocket:   cfg.RestoreDockerSocket,
		WalgConfigDir:  cfg.RestoreWalgConfigDir,
		PgbcNetwork:    cfg.RestorePgbcNetwork,
		AgentImage:     cfg.RestoreAgentImage,
		SandboxPGImage: cfg.RestoreSandboxPGImage,
		SandboxTTL:     cfg.RestoreSandboxTTL,
		Store:          restoreStore,
		Storage:        storageStore,
		Policies:       policyStore,
	}, workers.VerifyDeps{Seal: sealMgr, Simulate: cfg.SimulateVerify})
	if err != nil {
		return fmt.Errorf("river manager: %w", err)
	}
	rbacEngine, err := rbac.NewEngine(rootCtx, pool)
	if err != nil {
		return fmt.Errorf("rbac engine: %w", err)
	}
	sessionMgr, err := sessions.New(pool, cfg.SessionSecret, cfg.Env == "production")
	if err != nil {
		return fmt.Errorf("session manager: %w", err)
	}
	userStore := pgbcauth.NewUserStore(pool)
	approvalEngine := approvals.NewEngine(pool).
		WithLogger(logger).
		WithErrorObserver(func(ctx context.Context, req approvals.Request, cbErr error) {
			// Append a 'warn'-status audit row so the granted-but-
			// failed callback is permanent in the hash chain.
			// Operators can later filter the audit log on
			// action='approval.callback.failed' to surface stuck
			// state (e.g. cluster.delete approved but agent
			// revocation didn't fire).
			rid := req.ResourceID
			auditLogger.AppendBestEffort(ctx, audit.Entry{
				Action:       "approval.callback.failed",
				ResourceType: req.ResourceType,
				ResourceID:   &rid,
				Status:       "warn",
				Details: map[string]any{
					"request_id": req.ID.String(),
					"error":      cbErr.Error(),
				},
			})
		})
	// bus is built above (events.NewMemory) and threaded into the
	// router/handlers, the gRPC server, and the cluster-deletion
	// approval callback below. It is NOT a placeholder — the previous
	// `_ = bus // Reserved for EPIC-BE-11` discard misled readers.

	// Master-key rotate/revoke approval callbacks. When two admins
	// approve a `master_key.rotate` (or `.revoke`) request, the engine
	// fires this hook which transitions the master_key_rotations row
	// from 'pending' to 'approved'. The actual re-encryption is
	// triggered by a follow-up POST /master-keys/rotations/{id}/execute
	// that supplies the new password — keeping the password out of the
	// approval-window attack surface.
	for _, kind := range []string{"rotate", "revoke"} {
		approvalEngine.Register("master_key."+kind, func(ctx context.Context, req approvals.Request) error {
			if err := sealMgr.MarkApproved(ctx, req.ResourceID); err != nil {
				logger.Warn("master key rotation approval", "rotation_id", req.ResourceID, "err", err)
				return err
			}
			return nil
		})
	}

	// Restore approval callbacks: when the approval engine grants
	// `restore.<intent>` it fires this hook, which transitions the
	// restore_runs row from awaiting-approval to pending and enqueues the
	// river worker. The hook is idempotent (duplicate enqueues are a no-op
	// because the worker checks status before acting).
	for _, intent := range []string{"sandbox", "recover-data", "restore-cluster", "emergency"} {
		intent := intent // capture
		approvalEngine.Register("restore."+intent, func(ctx context.Context, req approvals.Request) error {
			if _, err := pool.Exec(ctx,
				`UPDATE restore_runs SET status = 'pending' WHERE id = $1 AND status = 'awaiting-approval'`,
				req.ResourceID,
			); err != nil {
				logger.Warn("approval callback: pending update failed", "intent", intent, "err", err)
				return err
			}
			if mgr != nil && mgr.Client != nil {
				if _, err := mgr.Client.Insert(ctx, workers.RestoreArgs{RunID: req.ResourceID}, nil); err != nil {
					logger.Warn("approval callback: river enqueue failed", "intent", intent, "err", err)
				}
			}
			return nil
		})
	}

	// CA + agent gRPC plane are wired through a single seal-manager
	// OnUnseal hook (registered further down). The Holder is always
	// constructed up-front and threaded through every handler that
	// needs the CA; handlers receive nil from Get() while sealed and
	// return 503. This way the HTTP plane comes up regardless of the
	// initial seal state and the moment Init/Unseal succeeds, the
	// holder is filled and the gRPC server starts in the same
	// process — no console restart required.
	caHolder := pki.NewHolder()
	caRotator := pki.NewRotator(pool, caHolder, sealMgr, auditLogger)

	// CA rotation approval callback. When two admins approve a
	// `pki_ca.rollover` (or `.revoke`) request, the engine fires this
	// hook which transitions the pki_ca_rotations row from 'pending'
	// to 'approved'. The actual mint + flip is triggered by a
	// follow-up POST /api/v1/pki/ca/rotations/{id}/execute.
	for _, kind := range []string{"rollover", "revoke"} {
		approvalEngine.Register("pki_ca."+kind, func(ctx context.Context, req approvals.Request) error {
			if err := caRotator.MarkApproved(ctx, req.ResourceID); err != nil {
				logger.Warn("CA rotation approval", "rotation_id", req.ResourceID, "err", err)
				return err
			}
			return nil
		})
	}
	// Dispatcher hook fires after a `pending` CA is minted: every active
	// agent picks up a CATrustUpdate frame on its next stream tick.
	caRotator.SetTrustHook(func(ctx context.Context, ca *pki.CA) {
		fp, _ := pki.CASPKIFingerprint(ca)
		if err := dispatcher.BroadcastCATrustUpdate(ctx, pgbcagents.CATrustUpdatePayload{
			PEM: ca.CertPEM, SPKI: fp, CAID: ca.ID,
		}); err != nil {
			logger.Warn("CA trust broadcast", "ca_id", ca.ID, "err", err)
		}
	})
	if sealMgr.State() != seal.StateUnsealed {
		logger.Info("system not yet unsealed; CA + agent gRPC plane will start after /api/v1/seal/{init,unseal}",
			"seal_state", sealMgr.State())
	}
	enrollmentMgr := pki.NewEnrollmentTokenManager(pool)
	clusterStore := pgbcclusters.NewStore(pool)
	agentStore := pgbcagents.NewStore(pool)
	// Cluster-deletion approval callback: when both operators approve,
	// the engine fires this hook which performs the soft-delete *and*
	// revokes every enrolled agent's cert so the cluster's agents lose
	// control-plane access (no more dispatched backups). The local
	// wal-g state on each host is the operator's responsibility — they
	// must run `pgbelaycrew-agent unenroll` on each host to clear the
	// JSON creds + the archive_command wrapper. We surface that hint in
	// the audit log.
	approvalEngine.Register("cluster.delete", func(ctx context.Context, req approvals.Request) error {
		// Re-check pending_deletion before acting. The approval engine now
		// refuses to grant a cancelled request, but this callback re-verifies
		// the cluster is still flagged for deletion so a stale/duplicate grant
		// can never soft-delete a cluster whose deletion was called off (#5).
		c, err := clusterStore.Get(ctx, req.ResourceID)
		if err != nil {
			logger.Warn("approval callback: cluster lookup failed", "cluster_id", req.ResourceID, "err", err)
			return err
		}
		if c.PendingDeletion == nil {
			logger.Info("approval callback: cluster deletion no longer pending; skipping",
				"cluster_id", req.ResourceID)
			return nil
		}
		if err := clusterStore.SoftDelete(ctx, req.ResourceID); err != nil {
			logger.Warn("approval callback: cluster soft-delete failed", "cluster_id", req.ResourceID, "err", err)
			return err
		}
		agents, err := agentStore.ListByCluster(ctx, req.ResourceID)
		if err != nil {
			logger.Warn("approval callback: list cluster agents failed", "cluster_id", req.ResourceID, "err", err)
		}
		for _, a := range agents {
			if liveCA := caHolder.Get(); liveCA != nil {
				if err := liveCA.Revoke(ctx, a.Fingerprint, "cluster-deleted"); err != nil {
					logger.Warn("approval callback: revoke agent cert failed",
						"agent_id", a.ID, "fingerprint", a.Fingerprint, "err", err)
				}
			}
			if err := agentStore.Revoke(ctx, a.ID); err != nil {
				logger.Warn("approval callback: revoke agent row failed",
					"agent_id", a.ID, "err", err)
			}
		}
		auditLogger.AppendBestEffort(ctx, audit.Entry{
			Action:       "cluster.deleted",
			ResourceType: "cluster",
			ResourceID:   &req.ResourceID,
			Status:       "info",
			Details: map[string]any{
				"agents_revoked": len(agents),
				"hint":           "run `pgbelaycrew-agent unenroll` on each enrolled host to clear local wal-g state",
			},
		})
		_ = bus.Publish(ctx, events.Event{
			Type:      "cluster.deleted",
			ClusterID: req.ResourceID.String(),
			Payload:   map[string]any{"id": req.ResourceID.String(), "agentsRevoked": len(agents)},
		})
		return nil
	})
	watchdog := pgbcagents.NewWatchdog(pool).WithBus(bus)
	// Run the agent + cluster health rollup every 30s. Without this,
	// `clusters.health` is stuck on the default 'unknown' (set at create
	// time) and the dashboard / cluster-overview status dot never reflects
	// the actual agent state. Ticker stops on root context shutdown.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		// watchdogTick runs Tick + HealthRoll under the watchdog leader
		// lock so only one replica writes the agent/cluster health rollup
		// — otherwise every replica double-writes and double-fires the SSE
		// events (I5). Tick/HealthRoll don't guard internally, so the
		// leaderlock here is what prevents split-brain.
		watchdogTick := func(ctx context.Context) error {
			if err := watchdog.Tick(ctx); err != nil {
				return err
			}
			return watchdog.HealthRoll(ctx)
		}
		// Run once on boot so the dashboard isn't 'unknown' for the first
		// 30 seconds after a fresh start.
		if _, err := leaderlock.Guard(rootCtx, pool, leaderlock.KeyWatchdog, watchdogTick); err != nil {
			logger.Warn("watchdog tick", "err", err)
		}
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-t.C:
				if _, err := leaderlock.Guard(rootCtx, pool, leaderlock.KeyWatchdog, watchdogTick); err != nil {
					logger.Warn("watchdog tick", "err", err)
				}
			}
		}
	}()
	// storageStore + policyStore were constructed above for the
	// RestoreWorker; reuse them here for everything else (prober,
	// backupsRunner, handlers). In production, refuse to probe
	// loopback / link-local / private IPs (cloud metadata, internal
	// services). The validation harness needs to talk to MinIO inside
	// a docker bridge network, so non-prod uses the relaxed dialer.
	// Production operators with an intentionally-private S3 endpoint
	// (in-cluster MinIO, VPC interface endpoint, internal Ceph RGW)
	// can opt back into the relaxed dialer via
	// PGBC_STORAGE_PROBE_ALLOW_PRIVATE=true.
	var prober *pgbcstorage.Prober
	if cfg.Env == "production" && !cfg.StorageProbeAllowPrivate {
		prober = pgbcstorage.NewProber(storageStore)
	} else {
		prober = pgbcstorage.NewProberAllowingPrivateNetworks(storageStore)
	}
	backupsRunner := pgbcbackups.NewRunner(pool).WithRiver(mgr.Client)

	// Backup-deletion approval callback (WP-A / C2). The Delete handler
	// opens a 2-approval `backup.delete`; previously NO callback was
	// registered, so a fully-approved deletion silently did nothing while
	// the API reported the approval as granted. Wire the actual soft-delete
	// so the grant performs the work it claims to.
	approvalEngine.Register("backup.delete", func(ctx context.Context, req approvals.Request) error {
		if err := backupsRunner.Delete(ctx, req.ResourceID, req.RequestedBy); err != nil {
			logger.Warn("approval callback: backup soft-delete failed",
				"backup_id", req.ResourceID, "err", err)
			return err
		}
		return nil
	})

	// Fail fast at boot if any approval resource type used by a handler has
	// no registered callback — that combination is the "granted but silent
	// no-op" class of bug. Keep this list in sync with every Approvals.Open
	// call site.
	approvalEngine.MustHaveCallbacks(
		"master_key.rotate", "master_key.revoke",
		"restore.sandbox", "restore.recover-data", "restore.restore-cluster", "restore.emergency",
		"pki_ca.rollover", "pki_ca.revoke",
		"cluster.delete",
		"backup.delete",
	)

	// Backup scheduler — every minute, walk active backup_policies and
	// fire runs whose cron expression came due. Without this, configured
	// full / delta schedules never trigger and every backup has to be
	// kicked off manually.
	go pgbcbackups.NewScheduler(pool, backupsRunner, logger).Run(rootCtx)

	// wal_archive_status is fed by agent DiscoveryReports (see
	// grpcsrv.handleDiscoveryReport) — the console no longer polls each
	// primary's pg_stat_archiver itself, so the 30s rollup ticker that
	// used to live here is gone.

	// Cluster size collector — every 30s, poll each primary's
	// SUM(pg_database_size(datname)) and persist to clusters.live_size_bytes.
	// Without this loop the overview's `sizeBytes` is frozen between
	// backups: seeded data and normal workload growth never appear until
	// the next successful backup run posts a fresh size_bytes.
	sizeCollector := pgbcclusters.NewSizeCollector(pool, bus)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		if err := sizeCollector.RefreshAll(rootCtx); err != nil {
			logger.Warn("cluster size collector", "err", err)
		}
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-t.C:
				if _, err := leaderlock.Guard(rootCtx, pool, leaderlock.KeySizeCollect, sizeCollector.RefreshAll); err != nil {
					logger.Warn("cluster size collector", "err", err)
				}
			}
		}
	}()

	// Sandbox GC sweeper — every 5 min, remove leaked restore/sandbox docker
	// containers + volumes (labeled pgbc.kind) whose owning run has expired,
	// failed, aborted, or vanished. Without this the SandboxTTL/expires_at
	// plumbing was inert and every sandbox/drill/upgrade run leaked a
	// container + volume forever → disk exhaustion (workers D2). Only runs
	// when a docker client is wired (validation harness).
	if gcDocker := dockerClient(cfg.Env, cfg.RestoreDockerSocket); gcDocker != nil {
		sandboxGC := &workers.SandboxGC{Pool: pool, Docker: gcDocker, Logger: logger}
		go func() {
			t := time.NewTicker(5 * time.Minute)
			defer t.Stop()
			for {
				select {
				case <-rootCtx.Done():
					return
				case <-t.C:
					if _, err := leaderlock.Guard(rootCtx, pool, leaderlock.KeySandboxGC, sandboxGC.Sweep); err != nil {
						logger.Warn("sandbox gc sweep", "err", err)
					}
				}
			}
		}()
	}

	// Retention worker — daily sweep that prunes audit_log,
	// restore_logs, event_log, and idempotency_keys. Without this
	// loop those tables grow without bound (they have no
	// pre-existing TTL or cleanup job). 1 year horizons are the
	// documented default; raise via PGBC_*_RETENTION_DAYS.
	//
	// I5 note: unlike the scheduler (KeyScheduler) and the watchdog
	// (KeyWatchdog, wrapped above), retention.Run owns its own ticker loop
	// and is NOT leader-guarded — every replica runs the daily sweep. This
	// is safe (not split-brain): the prunes are bounded-batch DELETEs over
	// a time threshold, so a second replica's sweep finds the rows already
	// gone and is a harmless no-op. The only cost is a little redundant
	// DELETE work once a day. Moving the guard inside retention.Run is left
	// to the package owner (retention.go is outside this WP's allow-list).
	go retention.Run(rootCtx, pool, logger, retention.Config{
		AuditRetention:       time.Duration(cfg.AuditRetentionDays) * 24 * time.Hour,
		RestoreLogsRetention: time.Duration(cfg.RestoreLogsRetentionDays) * 24 * time.Hour,
		EventLogRetention:    time.Duration(cfg.EventLogRetentionDays) * 24 * time.Hour,
	})

	advisorStore := pgbcadvisor.NewStore(pool)
	advisorEngine := pgbcadvisor.NewEngine(pool)
	if err := pgbcadvisor.SeedProfiles(rootCtx, pool); err != nil {
		logger.Warn("seed config profiles", "err", err)
	}
	verifyStore := pgbcverify.NewStore(pool)
	assertionStore := pgbcverify.NewAssertionStore(pool)
	// Signing key load happens in the OnUnseal hook below; nothing
	// to do here.
	//
	// Note: an in-process sandbox manager (sandbox.NewManager + the
	// Docker driver) used to be wired here for an unimplemented
	// "console-side restore sandbox" feature. It was never threaded
	// into a handler or worker, so the constructor + Register were
	// pure dead code. The agent owns sandbox provisioning today; if
	// the console ever needs its own driver pool, re-introduce it
	// behind a feature flag.
	rpStore := pgbcrp.NewStore(pool)
	// Restore-point expiry sweeper — hourly, flip past-TTL restore points to
	// 'expired'. ExpireWorker existed but was never wired (workers D1), so
	// expires_at was cosmetic and stale points read 'valid' forever.
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-t.C:
				if _, err := leaderlock.Guard(rootCtx, pool, leaderlock.KeyExpire, rpStore.ExpireWorker); err != nil {
					logger.Warn("restore-point expire sweep", "err", err)
				}
			}
		}
	}()
	webhookTokens := pgbcrp.NewWebhookTokenStore(pool)
	complianceStore := pgbccompliance.NewStore(pool)
	teamStore := pgbcteam.NewStore(pool)
	notifStore := pgbcnotif.NewStore(pool, sealMgr)
	// The webhook dispatcher egresses to operator-supplied URLs; guard it
	// against SSRF the same way as the storage prober. Allow private/http
	// targets only outside production (or when explicitly opted in) so the
	// validation harness can deliver to the in-network sink.
	webhookAllowPrivate := cfg.Env != "production" || cfg.StorageProbeAllowPrivate
	notifDispatcher := pgbcnotif.NewDispatcher(notifStore, webhookAllowPrivate)

	// Webhook delivery pipeline (#10). Two cooperating loops:
	//
	//  1. Fan-out: subscribe to notable bus events and enqueue a delivery for
	//     every matching enabled destination. The in-process bus is
	//     per-replica and each event is published on exactly one replica, so
	//     this runs UNGUARDED on every replica — the origin replica enqueues
	//     exactly once. (High-frequency progress/log events are intentionally
	//     excluded from the subscription to bound the per-event DB lookup.)
	//  2. Dispatch: a leader-guarded ticker drains the deliveries table,
	//     signs, and POSTs each row. Tick is concurrency-safe on its own
	//     (FOR UPDATE SKIP LOCKED + a claim window); the leaderlock keeps a
	//     single replica draining at a time.
	//
	// Without this wiring the pipeline was inert: operators could create and
	// "test" webhooks but no row was ever POSTed, and deliveries piled up with
	// next_retry_at <= now() forever.
	webhookEventTypes := []string{
		"backup.completed", "backup.failed",
		"restore.completed", "restore.failed",
		"verification.completed",
		"cluster.created", "cluster.updated", "cluster.deleted",
		"cluster.drift.detected",
		"restore-point.created", "restore-point.consumed", "restore-point.deleted",
	}
	go func() {
		ch, cancel := bus.Subscribe(rootCtx, events.Filter{Types: webhookEventTypes})
		defer cancel()
		for {
			select {
			case <-rootCtx.Done():
				return
			case evt, ok := <-ch:
				if !ok {
					return
				}
				if _, err := notifStore.FanOut(rootCtx, evt.Type, evt.ClusterID, evt.Payload); err != nil {
					logger.Warn("webhook fan-out", "event", evt.Type, "err", err)
				}
			}
		}
	}()
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-t.C:
				if _, err := leaderlock.Guard(rootCtx, pool, leaderlock.KeyWebhook, notifDispatcher.Tick); err != nil {
					logger.Warn("webhook dispatcher tick", "err", err)
				}
			}
		}
	}()

	var oidcAuth *pgbcoidc.Authenticator
	oidcEnabled := false
	if cfg.OIDCIssuer != "" && cfg.OIDCClientID != "" {
		oidcAuth, err = pgbcoidc.New(rootCtx, pgbcoidc.Config{
			Issuer:       cfg.OIDCIssuer,
			DiscoveryURL: cfg.OIDCDiscoveryURL,
			ClientID:     cfg.OIDCClientID,
			ClientSecret: cfg.OIDCClientSec,
			RedirectURL:  cfg.OIDCRedirectURL,
			MFARequired:  cfg.OIDCMFARequired,
		})
		if err != nil {
			logger.Warn("OIDC disabled", "err", err)
		} else {
			oidcEnabled = true
		}
	}

	specPath, err := resolveSpecPath()
	if err != nil {
		return err
	}

	router, err := api.NewRouter(api.RouterDeps{
		Logger:  logger,
		Metrics: metrics,
		DB:      pool,
		Health: &handlers.HealthDeps{
			DB:         pool,
			VersionTag: version,
			Commit:     commit,
			BuildDate:  buildDate,
		},
		PKI: &handlers.PKIDeps{CA: caHolder},
		System: &handlers.SystemDeps{
			DB: pool, StartedAt: time.Now().UTC(),
			Version: version, Commit: commit, BuildDate: buildDate,
		},
		OpenAPISpecPath: specPath,
		StrictOpenAPI:   cfg.StrictOpenAPI,
		IdempotencyTTL:  cfg.IdempotencyTTL,
		UIBaseURL:       cfg.UIBaseURL,
		SecureCookies:   cfg.Env == "production",
		AgentEnrollURL:  cfg.AgentEnrollURL,
		AuthRateLimit: apimw.AuthRateLimitConfig{
			PerMinute:      cfg.AuthRateLimitPerMinute,
			Burst:          cfg.AuthRateLimitBurst,
			TrustedProxies: cfg.AuthTrustedProxies,
		},
		Sessions:            sessionMgr,
		UserStore:           userStore,
		RBAC:                rbacEngine,
		OIDC:                oidcAuth,
		OIDCEnabled:         oidcEnabled,
		Audit:               auditLogger,
		ApprovalEngine:      approvalEngine,
		EnrollmentTokens:    enrollmentMgr,
		CA:                  caHolder,
		CARotator:           caRotator,
		Clusters:            clusterStore,
		Agents:              agentStore,
		Dispatcher:          dispatcher,
		Storage:             storageStore,
		Prober:              prober,
		Policies:            policyStore,
		BackupsRunner:       backupsRunner,
		Advisor:             advisorStore,
		AdvisorEngine:       advisorEngine,
		Verifications:       verifyStore,
		Assertions:          assertionStore,
		Restores:            restoreStore,
		RestorePoints:       rpStore,
		WebhookTokens:       webhookTokens,
		Compliance:          complianceStore,
		Team:                teamStore,
		Notifications:       notifStore,
		NotifDispatcher:     notifDispatcher,
		WebhookAllowPrivate: webhookAllowPrivate,
		Bus:                 bus,
		Seal:                sealMgr,
		River:               mgr.Client,
		Docker:              dockerClient(cfg.Env, cfg.RestoreDockerSocket),
	})
	if err != nil {
		return fmt.Errorf("build router: %w", err)
	}

	// HTTP timeouts: ReadHeaderTimeout was the only thing set originally
	// (slow-loris on the body, slow client on the response, and lingering
	// idle connections all pinned goroutines forever). The defaults below
	// are conservative for the API surface; SSE is on a separate
	// sub-router that bypasses chi's Timeout middleware so its long-lived
	// streams aren't affected. Operators can tune via PGBC_HTTP_*.
	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.HTTPReadTimeout,
		WriteTimeout:      cfg.HTTPWriteTimeout,
		IdleTimeout:       cfg.HTTPIdleTimeout,
		MaxHeaderBytes:    cfg.HTTPMaxHeaderBytes,
	}

	// Metrics server: tighter timeouts (Prometheus scrapes are short
	// and hostile clients have no business hitting :9091). Same shape
	// as the API server, lower numbers.
	metricsServer := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           promhttp.HandlerFor(registry, promhttp.HandlerOpts{Registry: registry}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10, // 16 KiB
	}

	// Bring up everything that requires the master key — CA, signing
	// key, agent gRPC plane — through a single OnUnseal hook. This
	// fires either right now (if the master key is already unsealed
	// at boot, e.g. during a hot reload that left state in memory)
	// or the moment the operator submits Init / Unseal through the
	// UI. The hook is written to be safe to call more than once: a
	// second invocation finds the holder filled, the signing key
	// row already in the DB, and the gRPC server already listening.
	var grpcStarted sync.Mutex
	var grpcRunning bool
	// grpcServer is captured from inside the OnUnseal hook (which runs
	// later, possibly never if the system stays sealed) so the shutdown
	// sequence can GracefulStop() it (I4). Guarded by grpcStarted.
	var grpcServer *grpc.Server
	sealMgr.OnUnseal(func(ctx context.Context) error {
		// CA load. LoadOrCreate is idempotent and tolerates being
		// called twice — second time loads the existing row.
		if caHolder.Get() == nil {
			if _, err := pki.LoadOrCreate(ctx, pool, sealMgr); err != nil {
				return fmt.Errorf("load CA: %w", err)
			}
			// Load the full trust pool (active + pending + retiring +
			// compromised) so the gRPC listener accepts every leaf
			// that's still in the trust window.
			active, trusted, err := pki.LoadAllForTrust(ctx, pool, sealMgr)
			if err != nil {
				return fmt.Errorf("load CA trust pool: %w", err)
			}
			caHolder.Set(active)
			caHolder.SetTrusted(trusted)
			if active != nil {
				logger.Info("CA loaded", "id", active.ID, "trusted_extras", len(trusted))
			}
		}

		// Signing key. Failure is non-fatal — verification runs
		// degrade to "no attestation" rather than blocking the
		// system.
		if _, err := pgbcverify.LoadOrCreateSigningKey(ctx, pool, sealMgr); err != nil {
			logger.Warn("attestation signing key", "err", err)
		}

		// Agent gRPC plane. Start once per process lifetime — the
		// listener and grpc.Server are bound to the port and can't
		// be torn down + restarted without losing in-flight agent
		// streams.
		grpcStarted.Lock()
		defer grpcStarted.Unlock()
		if grpcRunning {
			return nil
		}
		ca := caHolder.Get()
		grpcDNSNames := buildGRPCDNSNames(cfg)
		logger.Info("grpc server cert SANs", "dns_names", grpcDNSNames)
		lis, srv, grpcReloader, err := grpcsrv.Listen(cfg.GRPCAddr, caHolder, grpcDNSNames)
		if err != nil {
			return fmt.Errorf("grpc listen: %w", err)
		}
		pgbcgrpcv1.RegisterAgentServiceServer(srv, grpcsrv.New(grpcsrv.Deps{
			Pool: pool, Agents: agentStore, Dispatcher: dispatcher,
			Holder: caHolder, Rotator: caRotator,
			Advisor: advisorStore, Restores: restoreStore, Bus: bus, Logger: logger,
		}))
		go grpcReloader.RunRenewalLoop(rootCtx, ca, logger)
		go func() {
			logger.Info("grpc server listening", "addr", cfg.GRPCAddr)
			if err := srv.Serve(lis); err != nil {
				select {
				case <-rootCtx.Done():
				default:
					logger.Error("grpc serve", "err", err)
				}
			}
		}()
		// Publish the server under the same lock that gates grpcRunning so
		// the shutdown path can GracefulStop it (I4).
		grpcServer = srv
		grpcRunning = true
		return nil
	})

	errCh := make(chan error, 4)

	go func() {
		logger.Info("http server listening", "addr", cfg.HTTPAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http: %w", err)
		}
	}()

	go func() {
		logger.Info("metrics server listening", "addr", cfg.MetricsAddr)
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("metrics: %w", err)
		}
	}()

	go func() {
		if err := mgr.Start(rootCtx); err != nil {
			errCh <- fmt.Errorf("river: %w", err)
		}
	}()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		stop()
		logger.Error("server failure", "err", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	_ = metricsServer.Shutdown(shutdownCtx)

	// Gracefully drain the agent gRPC plane so in-flight backup/restore
	// acks aren't lost to a hard process exit (I4). GracefulStop blocks
	// until all RPCs finish; cap it and fall back to a hard Stop() so a
	// stuck stream can't hang shutdown past the deadline.
	grpcStarted.Lock()
	srv := grpcServer
	grpcStarted.Unlock()
	if srv != nil {
		done := make(chan struct{})
		go func() {
			srv.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
			logger.Info("grpc server stopped gracefully")
		case <-time.After(10 * time.Second):
			logger.Warn("grpc graceful stop timed out; forcing stop")
			srv.Stop()
		}
	}

	_ = mgr.Stop(shutdownCtx)
	logger.Info("shutdown complete")
	return nil
}

// resolveSpecPath walks up from the binary location to find openapi/v1.yaml.
// dockerClient returns a docker API client when a socket is configured,
// or nil. The RestoreWorker, the SandboxDestroy HTTP handler, the
// SandboxGC sweeper and the verification pipeline all share this single
// configured path — so a deployment either has the full console-driven
// sandbox feature set (provision + destroy + GC + verify) or none of it,
// never the create-but-can't-clean-up split.
//
// C9 note: a console with a mounted docker socket is a host-control
// surface (effectively root on the host). Setting
// PGBC_RESTORE_DOCKER_SOCKET is therefore an explicit operator opt-in —
// in production it is only ever set by layering the
// docker-compose.sandbox-restore.yml overlay (see
// docs/docker-compose.prod.yml), which also documents the isolation
// requirements. We warn loudly rather than refuse: refusing only the
// destroy/GC half (as the code previously did) let the worker provision
// sandboxes that nothing could ever clean up.
func dockerClient(env, socket string) *dockerapi.Client {
	if socket == "" {
		return nil
	}
	if env == "production" {
		slog.Warn("PGBC_RESTORE_DOCKER_SOCKET is set in production: the console has host-docker control (sandbox restore/verify overlay). Keep this host dedicated to the control plane — see the security note in docs/docker-compose.prod.yml")
	}
	return dockerapi.New(socket)
}

func resolveSpecPath() (string, error) {
	if p := os.Getenv("PGBC_OPENAPI_PATH"); p != "" {
		// #nosec G703 -- path is operator-controlled (env var read at
		// startup); this is the documented override knob.
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	candidates := []string{
		"openapi/v1.yaml",
		"./openapi/v1.yaml",
		"../openapi/v1.yaml",
	}
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if _, err := os.Stat(abs); err == nil {
			return abs, nil
		}
	}
	return "", fmt.Errorf("openapi spec not found; set PGBC_OPENAPI_PATH")
}

// buildGRPCDNSNames returns the SAN list the console's gRPC serving cert is
// minted with. Always starts with the legacy "console" and "localhost"
// entries (agents enrolled before this knob may pin them in TOML), then
// auto-adds the host of AgentEnrollURL — that URL is embedded in every
// enrollment token, so the cert MUST verify for it — and finally any
// names operators add explicitly via PGBC_GRPC_DNS_NAMES.
func buildGRPCDNSNames(cfg *config.Config) []string {
	out := []string{"console", "localhost"}
	if h := hostFromURL(cfg.AgentEnrollURL); h != "" {
		out = append(out, h)
	}
	out = append(out, cfg.GRPCExtraDNSNames...)
	return dedupePreserveOrder(out)
}

// hostFromURL extracts the bare hostname (no port) from a URL string.
// Returns "" if the URL is empty, malformed, or has no host. IP literals
// are intentionally dropped — the cert SAN path here is DNSNames only;
// x509 IP-address SANs aren't wired through IssueServerCert today.
func hostFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	h := u.Hostname()
	if h == "" {
		return ""
	}
	// Drop IPv4/IPv6 literals — DNSNames is for hostnames only.
	if net.ParseIP(h) != nil {
		return ""
	}
	return h
}

func dedupePreserveOrder(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
