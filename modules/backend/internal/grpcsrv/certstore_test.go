// SPDX-License-Identifier: AGPL-3.0-or-later
package grpcsrv

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIssuer implements serverCertIssuer using a self-signed CA. Each call
// gets a fresh leaf with a unique serial; the lifetime is configurable so
// tests can drive the "near-expiry" branch.
type fakeIssuer struct {
	caCert   *x509.Certificate
	caKey    *ecdsa.PrivateKey
	lifetime time.Duration
	calls    atomic.Int32
}

func newFakeIssuer(t *testing.T, lifetime time.Duration) *fakeIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake CA"},
		NotBefore:             time.Now().Add(-1 * time.Minute),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeIssuer{caCert: caCert, caKey: key, lifetime: lifetime}
}

func (f *fakeIssuer) IssueServerCert(commonName string, dnsNames []string) ([]byte, []byte, error) {
	f.calls.Add(1)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().Add(f.lifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.caCert, &leafKey.PublicKey, f.caKey)
	if err != nil {
		return nil, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return nil, nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

func TestServerCertStore_seedsAndServesViaCallback(t *testing.T) {
	issuer := newFakeIssuer(t, 24*time.Hour)
	store, err := newServerCertStore(issuer, []string{"console", "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got.Certificate) == 0 {
		t.Fatal("expected GetCertificate to return a non-empty cert")
	}
	if store.current().Subject.CommonName != "console" {
		t.Fatalf("CN = %q, want console", store.current().Subject.CommonName)
	}
}

func TestServerCertStore_renewsWhenPastTwoThirdsLifetime(t *testing.T) {
	// Lifetime is small enough that we can place ourselves past the 2/3
	// threshold with a sleep, but large enough that the cert is still
	// valid (not expired) when checkAndRenew runs.
	issuer := newFakeIssuer(t, 300*time.Millisecond)
	store, err := newServerCertStore(issuer, nil)
	if err != nil {
		t.Fatal(err)
	}
	originalSerial := store.current().SerialNumber.String()

	// Past 2/3 of 300ms = past 200ms. Sleep 220ms to enter the renewal
	// window without crossing NotAfter.
	time.Sleep(220 * time.Millisecond)

	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	store.checkAndRenew(issuer, silent)

	if store.current().SerialNumber.String() == originalSerial {
		t.Fatal("expected cert to be re-minted past 2/3 lifetime")
	}
	if issuer.calls.Load() != 2 {
		t.Fatalf("issuer called %d times, want 2 (initial + renewal)", issuer.calls.Load())
	}
}

func TestServerCertStore_skipsRenewalWhenFresh(t *testing.T) {
	issuer := newFakeIssuer(t, time.Hour)
	store, err := newServerCertStore(issuer, nil)
	if err != nil {
		t.Fatal(err)
	}
	originalSerial := store.current().SerialNumber.String()
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	store.checkAndRenew(issuer, silent)
	if store.current().SerialNumber.String() != originalSerial {
		t.Fatal("fresh cert should not be re-minted")
	}
	if issuer.calls.Load() != 1 {
		t.Fatalf("issuer called %d times, want 1", issuer.calls.Load())
	}
}

// failingIssuer covers the "renewal blip" path: an issuer that errors on
// every call after the first. The store must keep the previously-loaded
// cert so the gRPC server stays online while operators investigate.
type failingIssuer struct {
	inner  *fakeIssuer
	failed atomic.Bool
}

func (f *failingIssuer) IssueServerCert(cn string, dns []string) ([]byte, []byte, error) {
	if f.failed.Load() {
		return nil, nil, errors.New("boom")
	}
	return f.inner.IssueServerCert(cn, dns)
}

func TestServerCertStore_renewalErrorPreservesLiveCert(t *testing.T) {
	issuer := &failingIssuer{inner: newFakeIssuer(t, 200*time.Millisecond)}
	store, err := newServerCertStore(issuer, nil)
	if err != nil {
		t.Fatal(err)
	}
	originalSerial := store.current().SerialNumber.String()
	issuer.failed.Store(true)

	time.Sleep(160 * time.Millisecond) // past 2/3
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	store.checkAndRenew(issuer, silent)

	if store.current().SerialNumber.String() != originalSerial {
		t.Fatal("renewal failure must not mutate live cert")
	}
}

func TestServerCertStore_RunRenewalLoop_exitsOnContextCancel(t *testing.T) {
	issuer := newFakeIssuer(t, time.Hour)
	store, err := newServerCertStore(issuer, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() {
		store.RunRenewalLoop(ctx, issuer, silent)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunRenewalLoop did not exit on context cancel")
	}
}
