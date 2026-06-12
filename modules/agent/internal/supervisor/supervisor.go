// SPDX-License-Identifier: AGPL-3.0-or-later
// Package supervisor is the orchestrator that binds every subsystem to the
// agent's lifecycle (Bootstrap → Run → Shutdown). Subsystems are added
// epic-by-epic; this file is the wiring-only entry point so that
// `cmd/agent/main.go` stays a one-liner.
package supervisor

import (
	"context"

	"golang.org/x/sync/errgroup"

	"github.com/pgbelaycrew/agent/internal/agentconfig"
	"github.com/pgbelaycrew/agent/internal/backups"
	"github.com/pgbelaycrew/agent/internal/configadvisor"
	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/discovery"
	"github.com/pgbelaycrew/agent/internal/restore"
	"github.com/pgbelaycrew/agent/internal/restorepoints"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/sandbox"
	"github.com/pgbelaycrew/agent/internal/verify"
)

// Run blocks until the context is cancelled. Each subsystem is started in
// its own goroutine and honours the context for shutdown.
func Run(ctx context.Context, deps *runtime.Deps) error {
	g, gctx := errgroup.WithContext(ctx)

	cp, err := controlplane.New(deps)
	if err != nil {
		return err
	}
	disc := discovery.New(deps)
	disc.SetSender(cp)
	cp.SetHealthProvider(disc)
	backupsMgr := backups.New(deps)
	backupsMgr.SetSender(cp)
	advisor := configadvisor.New(deps)
	advisor.SetSender(cp)
	sandboxMgr := sandbox.NewManager(deps)
	verifier := verify.New(deps, sandboxMgr)
	restorer := restore.New(deps, sandboxMgr)
	restorer.SetSender(cp)
	rp := restorepoints.New(deps, restorer)

	// Wire typed handlers — dispatch is by `kind` field on ConsoleMessage.
	cp.Register("backup", backupsMgr.HandleCommand)
	cp.Register("delete-backup", backupsMgr.HandleDelete)
	cp.Register("policy-apply", backupsMgr.HandlePolicy)
	cp.Register("config-snapshot-request", advisor.HandleSnapshotRequest)
	cp.Register("config-dry-run", advisor.HandleDryRun)
	cp.Register("config-apply", advisor.HandleApply)
	cp.Register("config-rollback", advisor.HandleRollback)
	cp.Register("config-enforce", advisor.HandleEnforce)
	cp.Register("discovery-request", disc.HandleRequest)
	cp.Register("verify-l1", verifier.HandleL1)
	cp.Register("verify-l2", verifier.HandleL2)
	cp.Register("verify-l3", verifier.HandleL3)
	cp.Register("verify-l4", verifier.HandleL4)
	cp.Register("verify-abort", verifier.HandleAbort)
	cp.Register("restore", restorer.HandleRestore)
	cp.Register("restore-abort", restorer.HandleAbort)
	cp.Register("restore-promote", restorer.HandlePromote)
	cp.Register("restore-copy-back", restorer.HandleCopyBack)
	cp.Register("restore-extend", restorer.HandleExtend)
	cp.Register("create-restore-point", rp.HandleCreate)
	cp.Register("verify-restore-point-wal", rp.HandleVerifyWAL)
	cp.Register("describe-state", rp.HandleDescribeState)
	cp.Register("cert-rotate", cp.HandleCertRotate)
	cp.Register("ca-trust-update", cp.HandleCATrustUpdate)
	cp.Register("agent-config-apply", agentconfig.New(deps).HandleApply)

	g.Go(func() error { return cp.Run(gctx) })
	g.Go(func() error { return disc.Run(gctx) })
	g.Go(func() error { return backupsMgr.Run(gctx) })
	g.Go(func() error { return advisor.Run(gctx) })
	g.Go(func() error { return sandboxMgr.Run(gctx) })
	// Out-of-band cert rotation: reload the in-memory cert whenever the
	// files on disk change (Vault Agent, cert-manager, manual swap, …).
	cfg := deps.Config.Get()
	g.Go(func() error {
		return controlplane.WatchCertFiles(gctx, cp.Certs(),
			cfg.Console.CertPath, cfg.Console.KeyPath, deps.Logger)
	})
	// Proactive expiry monitor: warn early enough that an operator (or a
	// future console-driven rotation) has time to react.
	g.Go(func() error { return cp.RunExpiryWatcher(gctx) })

	deps.Logger.Info("supervisor: every subsystem started")
	return g.Wait()
}
