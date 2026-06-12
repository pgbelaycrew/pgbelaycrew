// SPDX-License-Identifier: AGPL-3.0-or-later
package grpcsrv

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/pgbelaycrew/console/proto/pgbelaycrewv1"
)

// rotateLimiter caps how often a single agent can request a CSR signing.
// A flood of CSRs from one fingerprint is the classic key-compromise
// signal (attacker trying to lock out the legitimate agent), so we hard-
// cap at a generous-but-bounded ceiling — the legitimate flow only
// requires ~6 rotations per year for a 90-day cert with overlap.
//
// 1 token replenished every 5 minutes, burst of 3, is more than enough
// for the legitimate flow (an agent that retries after a transient error
// gets up to 3 attempts; subsequent rapid retries get throttled). A
// compromised peer trying to grind through CSRs gets its requests
// queued at protocol level.
type rotateLimiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

var (
	rotateLimitersMu sync.Mutex
	rotateLimiters   = map[string]*rotateLimiterEntry{}
	rotateSweepOnce  sync.Once
)

// rotateLimiterIdleTTL is how long a per-fingerprint limiter may sit unused
// before the sweeper evicts it. It must comfortably exceed the limiter's own
// refill window (5 min) so an entry is only dropped once it's fully recovered
// (at full burst) — re-creating it then is indistinguishable from keeping it.
const rotateLimiterIdleTTL = 30 * time.Minute

// rotateLimiterSweepInterval is how often the background sweeper runs. Fleet
// CA rotations churn one entry per agent; the sweep keeps the map bounded by
// the count of *currently active* rotators rather than the all-time total.
const rotateLimiterSweepInterval = 10 * time.Minute

func rotateLimiterFor(fingerprint string) *rate.Limiter {
	startRotateLimiterSweep()
	rotateLimitersMu.Lock()
	defer rotateLimitersMu.Unlock()
	if e, ok := rotateLimiters[fingerprint]; ok {
		e.lastSeen = time.Now()
		return e.limiter
	}
	e := &rotateLimiterEntry{
		limiter:  rate.NewLimiter(rate.Every(5*time.Minute), 3),
		lastSeen: time.Now(),
	}
	rotateLimiters[fingerprint] = e
	return e.limiter
}

// startRotateLimiterSweep lazily launches a single background goroutine that
// evicts idle limiters so the map can't grow unbounded over fleet churn /
// repeated CA rotations (I12). It is started on first use rather than at
// package init so processes that never sign a CSR pay nothing.
func startRotateLimiterSweep() {
	rotateSweepOnce.Do(func() {
		go func() {
			t := time.NewTicker(rotateLimiterSweepInterval)
			defer t.Stop()
			for range t.C {
				cutoff := time.Now().Add(-rotateLimiterIdleTTL)
				rotateLimitersMu.Lock()
				for fp, e := range rotateLimiters {
					if e.lastSeen.Before(cutoff) {
						delete(rotateLimiters, fp)
					}
				}
				rotateLimitersMu.Unlock()
			}
		}()
	})
}

// RotateCertificate is the CSR-based rotation entry point. The agent has
// already authenticated via mTLS at the transport layer, so we trust the
// peer fingerprint as the agent's identity — the CSR public key is what
// the new cert binds to; identity is *not* drawn from the CSR Subject.
//
// Errors are mapped to gRPC status codes with no information leakage:
//   - Unauthenticated: peer fingerprint missing, unknown, or revoked
//   - InvalidArgument: CSR malformed, weak key, or self-signature invalid
//   - ResourceExhausted: per-fingerprint rate limit tripped
//   - Internal: signing or persistence failure (logged, not surfaced)
func (s *Server) RotateCertificate(ctx context.Context, req *pb.RotateCertificateRequest) (*pb.RotateCertificateResponse, error) {
	fingerprint, err := peerCertFingerprint(ctx)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "peer cert required")
	}
	ca := s.activeCA()
	if ca == nil {
		return nil, status.Error(codes.Unavailable, "system sealed; CA unavailable")
	}
	agentID, err := ca.IsAgentFingerprintValid(ctx, fingerprint)
	if err != nil {
		s.d.Logger.Warn("rotate: unknown or revoked peer", "fingerprint", fingerprint, "err", err)
		return nil, status.Error(codes.Unauthenticated, "agent not enrolled or cert revoked")
	}
	if !rotateLimiterFor(fingerprint).Allow() {
		s.d.Logger.Warn("rotate: rate limit tripped",
			"agent_id", agentID, "fingerprint", fingerprint)
		return nil, status.Error(codes.ResourceExhausted, "rotation rate limit exceeded")
	}
	if len(req.GetCsrPem()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "csr_pem is required")
	}
	a, err := s.d.Agents.Get(ctx, agentID)
	if err != nil {
		return nil, status.Error(codes.Internal, "lookup agent")
	}
	commonName := a.Hostname
	if commonName == "" {
		commonName = agentID.String()
	}
	certPEM, newFingerprint, notAfter, err := ca.IssueAgentCertFromCSR(ctx, agentID, req.GetCsrPem(), commonName)
	if err != nil {
		// Validation failures are caller errors; log + map.
		if isCSRValidationError(err) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		s.d.Logger.Error("rotate: sign CSR", "agent_id", agentID, "err", err)
		return nil, status.Error(codes.Internal, "sign CSR")
	}
	s.d.Logger.Info("agent cert rotated",
		"agent_id", agentID,
		"old_fingerprint", fingerprint,
		"new_fingerprint", newFingerprint,
		"not_after", notAfter)
	// If a CA rollover is in flight and the new leaf was signed under
	// the rotation's to_ca_id (which is the active CA after the flip),
	// bump the reissued counter so the rotation can complete on time.
	if s.d.Rotator != nil {
		if rot, _ := s.d.Rotator.ActiveRotation(ctx); rot != nil && rot.ToCAID != nil && *rot.ToCAID == ca.ID {
			if err := s.d.Rotator.MarkLeafReissued(ctx, rot.ID); err != nil {
				s.d.Logger.Warn("MarkLeafReissued", "rotation_id", rot.ID, "err", err)
			}
			if ok, _ := s.d.Rotator.ShouldComplete(ctx, rot.ID); ok {
				if err := s.d.Rotator.Complete(ctx, rot.ID); err != nil {
					s.d.Logger.Warn("Complete rotation", "rotation_id", rot.ID, "err", err)
				}
			}
		}
	}
	return &pb.RotateCertificateResponse{
		CertPem:      certPEM,
		CaChainPem:   ca.CertPEM,
		NotAfterUnix: notAfter.Unix(),
		Fingerprint:  newFingerprint,
	}, nil
}

// isCSRValidationError tags errors that come from parseAndValidateCSR vs.
// errors from signing or persistence. The first kind is a caller fault
// and gets InvalidArgument; the second is server-side and gets Internal.
func isCSRValidationError(err error) bool {
	if err == nil {
		return false
	}
	// Errors from parseAndValidateCSR are wrapped with the literal "csr:"
	// prefix. We match on that rather than introducing a custom error
	// type for what is, today, a small surface.
	msg := err.Error()
	return len(msg) > 4 && msg[:4] == "csr:" || errors.Is(err, errCSRValidation)
}

// errCSRValidation is exported for future use if we want to wrap with
// errors.Is rather than rely on string-prefix matching. Kept unexported
// to avoid widening the package's public surface prematurely.
var errCSRValidation = fmt.Errorf("csr validation error")
