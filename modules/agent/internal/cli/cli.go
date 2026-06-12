// SPDX-License-Identifier: AGPL-3.0-or-later
// Package cli wires the cobra command tree. The Root() function is the
// composition point used by cmd/agent/main.go.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/pgbelaycrew/agent/internal/config"
	"github.com/pgbelaycrew/agent/internal/runtime"
)

// BuildInfo is populated by main.go from -ldflags.
type BuildInfo struct {
	Version   string
	Commit    string
	BuildDate string
}

// Root constructs the top-level command tree.
func Root(bi BuildInfo, runFunc func(ctx context.Context, deps *runtime.Deps) error) *cobra.Command {
	var configPath string
	var lockPath string

	root := &cobra.Command{
		Use:   "pgbelaycrew-agent",
		Short: "pgBelayCrew agent — local guardian for PostgreSQL backups",
	}
	root.PersistentFlags().StringVar(&configPath, "config", "/etc/pgbelaycrew/agent.toml", "path to the TOML config")
	root.PersistentFlags().StringVar(&lockPath, "lock", "/var/run/pgbelaycrew-agent.pid", "PID lock file")

	root.AddCommand(versionCmd(bi))
	root.AddCommand(runCmd(bi, &configPath, &lockPath, runFunc))
	root.AddCommand(configCmd(&configPath))
	root.AddCommand(diagCmd(&configPath))
	root.AddCommand(enrollCmd(&configPath))
	root.AddCommand(unenrollCmd(&configPath))
	root.AddCommand(updateCmd(&configPath))
	root.AddCommand(doctorCmd(&configPath))
	return root
}

func versionCmd(bi BuildInfo) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version, commit, build date, WAL-G version",
		Run: func(_ *cobra.Command, _ []string) {
			// C18: keep `version` side-effect-free — call walgVersion directly
			// rather than the full Diag (which MkdirAll's the state dir and
			// probes the console). Use config defaults only to locate the wal-g
			// binary path.
			walg := runtime.WalGVersion(context.Background(), config.Defaults().WalG.BinaryPath)
			fmt.Printf("version:    %s\n", bi.Version)
			fmt.Printf("commit:     %s\n", bi.Commit)
			fmt.Printf("build date: %s\n", bi.BuildDate)
			fmt.Printf("wal-g:      %s\n", runtime.OkOr(walg != "", walg, "<not found>"))
		},
	}
}

func runCmd(bi BuildInfo, configPath, lockPath *string, runFunc func(ctx context.Context, deps *runtime.Deps) error) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the agent as a long-lived service",
		RunE: func(_ *cobra.Command, _ []string) error {
			deps, err := runtime.Bootstrap(*configPath, *lockPath, map[string]string{
				"version": bi.Version, "commit": bi.Commit,
			})
			if err != nil {
				return err
			}
			defer deps.Close()
			ctx := deps.Signals.Install(context.Background())
			cfg := deps.Config.Get()
			srv, err := runtime.StartMetricsServer(ctx, cfg.Metrics.Listen, deps.Metrics, deps.Logger)
			if err != nil {
				return err
			}
			defer func() {
				shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutdown)
			}()
			deps.Logger.Info("agent started", "version", bi.Version, "metrics", cfg.Metrics.Listen)
			return runFunc(ctx, deps)
		},
	}
}

func configCmd(configPath *string) *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "Inspect or validate the configuration"}
	c.AddCommand(&cobra.Command{
		Use:   "check",
		Short: "Validate the configuration file",
		RunE: func(_ *cobra.Command, _ []string) error {
			mgr, err := config.NewManager(*configPath)
			if err != nil {
				return err
			}
			cfg := mgr.Get()
			if err := cfg.Validate(); err != nil {
				// C18: return the error so cobra sets the exit code; calling
				// os.Exit(1) inside RunE bypasses cobra's error handling.
				return fmt.Errorf("config invalid: %w", err)
			}
			fmt.Println("config OK")
			return nil
		},
	})
	var redact bool
	printCmd := &cobra.Command{
		Use:   "print",
		Short: "Print the loaded configuration",
		RunE: func(_ *cobra.Command, _ []string) error {
			mgr, err := config.NewManager(*configPath)
			if err != nil {
				return err
			}
			cfg := mgr.Get()
			if redact {
				cfg = cfg.Redact()
			}
			body, _ := json.MarshalIndent(cfg, "", "  ")
			fmt.Println(string(body))
			return nil
		},
	}
	printCmd.Flags().BoolVar(&redact, "redact", false, "mask secret-like fields")
	c.AddCommand(printCmd)
	return c
}

func diagCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "diag",
		Short: "Run a quick environment check (WAL-G, state, certs, console)",
		RunE: func(_ *cobra.Command, _ []string) error {
			mgr, err := config.NewManager(*configPath)
			if err != nil {
				return err
			}
			cfg := mgr.Get()
			report := runtime.Diag(context.Background(), cfg)
			fmt.Print(report.String())
			if report.HasFailures() {
				os.Exit(1)
			}
			return nil
		},
	}
}

// Stubs that EPIC-AG-02 / 09 fill in. Defined here so the CLI tree is
// stable at AG-01 release.
func enrollCmd(configPath *string) *cobra.Command {
	var token, console string
	var force bool
	c := &cobra.Command{
		Use:   "enroll",
		Short: "Enroll the agent against a console using a one-shot token",
		Long: `Enroll registers this agent with the console.

The recommended form is a self-describing token (pgbcv1.…) which bundles
the console URL and the CA fingerprint to pin during the TLS handshake;
no --console flag is needed:

	pgbelaycrew-agent enroll --token=pgbcv1.eyJ1Ijoi…

Legacy raw-secret tokens still work but require --console.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			if token == "" {
				return fmt.Errorf("--token is required")
			}
			return runEnroll(context.Background(), *configPath, console, token, force)
		},
	}
	c.Flags().StringVar(&token, "token", "", "enrollment token (pgbcv1.… or raw legacy secret)")
	c.Flags().StringVar(&console, "console", "", "console URL (only needed for legacy tokens, or to override a pgbcv1 token's embedded URL)")
	c.Flags().BoolVar(&force, "force", false, "revoke any existing cert before enrolling (re-enroll)")
	return c
}

func unenrollCmd(configPath *string) *cobra.Command {
	var keepLogs bool
	c := &cobra.Command{
		Use:   "unenroll",
		Short: "Notify the console + delete local cert/key/state",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runUnenroll(context.Background(), *configPath, keepLogs)
		},
	}
	c.Flags().BoolVar(&keepLogs, "keep-logs", false, "preserve /var/log/pgbelaycrew/* on unenroll")
	return c
}

func updateCmd(configPath *string) *cobra.Command {
	c := &cobra.Command{Use: "update", Short: "Auto-update operations"}
	c.AddCommand(&cobra.Command{
		Use:   "check",
		Short: "Check for a newer signed binary",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runUpdateCheck(context.Background(), *configPath)
		},
	})
	c.AddCommand(&cobra.Command{
		Use:   "apply",
		Short: "Apply a checked update (cosign-verified)",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runUpdateApply(context.Background(), *configPath)
		},
	})
	return c
}

func doctorCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Detect common misconfigurations and propose fixes",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runDoctor(*configPath)
		},
	}
}

// httpClient is shared across CLI commands that hit the console; no shared
// session state, just a small timeout and TLS-by-default.
func httpClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}
