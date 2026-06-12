// SPDX-License-Identifier: AGPL-3.0-or-later
package cli

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// machineID returns a stable per-host identifier the console uses to
// detect duplicate enrollments (cloned VMs, hostname reuse after a
// reinstall). Resolution order:
//
//  1. /etc/machine-id (systemd, present on every modern Linux —
//     including Alpine and the validation containers)
//  2. /var/lib/dbus/machine-id (older non-systemd hosts)
//  3. ${stateDir}/machine-id — agent-generated UUID written once and
//     reused on subsequent enrollments. Last-resort for minimal
//     containers without either of the above.
//
// Returns "" when none of the above succeed; the backend treats an empty
// machineID as a legacy enrollment and falls back to hostname-only
// dedup. We never panic — failing to derive a machine_id should not
// block enrollment.
func machineID(stateDir string) string {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if id := readTrimmed(p); id != "" {
			return id
		}
	}
	if stateDir == "" {
		return ""
	}
	fallback := filepath.Join(stateDir, "machine-id")
	if id := readTrimmed(fallback); id != "" {
		return id
	}
	// Generate one and persist it. Random 16 bytes hex-encoded matches
	// the systemd format (32 lowercase hex chars).
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	id := hex.EncodeToString(raw[:])
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return id
	}
	_ = os.WriteFile(fallback, []byte(id+"\n"), 0o600)
	return id
}

func readTrimmed(path string) string {
	// #nosec G304 -- path is one of three agent-controlled machine-id locations.
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
