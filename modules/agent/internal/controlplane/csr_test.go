// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/pgbelaycrew/agent/internal/config"
	"github.com/pgbelaycrew/agent/internal/metrics"
	"github.com/pgbelaycrew/agent/internal/runtime"
	pb "github.com/pgbelaycrew/agent/proto/pgbelaycrewv1"
)

// ---------------- helpers ----------------

type fakePKI struct {
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPEM  []byte
}

func newFakePKI(t *testing.T) *fakePKI {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(der)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return &fakePKI{caCert: caCert, caKey: caKey, caPEM: caPEM}
}

// issueLeaf signs a leaf cert for the given pubkey. Returns errors so it
// can be invoked safely from the gRPC handler goroutine where t.Fatal
// would deadlock the test.
func (f *fakePKI) issueLeaf(pub any, cn string, eku x509.ExtKeyUsage, lifetime time.Duration) ([]byte, []byte, error) {
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(lifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{eku},
		DNSNames:              []string{"localhost", cn},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, f.caCert, pub, f.caKey)
	if err != nil {
		return nil, nil, err
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cert, fingerprintHex(der), nil
}

func (f *fakePKI) mustIssueLeaf(t *testing.T, pub any, cn string, eku x509.ExtKeyUsage, lifetime time.Duration) ([]byte, []byte) {
	t.Helper()
	cert, fp, err := f.issueLeaf(pub, cn, eku, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	return cert, fp
}

func fingerprintHex(certDER []byte) []byte {
	sum := sha256.Sum256(certDER)
	return []byte(hex.EncodeToString(sum[:]))
}

func writeKey(t *testing.T, path string, key *ecdsa.PrivateKey) {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ---------------- fake gRPC server ----------------

type fakeAgentService struct {
	pb.UnimplementedAgentServiceServer
	pki         *fakePKI
	gotCSRs     atomic.Int32
	lastNewCert []byte
	lastNewFP   string
}

func (s *fakeAgentService) RotateCertificate(_ context.Context, req *pb.RotateCertificateRequest) (*pb.RotateCertificateResponse, error) {
	s.gotCSRs.Add(1)
	block, _ := pem.Decode(req.GetCsrPem())
	if block == nil {
		return nil, fmt.Errorf("bad PEM")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, err
	}
	cert, fpBytes, err := s.pki.issueLeaf(csr.PublicKey, csr.Subject.CommonName, x509.ExtKeyUsageClientAuth, 90*24*time.Hour)
	if err != nil {
		return nil, err
	}
	s.lastNewCert = cert
	s.lastNewFP = string(fpBytes)
	leaf, _ := x509.ParseCertificate(decodePEM(cert))
	return &pb.RotateCertificateResponse{
		CertPem:      cert,
		CaChainPem:   s.pki.caPEM,
		NotAfterUnix: leaf.NotAfter.Unix(),
		Fingerprint:  s.lastNewFP,
	}, nil
}

func decodePEM(p []byte) []byte {
	block, _ := pem.Decode(p)
	if block == nil {
		return nil
	}
	return block.Bytes
}

// startFakeConsole spins up an mTLS gRPC server on a local port and
// returns the listener address + the service handle (for assertions).
func startFakeConsole(t *testing.T, pki *fakePKI) (string, *fakeAgentService, func()) {
	t.Helper()
	srvKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srvCertPEM, _ := pki.mustIssueLeaf(t, &srvKey.PublicKey, "localhost", x509.ExtKeyUsageServerAuth, time.Hour)
	srvDER, _ := x509.MarshalECPrivateKey(srvKey)
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvDER})
	srvCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pki.caPEM)
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		MinVersion:   tls.VersionTLS13,
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc := &fakeAgentService{pki: pki}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))
	pb.RegisterAgentServiceServer(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	return lis.Addr().String(), svc, func() { srv.Stop() }
}

// ---------------- the actual test ----------------

func TestRotateViaCSR_endToEnd(t *testing.T) {
	pki := newFakePKI(t)
	addr, svc, stop := startFakeConsole(t, pki)
	defer stop()

	// Provision the agent's *current* cert (written to disk so the
	// CertStore loads it on init) signed by the same fake CA, so the
	// mTLS handshake against the fake console succeeds.
	dir := t.TempDir()
	agentKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agentCertPEM, _ := pki.mustIssueLeaf(t, &agentKey.PublicKey, "agent", x509.ExtKeyUsageClientAuth, 24*time.Hour)
	certPath := filepath.Join(dir, "agent.crt")
	keyPath := filepath.Join(dir, "agent.key")
	caPath := filepath.Join(dir, "console-ca.pem")
	if err := os.WriteFile(certPath, agentCertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	writeKey(t, keyPath, agentKey)
	if err := os.WriteFile(caPath, pki.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a config Manager pointing at the temp paths and the fake
	// server. NewManager re-uses the production parsing path so we
	// exercise it end-to-end.
	cfgPath := filepath.Join(dir, "agent.toml")
	tomlBody := fmt.Sprintf(`
[console]
url = "%s"
cert_path = "%s"
key_path = "%s"
ca_path = "%s"
subject_cn = "localhost"
`, addr, certPath, keyPath, caPath)
	if err := os.WriteFile(cfgPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Sanity-check the manager picked up our paths.
	if got := mgr.Get().Console.CertPath; got != certPath {
		t.Fatalf("config did not load cert_path; got %q want %q", got, certPath)
	}

	store, err := NewCertStore(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	originalSerial := store.Current().SerialNumber.String()

	deps := &runtime.Deps{
		Config:  mgr,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: metrics.New(map[string]string{"version": "test"}),
	}

	notAfter, err := rotateViaCSR(context.Background(), deps, store)
	if err != nil {
		t.Fatalf("rotateViaCSR: %v", err)
	}
	if svc.gotCSRs.Load() != 1 {
		t.Fatalf("server saw %d CSRs, want 1", svc.gotCSRs.Load())
	}
	if store.Current().SerialNumber.String() == originalSerial {
		t.Fatal("expected store to hold a new cert after rotation")
	}
	if notAfter.IsZero() || notAfter.Before(time.Now()) {
		t.Fatalf("notAfter looks wrong: %s", notAfter)
	}

	// The new cert and key files must be on disk and match the live store.
	onDisk, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != string(svc.lastNewCert) {
		t.Fatal("on-disk cert does not match what the fake console signed")
	}
	if _, err := os.Stat(certPath + ".prev"); err != nil {
		t.Fatal("expected previous cert to be archived under .prev")
	}
}
