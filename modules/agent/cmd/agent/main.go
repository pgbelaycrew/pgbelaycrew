// SPDX-License-Identifier: AGPL-3.0-or-later
// Package main is the pgBelayCrew agent entrypoint.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/pgbelaycrew/agent/internal/cli"
	"github.com/pgbelaycrew/agent/internal/runtime"
	"github.com/pgbelaycrew/agent/internal/supervisor"
)

// Build metadata, populated by goreleaser/Makefile via -ldflags.
var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

func main() {
	root := cli.Root(cli.BuildInfo{Version: version, Commit: commit, BuildDate: buildDate}, runService)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

// runService starts the long-lived agent: heartbeat + control plane +
// schedulers + workers. The supervisor package wires the moving parts.
func runService(ctx context.Context, deps *runtime.Deps) error {
	return supervisor.Run(ctx, deps)
}
