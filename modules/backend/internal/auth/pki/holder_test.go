// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"
)

func makeTestCA(t *testing.T) *CA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "test"},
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
	return &CA{ID: uuid.New(), Status: "active", Cert: cert, Key: key}
}

func TestHolder_BuildClientCAPool_emptyWhenSealed(t *testing.T) {
	h := NewHolder()
	if pool := h.BuildClientCAPool(); pool != nil {
		t.Fatalf("expected nil pool on empty holder, got %v", pool)
	}
}

func TestHolder_BuildClientCAPool_unionOfActiveAndTrusted(t *testing.T) {
	h := NewHolder()
	active := makeTestCA(t)
	t1 := makeTestCA(t)
	t2 := makeTestCA(t)
	h.Set(active)
	h.SetTrusted([]*CA{t1, t2})

	pool := h.BuildClientCAPool()
	if pool == nil {
		t.Fatal("expected non-nil pool")
	}
	subjects := pool.Subjects() //nolint:staticcheck // we only need a count
	if len(subjects) != 3 {
		t.Fatalf("expected 3 subjects in pool, got %d", len(subjects))
	}
}

func TestHolder_OnPoolChange_firesOnSetAndSetTrusted(t *testing.T) {
	h := NewHolder()
	calls := 0
	h.OnPoolChange(func() { calls++ })

	h.Set(makeTestCA(t))
	if calls != 1 {
		t.Fatalf("after Set: expected 1 call, got %d", calls)
	}
	h.SetTrusted([]*CA{makeTestCA(t)})
	if calls != 2 {
		t.Fatalf("after SetTrusted: expected 2 calls, got %d", calls)
	}
	// nil active still fires (used at seal time).
	h.Set(nil)
	if calls != 3 {
		t.Fatalf("after Set(nil): expected 3 calls, got %d", calls)
	}
}

func TestHolder_All_returnsActiveFirstThenTrusted(t *testing.T) {
	h := NewHolder()
	active := makeTestCA(t)
	tr := makeTestCA(t)
	h.Set(active)
	h.SetTrusted([]*CA{tr})

	all := h.All()
	if len(all) != 2 {
		t.Fatalf("expected 2 CAs, got %d", len(all))
	}
	if all[0] != active {
		t.Fatal("active CA should come first")
	}
	if all[1] != tr {
		t.Fatal("trusted CA should come after active")
	}
}

func TestHolder_GetIsAliasForActive(t *testing.T) {
	h := NewHolder()
	if h.Get() != nil {
		t.Fatal("expected nil from sealed holder")
	}
	c := makeTestCA(t)
	h.Set(c)
	if h.Get() != c {
		t.Fatal("Get should return active CA")
	}
}
