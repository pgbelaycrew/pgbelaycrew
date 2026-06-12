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

// selfSignedPair returns a matching (cert PEM, key PEM) self-signed pair.
func selfSignedPair(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "pair"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestWriteCertKeyPair_atomicAndReap(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "agent.crt")
	keyPath := filepath.Join(dir, "agent.key")
	// Seed an existing pair so the .prev archive path is exercised.
	c0, k0 := selfSignedPair(t)
	if err := os.WriteFile(certPath, c0, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, k0, 0o600); err != nil {
		t.Fatal(err)
	}
	c1, k1 := selfSignedPair(t)
	if err := writeCertKeyPair(certPath, c1, keyPath, k1); err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParseCertificate(derCertSet(mustRead(t, certPath))[0]); err != nil {
		t.Fatalf("new cert not loadable: %v", err)
	}
	// A10: the retired key .prev must be securely removed after the swap.
	reapOldKey(keyPath)
	if _, err := os.Stat(keyPath + ".prev"); !os.IsNotExist(err) {
		t.Fatalf("expected key .prev to be reaped, stat err=%v", err)
	}
}

func TestWriteCertKeyPair_rejectsMismatch(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "agent.crt")
	keyPath := filepath.Join(dir, "agent.key")
	c1, _ := selfSignedPair(t)
	_, k2 := selfSignedPair(t) // key from a different keypair
	if err := writeCertKeyPair(certPath, c1, keyPath, k2); err == nil {
		t.Fatal("expected mismatched cert/key pair to be rejected before swap")
	}
	// Neither live file should have been created from a rejected pair.
	if _, err := os.Stat(certPath); !os.IsNotExist(err) {
		t.Fatalf("cert should not be live after rejection, err=%v", err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("key should not be live after rejection, err=%v", err)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
