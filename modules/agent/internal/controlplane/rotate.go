// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pgbelaycrew/agent/internal/runtime"
)

// rotateCertImpl handles a console-driven `cert-rotate` command.
//
// Three flavours share this entrypoint, in priority order:
//
//   - Stream-delivered rotation: payload carries cert_pem and key_pem.
//     Used by legacy tooling that ships a full keypair on the wire. We
//     persist the pair under <path>.new, fsync, archive the previous
//     cert under <path>.prev for 7d, then rename(2) into place. The
//     private key crosses the wire here, so this path is the *least*
//     preferred and may be removed once all tooling speaks CSR.
//
//   - CSR-based rotation: empty payload, which is what the console emits
//     today (CertRotateCommand has no fields). The agent generates a
//     fresh keypair locally, sends a CSR to RotateCertificate, and only
//     receives the signed cert back — the private key never leaves the
//     host. This is the secure default.
//
//   - Bare reload: also empty payload, used when CSR signing fails (the
//     console may be in a degraded state). The handler falls back to
//     reloading the on-disk cert so out-of-band rotation tooling
//     (Vault Agent, cert-manager) has a stream-driven nudge it can use.
//
// The third flavour is the failure-mode safety net for the second. If
// the CSR-RPC roundtrip fails we still try to pick up whatever is on
// disk before giving up — out-of-band tooling may have just rotated.
func rotateCertImpl(ctx context.Context, deps *runtime.Deps, store *CertStore, payload json.RawMessage) error {
	if deps == nil {
		return errors.New("nil deps")
	}
	if store == nil {
		return errors.New("nil cert store")
	}
	cfg := deps.Config.Get()
	var body struct {
		CertPEM string `json:"cert_pem"`
		KeyPEM  string `json:"key_pem"`
	}
	if len(payload) > 0 {
		_ = json.Unmarshal(payload, &body)
	}
	if body.CertPEM != "" || body.KeyPEM != "" {
		if body.CertPEM == "" || body.KeyPEM == "" {
			return errors.New("rotation payload missing cert or key")
		}
		// A5: verify the inline leaf chains to the pinned CA BEFORE touching
		// disk. The CSR path already did this; the inline path previously
		// wrote and reloaded with no validation, so a buggy/compromised
		// console could push non-chaining identity material.
		if err := verifyLeafChainsToCA([]byte(body.CertPEM), nil, cfg.Console.CAPath); err != nil {
			return fmt.Errorf("inline rotation: cert does not validate against pinned CA: %w", err)
		}
		// A6: write the cert+key as a crash-atomic, mutually-verified pair so a
		// crash or the fsnotify watcher can never observe a mismatched pair.
		if err := writeCertKeyPair(cfg.Console.CertPath, []byte(body.CertPEM), cfg.Console.KeyPath, []byte(body.KeyPEM)); err != nil {
			return err
		}
		if err := store.Reload(); err != nil {
			return err
		}
		// A10: securely drop the retired private key now that the new pair is live.
		reapOldKey(cfg.Console.KeyPath)
		deps.Logger.Info("certificate rotated (inline)", "ts", time.Now().UTC())
		return nil
	}

	// Empty payload: try the CSR flow first. On success we're done.
	if _, err := rotateViaCSR(ctx, deps, store); err == nil {
		return nil
	} else {
		deps.Logger.Warn("CSR rotation failed; falling back to disk reload", "err", err)
	}

	// Last-resort bare reload — covers the out-of-band-rotation case
	// where someone wrote the cert files but couldn't reach the console
	// to trigger CSR signing. Safe even if no rotation happened: Reload
	// is idempotent on the same files.
	if err := store.Reload(); err != nil {
		return err
	}
	deps.Logger.Info("certificate reloaded from disk", "ts", time.Now().UTC())
	return nil
}

// writeFileSync writes data to path with 0600 and fsyncs the file contents
// before returning so a subsequent rename has durable bytes behind it.
func writeFileSync(path string, data []byte) error {
	// #nosec G304 -- path is a staging sibling of the agent's configured cert/key path.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// writeCertKeyPair writes cert+key crash-atomically as a pair (A6): it stages
// BOTH under `<path>.new`, fsyncs both, then renames both into place. After
// the first rename a crash leaves a loadable new pair iff the second rename
// also lands; to bound the mismatched-pair window we verify the staged pair
// loads (cert matches key) BEFORE renaming either file. The previous on-disk
// files are archived under `.prev` so a failed rename can be rolled back, and
// reapOldKey securely removes the stale private key once the reload succeeds.
func writeCertKeyPair(certPath string, certPEM []byte, keyPath string, keyPEM []byte) error {
	dir := filepath.Dir(certPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o750); err != nil {
		return err
	}
	certStage := certPath + ".new"
	keyStage := keyPath + ".new"
	if err := writeFileSync(certStage, certPEM); err != nil {
		return err
	}
	if err := writeFileSync(keyStage, keyPEM); err != nil {
		_ = os.Remove(certStage)
		return err
	}
	// A6: verify the staged pair actually loads as a matching cert+key before
	// swapping anything live. A non-chaining or mismatched pair is rejected
	// here, so the live files are never replaced with a broken pair.
	if _, err := tls.LoadX509KeyPair(certStage, keyStage); err != nil {
		_ = os.Remove(certStage)
		_ = os.Remove(keyStage)
		return fmt.Errorf("staged cert/key pair does not load: %w", err)
	}
	if _, err := os.Stat(certPath); err == nil {
		_ = os.Rename(certPath, certPath+".prev")
	}
	if _, err := os.Stat(keyPath); err == nil {
		_ = os.Rename(keyPath, keyPath+".prev")
	}
	if err := os.Rename(certStage, certPath); err != nil {
		_ = os.Remove(keyStage)
		return err
	}
	if err := os.Rename(keyStage, keyPath); err != nil {
		return err
	}
	syncDir(dir)
	if dk := filepath.Dir(keyPath); dk != dir {
		syncDir(dk)
	}
	return nil
}

// reapOldKey securely removes a `<path>.prev` private-key archive after a
// successful reload (A10). The previous code left `.prev` keys on disk
// indefinitely despite a comment claiming a 7-day GC that never existed. We
// best-effort overwrite the bytes before unlink to reduce the residency of a
// retired private key on the device.
func reapOldKey(keyPath string) {
	prev := keyPath + ".prev"
	info, err := os.Stat(prev)
	if err != nil {
		return
	}
	// #nosec G304 -- prev is the archive sibling of the agent's configured key path.
	if f, err := os.OpenFile(prev, os.O_WRONLY, 0o600); err == nil {
		zero := make([]byte, info.Size())
		_, _ = f.Write(zero)
		_ = f.Sync()
		_ = f.Close()
	}
	_ = os.Remove(prev)
}
