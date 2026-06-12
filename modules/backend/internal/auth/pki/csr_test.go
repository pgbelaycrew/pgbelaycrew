// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"strings"
	"testing"
)

func generateCSR(t *testing.T, key any, sigAlg x509.SignatureAlgorithm) []byte {
	t.Helper()
	tmpl := &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: "agent-test"},
		SignatureAlgorithm: sigAlg,
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func TestParseAndValidateCSR_acceptsP256ECDSA(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr := generateCSR(t, key, x509.ECDSAWithSHA256)
	got, err := parseAndValidateCSR(csr)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject.CommonName != "agent-test" {
		t.Fatalf("unexpected CN %q", got.Subject.CommonName)
	}
}

func TestParseAndValidateCSR_rejectsRSAKey(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	csr := generateCSR(t, key, x509.SHA256WithRSA)
	_, err := parseAndValidateCSR(csr)
	if err == nil {
		t.Fatal("expected RSA key to be rejected")
	}
	if !strings.Contains(err.Error(), "ECDSA") {
		t.Fatalf("error should mention ECDSA, got %v", err)
	}
}

func TestParseAndValidateCSR_rejectsP384Curve(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	csr := generateCSR(t, key, x509.ECDSAWithSHA384)
	_, err := parseAndValidateCSR(csr)
	if err == nil {
		t.Fatal("expected P-384 to be rejected (policy: P-256 only)")
	}
	if !strings.Contains(err.Error(), "P-256") {
		t.Fatalf("error should name the required curve, got %v", err)
	}
}

func TestParseAndValidateCSR_rejectsTamperedSignature(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr := generateCSR(t, key, x509.ECDSAWithSHA256)
	// Decode and flip a bit inside the signed body. CheckSignature must
	// reject it: that's the proof-of-private-key-possession property.
	block, _ := pem.Decode(csr)
	if block == nil {
		t.Fatal("decode")
	}
	tampered := append([]byte(nil), block.Bytes...)
	// Flip a byte in the middle of the structure (avoids hitting only
	// length prefixes which might still parse cleanly).
	tampered[len(tampered)/2] ^= 0x01
	bad := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: tampered})
	if _, err := parseAndValidateCSR(bad); err == nil {
		t.Fatal("expected tampered CSR to be rejected")
	}
}

func TestParseAndValidateCSR_rejectsWrongPEMType(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "x"}, SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, key)
	wrong := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if _, err := parseAndValidateCSR(wrong); err == nil {
		t.Fatal("expected wrong PEM type to be rejected")
	}
}

func TestParseAndValidateCSR_rejectsGarbage(t *testing.T) {
	if _, err := parseAndValidateCSR([]byte("not a CSR")); err == nil {
		t.Fatal("expected garbage input to be rejected")
	}
}
