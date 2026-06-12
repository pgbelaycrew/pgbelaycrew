// SPDX-License-Identifier: AGPL-3.0-or-later
package grpcsrv

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// serverCertIssuer is the slice of *pki.CA the renewal loop actually
// needs. Defined as an interface so tests can plug in a fake without
// spinning up a real database-backed CA.
type serverCertIssuer interface {
	IssueServerCert(commonName string, dnsNames []string) (certPEM, keyPEM []byte, err error)
}

// serverCertStore holds the live console serving cert behind an atomic
// pointer so the renewal loop can swap it without restarting the gRPC
// listener and without dropping any in-flight stream.
//
// In-flight gRPC streams keep the cert they completed their handshake with
// — that's TLS-by-design, and it's exactly the zero-downtime property we
// want. New connections (the agent fleet's natural reconnect cadence)
// pick up the swapped cert on their next handshake.
type serverCertStore struct {
	live atomic.Pointer[tls.Certificate]
	// dnsNames the cert is minted with; same SANs are reused on renewal so
	// agents that pin a specific name in their TOML keep verifying.
	dnsNames []string
	// commonName is the Subject CN baked into the cert; matches the
	// historical "console" used at first boot so existing trust stays
	// intact across the swap.
	commonName string
}

// serverCertCommonName is the CN baked into the console's gRPC server cert.
// All call sites used "console" — promoted to a named constant so the choice
// is documented and unparam stops flagging the always-same parameter.
const serverCertCommonName = "console"

// newServerCertStore mints the initial cert and seeds the store. The CA
// is dependency-injected so unit tests can plug in a fake.
func newServerCertStore(ca serverCertIssuer, dnsNames []string) (*serverCertStore, error) {
	s := &serverCertStore{commonName: serverCertCommonName, dnsNames: append([]string(nil), dnsNames...)}
	if _, err := s.mint(ca); err != nil {
		return nil, err
	}
	return s, nil
}

// GetCertificate is the callback wired into tls.Config. The TLS stack
// invokes it once per handshake to pick the cert it presents to the agent.
func (s *serverCertStore) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c := s.live.Load()
	if c == nil {
		return nil, errors.New("server cert store: no certificate loaded")
	}
	return c, nil
}

// mint issues a fresh cert from the CA and atomically swaps it in.
// Returns the new leaf for logging/metrics.
func (s *serverCertStore) mint(ca serverCertIssuer) (*x509.Certificate, error) {
	certPEM, keyPEM, err := ca.IssueServerCert(s.commonName, s.dnsNames)
	if err != nil {
		return nil, fmt.Errorf("mint server cert: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse server cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse server leaf: %w", err)
	}
	cert.Leaf = leaf
	s.live.Store(&cert)
	return leaf, nil
}

// current returns the leaf certificate currently in use, or nil if the
// store has never been seeded.
func (s *serverCertStore) current() *x509.Certificate {
	c := s.live.Load()
	if c == nil || c.Leaf == nil {
		return nil
	}
	return c.Leaf
}

// renewalRatio is the fraction of total lifetime that must remain before
// we consider the cert "fresh enough". Below it we re-mint. 1/3 means
// "rotate at 2/3 of lifetime", which gives a full 1/3 of headroom to
// notice and react to a renewal failure before the cert expires.
const renewalRatio = 1.0 / 3.0

// renewCheckInterval governs how often the loop wakes up. Hourly is
// plenty: a 1-year server cert that wants to renew at month 8 has weeks
// of headroom, so even a multi-day check-loop outage doesn't matter.
const renewCheckInterval = time.Hour

// RunRenewalLoop blocks until ctx is cancelled. On each tick it inspects
// the live cert; if it has consumed more than (1 - renewalRatio) of its
// validity window it mints a new one and atomic-swaps it in. Failures
// are logged and retried on the next tick — the previous cert stays
// active in the meantime, so a temporary CA glitch is never user-visible.
func (s *serverCertStore) RunRenewalLoop(ctx context.Context, ca serverCertIssuer, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	tick := time.NewTicker(renewCheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.checkAndRenew(ca, logger)
		}
	}
}

func (s *serverCertStore) checkAndRenew(ca serverCertIssuer, logger *slog.Logger) {
	leaf := s.current()
	if leaf == nil {
		return
	}
	now := time.Now()
	totalLife := leaf.NotAfter.Sub(leaf.NotBefore)
	remaining := leaf.NotAfter.Sub(now)
	if totalLife <= 0 || remaining <= 0 {
		// Already expired or impossibly-shaped cert: re-mint immediately.
	} else if float64(remaining)/float64(totalLife) > renewalRatio {
		return
	}
	newLeaf, err := s.mint(ca)
	if err != nil {
		logger.Warn("server cert renewal failed; keeping current cert",
			"err", err,
			"old_not_after", leaf.NotAfter)
		return
	}
	logger.Info("server cert renewed",
		"old_serial", leaf.SerialNumber.String(),
		"new_serial", newLeaf.SerialNumber.String(),
		"new_not_after", newLeaf.NotAfter)
}
