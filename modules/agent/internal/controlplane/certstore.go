// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"sync/atomic"
)

// CertStore holds the live client certificate behind an atomic pointer so
// rotations can swap it without touching any in-flight TLS connection.
//
// Every new TLS handshake reads the current cert via GetClientCertificate;
// existing connections retain the cert they handshook with — that's exactly
// the zero-downtime property we want. A handshake is also the natural
// re-authentication point, so the console side never needs to be told the
// agent rotated: the next reconnect carries the new fingerprint.
type CertStore struct {
	certPath string
	keyPath  string
	live     atomic.Pointer[tls.Certificate]
}

// NewCertStore eagerly loads from disk so a misconfigured agent fails fast
// at startup rather than at first handshake.
func NewCertStore(certPath, keyPath string) (*CertStore, error) {
	s := &CertStore{certPath: certPath, keyPath: keyPath}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Reload re-reads cert+key from disk and atomically swaps the live cert.
// Safe to call concurrently with GetClientCertificate; readers either see
// the old cert or the new one — never a half-loaded chain.
func (s *CertStore) Reload() error {
	cert, err := tls.LoadX509KeyPair(s.certPath, s.keyPath)
	if err != nil {
		return fmt.Errorf("load client cert: %w", err)
	}
	// A13: guard against a zero-length chain before indexing [0]. In practice
	// LoadX509KeyPair errors on an empty cert, but a malformed PEM that parses
	// to zero certificates would otherwise panic here.
	if len(cert.Certificate) == 0 {
		return errors.New("load client cert: certificate chain is empty")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse leaf cert: %w", err)
	}
	cert.Leaf = leaf
	s.live.Store(&cert)
	return nil
}

// GetClientCertificate is the callback wired into tls.Config. The TLS stack
// invokes it once per handshake to pick the cert it should present.
func (s *CertStore) GetClientCertificate(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	c := s.live.Load()
	if c == nil {
		return nil, errors.New("cert store: no certificate loaded")
	}
	return c, nil
}

// Current returns the leaf certificate currently in use, or nil if the
// store has never been loaded.
func (s *CertStore) Current() *x509.Certificate {
	c := s.live.Load()
	if c == nil || c.Leaf == nil {
		return nil
	}
	return c.Leaf
}
