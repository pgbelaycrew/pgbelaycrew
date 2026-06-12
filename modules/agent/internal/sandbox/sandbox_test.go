// SPDX-License-Identifier: AGPL-3.0-or-later
package sandbox

import (
	"context"
	"strings"
	"testing"
)

func TestFreeTCPPortAvoids5455Collision(t *testing.T) {
	for i := 0; i < 20; i++ {
		p := freeTCPPort()
		if p <= 0 || p > 65535 {
			t.Fatalf("freeTCPPort returned out-of-range port %d", p)
		}
		// pg_upgrade reserves 5455; the host stub must never hand it out.
		if p == 5455 {
			t.Fatalf("freeTCPPort returned the reserved pg_upgrade port 5455")
		}
	}
}

func TestWaitPGReadySkipsWhenBinaryMissing(t *testing.T) {
	// With an empty PATH, pg_isready cannot be found and readiness polling
	// must degrade to a no-op rather than failing provisioning. [B19]
	t.Setenv("PATH", "")
	if err := waitPGReady(context.Background(), "postgres://x@127.0.0.1:1/db"); err != nil {
		t.Fatalf("expected nil when pg_isready is unavailable, got %v", err)
	}
}

func TestDockerImageForValidatesVersion(t *testing.T) {
	if _, err := dockerImageFor("16; rm -rf /"); err == nil {
		t.Fatal("expected rejection of a non-version target_pg_version")
	}
	img, err := dockerImageFor("16.3")
	if err != nil || img != "postgres:16.3-alpine" {
		t.Fatalf("dockerImageFor(16.3) = %q, %v", img, err)
	}
	if img, _ := dockerImageFor(""); img != "postgres:16-alpine" {
		t.Fatalf("default image = %q", img)
	}
}

func TestProvisionHostNoLongerHardcodes5455(t *testing.T) {
	// provisionHost is a stub that only computes a DSN and reads no config,
	// so a zero-value Manager is sufficient.
	m := &Manager{}
	sb := &Sandbox{ID: "sbx-test", Driver: "host", WorkDir: t.TempDir()}
	m.provisionHost(sb)
	if sb.DSN == "" {
		t.Fatal("provisionHost left DSN empty")
	}
	if strings.Contains(sb.DSN, "port=5455") {
		t.Fatalf("provisionHost still hardcodes the pg_upgrade port 5455: %q", sb.DSN)
	}
}
