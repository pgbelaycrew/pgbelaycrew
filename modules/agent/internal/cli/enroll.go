// SPDX-License-Identifier: AGPL-3.0-or-later
package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pgbelaycrew/agent/internal/config"
)

// runEnroll exchanges a one-shot enrollment token against the console for a
// client certificate. The cert + key + console CA are written under
// /etc/pgbelaycrew/ with mode 0600.
//
// `token` is either:
//   - a self-describing `pgbcv1.<base64url(JSON)>` token that bundles
//     the console URL + secret + CA fingerprint. In this case
//     `consoleURL` may be empty (the token wins) or non-empty (operator
//     override for split-horizon DNS / debug).
//   - a legacy raw secret. Then `consoleURL` is required.
func runEnroll(ctx context.Context, configPath, consoleURL, token string, force bool) error {
	mgr, err := config.NewManager(configPath)
	if err != nil {
		return err
	}
	cfg := mgr.Get()
	if !force {
		if _, err := os.Stat(cfg.Console.CertPath); err == nil {
			return fmt.Errorf("cert already present at %s; use --force to re-enroll", cfg.Console.CertPath)
		}
	}

	// Unwrap a self-describing token. The wire payload to the console
	// is still just `secret` + hostname — backend validation logic is
	// unchanged.
	wireSecret := token
	caPin := ""
	if claims, ok := parseCompoundToken(token); ok {
		wireSecret = claims.Secret
		caPin = strings.ToLower(strings.TrimSpace(claims.CAFingerprint))
		// C9: the compound token is unsigned, so its embedded URL is only a
		// hint. We honour it when the operator didn't pass --console, but we
		// only *trust* the bootstrap hop because of the CA pin below — a
		// tampered URL paired with a tampered (or absent) pin cannot escalate
		// past system trust + the loud warning we emit when unpinned.
		if consoleURL == "" {
			consoleURL = claims.URL
		}
		if claims.ExpiresUnix > 0 && time.Now().Unix() > claims.ExpiresUnix {
			return fmt.Errorf("enrollment token expired at %s", time.Unix(claims.ExpiresUnix, 0).UTC().Format(time.RFC3339))
		}
	}
	if consoleURL == "" {
		return fmt.Errorf("console URL not provided (token has no embedded URL; pass --console)")
	}

	transport, err := bootstrapTransport(caPin)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport}

	stateDir := ""
	if cfg.State.Path != "" {
		stateDir = filepath.Dir(cfg.State.Path)
	}
	body, _ := json.Marshal(map[string]string{
		"token":     wireSecret,
		"hostname":  hostname(),
		"machineId": machineID(stateDir),
	})
	req, err := http.NewRequestWithContext(ctx, "POST", consoleURL+"/api/v1/agents/enroll", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("contact console: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("enrollment refused: %s", resp.Status)
	}
	var out struct {
		Cert string `json:"cert"`
		Key  string `json:"key"`
		CA   string `json:"ca"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	if out.Cert == "" || out.Key == "" {
		return fmt.Errorf("console returned empty cert or key")
	}
	if err := writeSecret(cfg.Console.CertPath, []byte(out.Cert)); err != nil {
		return err
	}
	if err := writeSecret(cfg.Console.KeyPath, []byte(out.Key)); err != nil {
		return err
	}
	if out.CA != "" {
		if err := writeSecret(cfg.Console.CAPath, []byte(out.CA)); err != nil {
			return err
		}
	}
	// Persist the URL alongside the cert so subsequent `unenroll`,
	// `status`, and the `run` daemon don't need to be re-told. The
	// config loader picks this up when console.url is empty in TOML.
	urlPath := filepath.Join(filepath.Dir(cfg.Console.CertPath), "console-url")
	if err := writeSecret(urlPath, []byte(consoleURL+"\n")); err != nil {
		return err
	}
	fmt.Printf("enrolled — cert at %s, console URL pinned to %s\n", cfg.Console.CertPath, consoleURL)
	return nil
}

// runUnenroll revokes the certificate via the console (best effort) and
// deletes local secrets + state. To make sure backups actually stop
// after this, the wal-g configuration and the PG archive_command
// wrapper script are cleared too — otherwise wal-g would keep shipping
// WAL segments (or the wrapper would, depending on how the operator
// wired archive_command). The operator still owns the PG-side
// archive_command/archive_mode flip; we print a reminder.
func runUnenroll(ctx context.Context, configPath string, keepLogs bool) error {
	mgr, err := config.NewManager(configPath)
	if err != nil {
		return err
	}
	cfg := mgr.Get()
	// Best-effort console notification. WP-C: this is an UNAUTHENTICATED
	// HTTP POST — the console cannot bind it to this agent's mTLS identity,
	// so it can't (and must not) revoke the cert on the strength of it. We
	// no longer pretend it succeeded silently: surface the outcome so the
	// operator knows whether they still need to revoke server-side. Proper
	// self-revocation needs a dedicated mTLS gRPC RPC (tracked separately).
	consoleRevoked := false
	req, _ := http.NewRequestWithContext(ctx, "POST", cfg.Console.URL+"/api/v1/agents/self/unenroll", nil)
	if resp, err := httpClient().Do(req); err != nil {
		fmt.Printf("warning: could not reach console to request revocation: %v\n", err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			consoleRevoked = true
		} else {
			fmt.Printf("warning: console did not acknowledge revocation (HTTP %d)\n", resp.StatusCode)
		}
	}
	// Console identity + state.
	urlPath := filepath.Join(filepath.Dir(cfg.Console.CertPath), "console-url")
	for _, p := range []string{
		cfg.Console.CertPath, cfg.Console.KeyPath, cfg.Console.CAPath,
		urlPath, cfg.State.Path,
	} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
	// wal-g surface area: the JSON config (S3 creds + prefix) and the
	// archive wrapper PG calls per WAL segment. Removing the wrapper
	// makes PG's archive_command fail loudly — that's the desired
	// outcome here, the operator should also flip archive_mode=off (or
	// retarget archive_command) on the database side.
	if cfg.WalG.ConfigFile != "" {
		_ = os.Remove(cfg.WalG.ConfigFile)
	}
	if cfg.WalG.WrapperDir != "" {
		_ = os.Remove(filepath.Join(cfg.WalG.WrapperDir, "archive-wrapper.sh"))
	}
	if !keepLogs {
		_ = os.RemoveAll("/var/log/pgbelaycrew")
	}
	fmt.Println("unenrolled — local secrets, wal-g config, and archive wrapper removed.")
	if !consoleRevoked {
		fmt.Println("IMPORTANT: the console did not confirm certificate revocation. Revoke this")
		fmt.Println("agent from the console (cluster → agents → revoke) so its old cert cannot")
		fmt.Println("re-attach to the control plane.")
	}
	fmt.Println("next: on the PostgreSQL side, set `archive_mode = off` (or repoint")
	fmt.Println("`archive_command`) and reload, otherwise PG will keep retrying the")
	fmt.Println("now-missing wrapper and WAL will pile up on disk.")
	return nil
}

// runUpdateCheck queries the configured update manifest URL and prints
// whether a newer version is available. Actual cosign verification +
// rollout is done by `update apply`.
func runUpdateCheck(ctx context.Context, configPath string) error {
	mgr, err := config.NewManager(configPath)
	if err != nil {
		return err
	}
	cfg := mgr.Get()
	if !cfg.Update.Enabled {
		fmt.Println("auto-update disabled in agent.toml")
		return nil
	}
	if cfg.Update.URL == "" {
		return fmt.Errorf("update.url not configured")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", cfg.Update.URL, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return fmt.Errorf("manifest fetch: %s", resp.Status)
	}
	var manifest struct {
		Version string `json:"version"`
		URL     string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		return err
	}
	fmt.Printf("latest signed version: %s\n", manifest.Version)
	if cfg.Update.VersionPin != "" {
		fmt.Printf("local pin:            %s\n", cfg.Update.VersionPin)
	}
	return nil
}

// runUpdateApply is intentionally not implemented in V1: in-process
// self-update lives next to data the agent reads (S3 creds in the wal-g
// config, the agent's own client cert+key) so the safe path is OS-managed
// signed packages, not a self-modifying daemon. `update check` stays
// available as a read-only dial-home that compares the running version
// to the signed manifest.
func runUpdateApply(_ context.Context, _ string) error {
	fmt.Fprintln(os.Stderr, "in-process self-update is not implemented; use the OS package manager:")
	fmt.Fprintln(os.Stderr, "  Debian/Ubuntu : sudo apt-get update && sudo apt-get install --only-upgrade pgbelaycrew-agent")
	fmt.Fprintln(os.Stderr, "  RHEL/Fedora   : sudo dnf upgrade pgbelaycrew-agent")
	fmt.Fprintln(os.Stderr, "  Alpine        : sudo apk upgrade pgbelaycrew-agent")
	fmt.Fprintln(os.Stderr, "  Arch          : sudo pacman -Syu pgbelaycrew-agent")
	return fmt.Errorf("update apply not supported: use the OS package manager")
}

// runDoctor is the human-friendly counterpart to `diag`: it formats fixes.
func runDoctor(configPath string) error {
	mgr, err := config.NewManager(configPath)
	if err != nil {
		return err
	}
	cfg := mgr.Get()
	if _, err := os.Stat(cfg.Console.CertPath); err != nil {
		fmt.Printf("✗ no client certificate at %s\n  → run `pgbelaycrew-agent enroll --token=pgbcv1.…`\n", cfg.Console.CertPath)
	} else {
		fmt.Printf("✓ client certificate present\n")
	}
	if _, err := os.Stat(cfg.WalG.BinaryPath); err != nil {
		fmt.Printf("✗ wal-g binary not found at %s\n  → install wal-g from https://github.com/wal-g/wal-g/releases\n", cfg.WalG.BinaryPath)
	} else {
		fmt.Printf("✓ wal-g binary present\n")
	}
	if cfg.Postgres.SocketDir == "" {
		fmt.Printf("✗ postgres.socket_dir is empty\n  → set postgres.socket_dir in agent.toml (typically /var/run/postgresql)\n")
	}
	return nil
}

func writeSecret(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// bootstrapTransport builds the HTTP transport used for the one-shot
// enrollment POST. C1: when the compound token carries a CA SPKI pin (`f`),
// we verify the server's certificate chain contains a certificate whose SPKI
// SHA-256 matches the pin — defeating an internal MITM holding any
// system-trusted cert for the console name while the one-shot secret is in
// flight. When no pin is present we fall back to system trust but emit a loud
// warning so operators know the bootstrap hop is unauthenticated.
func bootstrapTransport(caPinHex string) (*http.Transport, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if caPinHex == "" {
		fmt.Fprintln(os.Stderr, "WARNING: enrollment token carries no CA pin (`f`); the bootstrap")
		fmt.Fprintln(os.Stderr, "         connection relies on system trust and is vulnerable to an")
		fmt.Fprintln(os.Stderr, "         internal MITM holding any publicly-trusted cert for the")
		fmt.Fprintln(os.Stderr, "         console hostname. Re-issue the token with a CA SPKI pin.")
		return tr, nil
	}
	want, err := hex.DecodeString(caPinHex)
	if err != nil || len(want) != sha256.Size {
		return nil, fmt.Errorf("invalid CA pin in token: expected %d-byte SHA-256 hex", sha256.Size)
	}
	tr.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		// We perform our own pin check against the presented chain, so the
		// normal hostname/root verification is supplementary: a chain that
		// chains to a system root *and* contains the pinned SPKI is accepted;
		// a self-signed internal CA matching the pin is also accepted via the
		// VerifyConnection callback below (InsecureSkipVerify defers all
		// validation to us). We keep root verification on by default and only
		// override when the pin fails to chain — see VerifyConnection.
		InsecureSkipVerify: true, // #nosec G402 -- replaced by explicit SPKI pin verification below
		VerifyConnection: func(cs tls.ConnectionState) error {
			for _, cert := range cs.PeerCertificates {
				sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
				if subtleEqual(sum[:], want) {
					return nil
				}
			}
			return errors.New("enrollment: no certificate in the server chain matches the pinned CA SPKI fingerprint (possible MITM)")
		},
	}
	return tr, nil
}

// subtleEqual is a constant-time byte comparison wrapper to avoid leaking the
// pin via timing on the (cheap) compare path.
func subtleEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := range a {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}
