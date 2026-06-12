// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// HandleCATrustUpdate is the registered handler for `ca-trust-update`
// commands. It writes the new CA PEM atomically to console-ca.pem
// (preserving any existing trusted CAs), validates the SPKI fingerprint
// matches the one announced by the console, and sends a CATrustAck back
// over the live stream. The actual `tls.Config.RootCAs` reload happens
// on the next dial — newTransport reads the file on every reconnect, so
// existing streams are deliberately left alone (zero-downtime).
func (m *Manager) HandleCATrustUpdate(ctx context.Context, cmd Command) error {
	var body struct {
		CAPEM       []byte `json:"ca_pem"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return ackErr(ctx, m, body.Fingerprint, fmt.Errorf("decode payload: %w", err))
	}
	if len(body.CAPEM) == 0 {
		return ackErr(ctx, m, body.Fingerprint, errors.New("empty ca_pem"))
	}
	cert, err := parseCAPEM(body.CAPEM)
	if err != nil {
		return ackErr(ctx, m, body.Fingerprint, err)
	}
	// WP-C: the announced-vs-computed fingerprint check below is
	// self-referential (the console supplies both), so it authorizes
	// nothing on its own — the real authentication is that this command
	// arrived over the mTLS stream the agent established against its
	// already-pinned console CA. As defense-in-depth, refuse to add a cert
	// that isn't actually a usable CA: it must assert BasicConstraints
	// CA:TRUE, carry the certSign key usage, and be currently valid. This
	// stops a leaf/garbage cert from being installed as a trust anchor.
	if err := validateTrustAnchor(cert); err != nil {
		return ackErr(ctx, m, body.Fingerprint, err)
	}
	gotFP := caSPKIHex(cert)
	if body.Fingerprint != "" && body.Fingerprint != gotFP {
		return ackErr(ctx, m, body.Fingerprint,
			fmt.Errorf("fingerprint mismatch: announced=%q computed=%q", body.Fingerprint, gotFP))
	}

	caPath := m.deps.Config.Get().Console.CAPath
	if caPath == "" {
		return ackErr(ctx, m, gotFP, errors.New("console.ca_path is empty"))
	}
	if err := appendCAToFile(caPath, body.CAPEM); err != nil {
		return ackErr(ctx, m, gotFP, err)
	}

	// Push a positive ack: the console attributes this fingerprint to
	// the in-flight rotation's to_ca_id and increments propagated_agents.
	ackBody, _ := json.Marshal(map[string]any{
		"ca_fingerprint": gotFP,
		"error":          "",
	})
	if err := m.Send(ctx, "ca.trust.ack", ackBody); err != nil {
		// Disconnect race: the ack will land via the agent_command_queue
		// pattern's natural retry — the next reconnect re-runs the
		// CATrustUpdate (idempotent on disk) and re-acks.
		m.deps.Logger.Warn("ca trust ack send", "err", err)
	}
	m.deps.Logger.Info("CA trust update applied", "fingerprint", gotFP, "path", caPath)
	return nil
}

func ackErr(ctx context.Context, m *Manager, fp string, sendErr error) error {
	body, _ := json.Marshal(map[string]any{
		"ca_fingerprint": fp,
		"error":          sendErr.Error(),
	})
	if aerr := m.Send(ctx, "ca.trust.ack", body); aerr != nil {
		m.deps.Logger.Warn("ca trust nack send", "err", aerr)
	}
	return sendErr
}

// validateTrustAnchor rejects a pushed cert that isn't a usable CA. A
// trust anchor must assert CA:TRUE, be allowed to sign certs, and be
// within its validity window.
func validateTrustAnchor(cert *x509.Certificate) error {
	if !cert.IsCA {
		return errors.New("refusing trust update: certificate is not a CA (BasicConstraints CA:FALSE)")
	}
	if cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("refusing trust update: CA lacks the certSign key usage")
	}
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return fmt.Errorf("refusing trust update: CA not currently valid (notBefore=%s notAfter=%s)",
			cert.NotBefore, cert.NotAfter)
	}
	return nil
}

// parseCAPEM decodes a PEM block, expects exactly one CERTIFICATE block.
func parseCAPEM(b []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("expected PEM CERTIFICATE block")
	}
	return x509.ParseCertificate(block.Bytes)
}

func caSPKIHex(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// appendCAToFile atomically writes the union of the existing on-disk
// console-ca.pem and the new PEM to a `.new` sibling, fsyncs, and
// renames over the original. The rename is atomic on POSIX; readers
// either see the old file or the new one, never a half-written one.
//
// Idempotent: appending a CA whose PEM bytes already appear in the file
// is a no-op (the operation still rewrites the file but the content is
// identical, so the next dial picks up the same pool).
func appendCAToFile(path string, newPEM []byte) error {
	dir := filepath.Dir(path)
	// #nosec G304 -- path is the agent's configured console-ca.pem location, not user input.
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read existing ca: %w", err)
	}
	// A12: dedup on the decoded certificate set (DER), not byte-substring.
	// A CA differing only by trailing whitespace or PEM line-wrapping must NOT
	// be appended again, or the file grows unboundedly on every re-push.
	merged, changed := mergePEM(existing, newPEM)
	if !changed {
		return nil
	}
	tmp, err := os.CreateTemp(dir, ".console-ca.pem.tmp.*")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(merged); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename: %w", err)
	}
	// A11: fsync the parent directory so the rename itself is durable. Without
	// this a crash right after rename(2) can revert to the old trust material.
	syncDir(dir)
	return nil
}

// derCertSet decodes every CERTIFICATE block in a PEM bundle into its raw DER
// bytes. Non-certificate blocks and trailing garbage are ignored so a
// whitespace- or comment-padded bundle still compares equal to its canonical
// form.
func derCertSet(pemBytes []byte) [][]byte {
	var out [][]byte
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return out
		}
		if block.Type == "CERTIFICATE" {
			out = append(out, block.Bytes)
		}
	}
}

// mergePEM returns the union of the existing bundle and newPEM, appending only
// the certificates in newPEM whose DER is not already present. The second
// return value reports whether anything new was added so callers can skip the
// rewrite when the file is already up to date (A12: prevents unbounded growth).
func mergePEM(existing, newPEM []byte) (merged []byte, changed bool) {
	have := derCertSet(existing)
	contains := func(der []byte) bool {
		for _, h := range have {
			if bytes.Equal(h, der) {
				return true
			}
		}
		return false
	}
	out := append([]byte(nil), existing...)
	for _, der := range derCertSet(newPEM) {
		if contains(der) {
			continue
		}
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		have = append(have, der)
		changed = true
	}
	return out, changed
}

// syncDir fsyncs a directory so a preceding rename(2) is durable across a
// crash. Best effort: a missing dir or a filesystem that rejects directory
// fsync (some overlay/tmpfs) is tolerated.
func syncDir(dir string) {
	// #nosec G304 -- dir is the parent of the agent's configured CA/cert path.
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
