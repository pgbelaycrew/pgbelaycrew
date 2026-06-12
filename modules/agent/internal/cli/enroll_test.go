// SPDX-License-Identifier: AGPL-3.0-or-later
package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// issueServerCert returns a self-signed TLS server cert for 127.0.0.1 and the
// SHA-256 hex of its SPKI (the value a token's `f` field would carry).
func issueServerCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "console"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}, hex.EncodeToString(sum[:])
}

func TestBootstrapTransport_pinAcceptsMatching(t *testing.T) {
	srvCert, pin := issueServerCert(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}}
	srv.StartTLS()
	defer srv.Close()

	tr, err := bootstrapTransport(pin)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(srv.URL)
	if err != nil {
		t.Fatalf("pinned request to matching server should succeed: %v", err)
	}
	_ = resp.Body.Close()
}

func TestBootstrapTransport_pinRejectsMITM(t *testing.T) {
	_, wantPin := issueServerCert(t)  // the pin we expect
	mitmCert, _ := issueServerCert(t) // a *different* cert (the MITM)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{mitmCert}}
	srv.StartTLS()
	defer srv.Close()

	tr, err := bootstrapTransport(wantPin)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected pinned request to a non-matching (MITM) cert to fail")
	}
}

func TestBootstrapTransport_rejectsBadPin(t *testing.T) {
	if _, err := bootstrapTransport("not-hex"); err == nil {
		t.Fatal("expected error on malformed pin")
	}
	if _, err := bootstrapTransport("abcd"); err == nil {
		t.Fatal("expected error on short pin")
	}
}

func TestParseCompoundToken_carriesCAPin(t *testing.T) {
	claims := CompoundClaims{URL: "https://c", Secret: "s", CAFingerprint: "DEADBEEF"}
	raw, _ := json.Marshal(claims)
	tok := CompoundTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	got, ok := parseCompoundToken(tok)
	if !ok {
		t.Fatal("token should parse")
	}
	if got.CAFingerprint != "DEADBEEF" {
		t.Fatalf("CAFingerprint = %q", got.CAFingerprint)
	}
}
