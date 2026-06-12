// SPDX-License-Identifier: AGPL-3.0-or-later
package backups

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pgbelaycrew/agent/internal/config"
	agentruntime "github.com/pgbelaycrew/agent/internal/runtime"
)

// writeScript drops an executable shell script and returns its path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "wal-g")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func depsWithBinary(t *testing.T, bin string, maxDur time.Duration) *agentruntime.Deps {
	t.Helper()
	mgr, err := config.NewManager("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := mgr.Get()
	cfg.WalG.BinaryPath = bin
	cfg.WalG.MaxDuration = maxDur
	// NewManager(nil-file) returns defaults; mutate the live snapshot in
	// place since Get() hands back the same pointer when no file is set.
	return &agentruntime.Deps{Config: mgr, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// B13: a wal-g that never exits must be killed at MaxDuration and surface a
// deadline error rather than wedging the caller forever.
func TestRunWalgTimesOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test")
	}
	bin := writeScript(t, "sleep 30\n")
	deps := depsWithBinary(t, bin, 200*time.Millisecond)

	start := time.Now()
	err := runWalg(context.Background(), deps, []string{"backup-push"}, nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("runWalg did not honor MaxDuration; took %s", elapsed)
	}
	if !strings.Contains(err.Error(), "max duration") {
		t.Fatalf("expected a 'max duration' error, got %v", err)
	}
}

// A fast-exiting wal-g succeeds well under the cap.
func TestRunWalgSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test")
	}
	bin := writeScript(t, "echo done\n")
	deps := depsWithBinary(t, bin, time.Minute)
	if err := runWalg(context.Background(), deps, []string{"backup-list"}, nil); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
}

// B18: a line longer than the 1 MiB buffer must be reported (scanner.Err),
// not silently swallowed. We can't easily assert the log here, but we verify
// pumpOutput returns cleanly (doesn't hang/panic) on an over-long line.
func TestPumpOutputOverLongLine(t *testing.T) {
	mgr, _ := config.NewManager("")
	deps := &agentruntime.Deps{Config: mgr, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	// 2 MiB single line with no newline → exceeds the 1 MiB cap.
	big := bytes.Repeat([]byte("a"), 2*1024*1024)
	done := make(chan struct{})
	go func() {
		pumpOutput(deps, bytes.NewReader(big), "stdout", nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpOutput hung on an over-long line")
	}
}
