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

func makePEM(t *testing.T, cn string) (*x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestAppendCAToFile_createsWhenMissing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ca.pem")
	_, pemBytes := makePEM(t, "ca-1")
	if err := appendCAToFile(p, pemBytes); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(pemBytes) {
		t.Fatalf("expected file to equal new PEM, got %s", got)
	}
}

func TestAppendCAToFile_idempotent(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ca.pem")
	_, pemBytes := makePEM(t, "ca-1")
	if err := appendCAToFile(p, pemBytes); err != nil {
		t.Fatal(err)
	}
	if err := appendCAToFile(p, pemBytes); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(pemBytes) {
		t.Fatalf("idempotent append should not duplicate: %s", got)
	}
}

func TestAppendCAToFile_appendsDistinctCert(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ca.pem")
	_, pem1 := makePEM(t, "ca-1")
	_, pem2 := makePEM(t, "ca-2")
	if err := appendCAToFile(p, pem1); err != nil {
		t.Fatal(err)
	}
	if err := appendCAToFile(p, pem2); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !pemContainsCert(got, pem1) || !pemContainsCert(got, pem2) {
		t.Fatalf("file should contain both CAs, got %s", got)
	}
}

// pemContainsCert reports whether every CERTIFICATE in needle appears (by DER)
// in haystack. Mirrors the DER-aware dedup the production code uses (A12).
func pemContainsCert(haystack, needle []byte) bool {
	have := derCertSet(haystack)
	for _, n := range derCertSet(needle) {
		found := false
		for _, h := range have {
			if string(h) == string(n) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestCASPKIHex_stableAcrossCalls(t *testing.T) {
	cert, _ := makePEM(t, "ca-1")
	a := caSPKIHex(cert)
	b := caSPKIHex(cert)
	if a != b || len(a) != 64 {
		t.Fatalf("expected stable 64-hex SPKI, got a=%q b=%q", a, b)
	}
}

func TestParseCAPEM_rejectsNonCertBlock(t *testing.T) {
	if _, err := parseCAPEM([]byte("not a pem")); err == nil {
		t.Fatal("expected error on garbage input")
	}
	bad := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("x")})
	if _, err := parseCAPEM(bad); err == nil {
		t.Fatal("expected error on non-CERTIFICATE block")
	}
}
