// SPDX-License-Identifier: AGPL-3.0-or-later
package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/pgbelaycrew/agent/internal/config"
)

// DiagReport groups every check `pgbelaycrew-agent diag` performs.
type DiagReport struct {
	WalGFound        bool
	WalGVersion      string
	StateDir         string
	StateWritable    bool
	CertPresent      bool
	ConsoleReachable bool
	ConsoleErr       string
}

// HasFailures returns true if any check fails (used to set the CLI exit code).
func (r DiagReport) HasFailures() bool {
	return !r.WalGFound || !r.StateWritable
}

// String renders the report in a human-readable form.
func (r DiagReport) String() string {
	b := &strings.Builder{}
	fmt.Fprintf(b, "WAL-G:           %s\n", OkOr(r.WalGFound, r.WalGVersion, "missing"))
	fmt.Fprintf(b, "state dir:       %s\n", OkOr(r.StateWritable, r.StateDir, r.StateDir+" (read-only?)"))
	fmt.Fprintf(b, "client cert:     %s\n", presentOr(r.CertPresent))
	if r.ConsoleErr != "" {
		fmt.Fprintf(b, "console:         unreachable (%s)\n", r.ConsoleErr)
	} else {
		fmt.Fprintf(b, "console:         %s\n", OkOr(r.ConsoleReachable, "reachable", "unreachable"))
	}
	return b.String()
}

// OkOr returns yes when ok is true, otherwise no. Exported so the cli
// package can share a single definition (C17).
func OkOr(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

func presentOr(ok bool) string {
	if ok {
		return "present"
	}
	return "missing"
}

// Diag runs the diagnostics. The connection probe to the console is best-
// effort: timeouts do not turn the report into a hard failure.
func Diag(ctx context.Context, cfg *config.Config) DiagReport {
	r := DiagReport{StateDir: cfg.State.Path}
	if v, err := walgVersion(ctx, cfg.WalG.BinaryPath); err == nil {
		r.WalGFound = true
		r.WalGVersion = v
	}
	r.StateWritable = isWritable(cfg.State.Path)
	if _, err := os.Stat(cfg.Console.CertPath); err == nil {
		r.CertPresent = true
	}
	// console probe: best-effort TCP dial, no TLS — the controlplane handles
	// the real mTLS handshake. A reachable TCP socket is the most we can
	// honestly assert here.
	r.ConsoleReachable, r.ConsoleErr = consoleProbe(ctx, cfg.Console.URL)
	return r
}

// WalGVersion returns the `wal-g --version` string for the binary at path,
// or "" if it can't be determined. Exported so callers outside this
// package (the config advisor's snapshot builder) can fold the version
// into the canonical drift hash without re-implementing the probe.
func WalGVersion(ctx context.Context, path string) string {
	v, err := walgVersion(ctx, path)
	if err != nil {
		return ""
	}
	return v
}

func walgVersion(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", errors.New("walg binary path empty")
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, path, "--version").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func isWritable(path string) bool {
	dir := path
	if i := strings.LastIndex(path, "/"); i > 0 {
		dir = path[:i]
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return false
	}
	tmp := dir + "/.pgbc-write-test"
	// #nosec G304 -- writability probe; tmp is a fixed leaf under the agent's own dir.
	f, err := os.Create(tmp)
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(tmp)
	return true
}

// consoleProbe does a best-effort TCP dial of the console host:port and
// reports whether the socket is reachable. It does NOT perform a TLS
// handshake or any application-level check — the controlplane owns the real
// mTLS handshake. Reachability is bounded by the caller's ctx (with a short
// internal cap) so diag never hangs.
func consoleProbe(ctx context.Context, rawURL string) (bool, string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false, fmt.Sprintf("parse console url: %v", err)
	}
	if u.Scheme != "https" {
		return false, "url scheme must be https"
	}
	host := u.Host
	if host == "" {
		return false, "console url has no host"
	}
	if u.Port() == "" {
		host = net.JoinHostPort(host, "443")
	}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(dctx, "tcp", host)
	if err != nil {
		return false, err.Error()
	}
	_ = conn.Close()
	return true, ""
}
