// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// generateLeafForTest mints a self-signed ECDSA P-256 leaf and writes it
// to disk in PEM form. Good enough to exercise the CertStore without
// dragging in the real CA package.
func generateLeafForTest(t *testing.T, dir string, notAfter time.Time) (certPath, keyPath string) {
	t.Helper()
	const base = "agent"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: base},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, base+".crt")
	keyPath = filepath.Join(dir, base+".key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestCertStore_loadsLeafOnInit(t *testing.T) {
	dir := t.TempDir()
	cert, key := generateLeafForTest(t, dir, time.Now().Add(24*time.Hour))
	store, err := NewCertStore(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf := store.Current()
	if leaf == nil {
		t.Fatal("expected leaf parsed at init")
	}
	if leaf.Subject.CommonName != "agent" {
		t.Fatalf("CN = %q, want agent", leaf.Subject.CommonName)
	}
}

func TestCertStore_GetClientCertificate_returnsLive(t *testing.T) {
	dir := t.TempDir()
	cert, key := generateLeafForTest(t, dir, time.Now().Add(24*time.Hour))
	store, err := NewCertStore(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetClientCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got.Certificate) == 0 {
		t.Fatal("expected a non-nil certificate")
	}
}

func TestCertStore_Reload_swapsAtomically(t *testing.T) {
	dir := t.TempDir()
	cert, key := generateLeafForTest(t, dir, time.Now().Add(24*time.Hour))
	store, err := NewCertStore(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	first := store.Current().SerialNumber.String()

	// Overwrite cert+key with a fresh pair (different serial) and reload.
	_, _ = generateLeafForTest(t, dir, time.Now().Add(48*time.Hour))
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	second := store.Current().SerialNumber.String()
	if first == second {
		t.Fatalf("expected serial to change after reload (still %s)", first)
	}
}

func TestCertStore_Reload_keepsOldOnError(t *testing.T) {
	dir := t.TempDir()
	cert, key := generateLeafForTest(t, dir, time.Now().Add(24*time.Hour))
	store, err := NewCertStore(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	originalSerial := store.Current().SerialNumber.String()

	// Truncate the cert file: Reload must error and leave the live cert
	// untouched. This is the safety property that keeps the agent online
	// even when an external rotation tool writes garbage.
	if err := os.WriteFile(cert, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err == nil {
		t.Fatal("expected Reload to fail on a truncated cert file")
	}
	if store.Current().SerialNumber.String() != originalSerial {
		t.Fatal("Reload error must not mutate live cert")
	}
}
