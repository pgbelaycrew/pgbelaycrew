// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/pgbelaycrew/console/internal/api/apierr"
)

// AuthRateLimitConfig configures the per-IP token bucket on auth-shaped
// routes (/api/v1/auth/*).
type AuthRateLimitConfig struct {
	// PerMinute is the sustained refill rate per source IP. A value <=0
	// disables rate limiting entirely (used by tests / dev where login
	// loops are common).
	PerMinute int
	// Burst is the bucket size — how many requests may arrive faster
	// than PerMinute before refusal. Typical: 2× PerMinute.
	Burst int
	// IdleTTL purges per-IP buckets that haven't been used for this
	// long. Bounds the in-memory map under churn (e.g. NAT egress with
	// rotating ports).
	IdleTTL time.Duration
	// TrustedProxies is the set of CIDR ranges from which X-Forwarded-For
	// is trusted. If the immediate connection comes from one of these
	// networks, the leftmost public IP from XFF is used as the rate-
	// limit key. Otherwise the connection's RemoteAddr is used. Empty
	// → never trust XFF (deployments without a reverse proxy).
	TrustedProxies []string
}

// DefaultAuthRateLimit is the configuration the router applies when the
// caller passes a zero value. ~20 req/min/IP is well above any human
// login flow (1 login attempt per 3 seconds sustained); the burst of 5
// covers the OIDC redirect dance (login → callback → me) without
// tripping the limiter on a single page load.
func DefaultAuthRateLimit() AuthRateLimitConfig {
	return AuthRateLimitConfig{
		PerMinute:      20,
		Burst:          5,
		IdleTTL:        15 * time.Minute,
		TrustedProxies: nil,
	}
}

// AuthRateLimit returns a middleware that throttles requests to the
// auth endpoints by source IP. Rate limit applies to /api/v1/auth/login
// and /api/v1/auth/callback only — /auth/me and /auth/logout aren't
// brute-force surfaces (they require a valid session).
//
// The limiter is fail-safe (refusal on missing source IP), uses a
// per-IP rate.Limiter cached in a sync.Map, and reaps idle entries
// every IdleTTL/2 seconds so the map can't grow without bound.
func AuthRateLimit(cfg AuthRateLimitConfig) func(http.Handler) http.Handler {
	if cfg.PerMinute <= 0 {
		// Disabled — return a passthrough.
		return func(next http.Handler) http.Handler { return next }
	}
	if cfg.Burst <= 0 {
		cfg.Burst = cfg.PerMinute / 5
		if cfg.Burst < 1 {
			cfg.Burst = 1
		}
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 15 * time.Minute
	}
	trustedNets := parseTrustedProxies(cfg.TrustedProxies)
	store := newLimiterStore(rate.Limit(float64(cfg.PerMinute)/60.0), cfg.Burst, cfg.IdleTTL)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isAuthBruteForceSurface(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			ip := clientIP(r, trustedNets)
			if ip == "" {
				// Refuse rather than allow-by-default if we can't
				// identify the caller — anyone hitting auth endpoints
				// without a routable source IP is suspicious.
				apierr.Write(w, apierr.TooManyRequests("source ip unavailable"))
				return
			}
			lim := store.get(ip)
			if !lim.Allow() {
				w.Header().Set("Retry-After", "60")
				apierr.Write(w, apierr.TooManyRequests("auth rate limit exceeded"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// (isAuthBruteForceSurface lives in routes.go — the single route
// classification table consumed by auth/seal/openapi/ratelimit, E8.)

// parseTrustedProxies parses CIDRs and individual IPs into a list of
// *net.IPNet. Bad entries are silently dropped — operators see this in
// startup logs only if they enable debug mode (we'd rather start the
// server with a partial trust list than crash on a typo'd CIDR).
func parseTrustedProxies(in []string) []*net.IPNet {
	if len(in) == 0 {
		return nil
	}
	out := make([]*net.IPNet, 0, len(in))
	for _, raw := range in {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		// Single IP shorthand: convert to /32 or /128.
		if !strings.Contains(raw, "/") {
			ip := net.ParseIP(raw)
			if ip == nil {
				continue
			}
			if ip.To4() != nil {
				raw = ip.String() + "/32"
			} else {
				raw = ip.String() + "/128"
			}
		}
		_, n, err := net.ParseCIDR(raw)
		if err == nil {
			out = append(out, n)
		}
	}
	return out
}

// clientIP returns the rate-limit key.
//
// E6/E11: the previous implementation walked X-Forwarded-For left-to-right
// and returned the FIRST non-trusted entry. Because XFF is appended by each
// hop and fully client-controlled on the left, an attacker could prepend a
// forged leftmost IP ("1.2.3.4, <real client>, <proxy>") to mint a fresh
// rate-limit bucket on every request and defeat the limiter entirely.
//
// The correct, spoof-resistant rule is to trust XFF only from the RIGHT and
// only as far as the proxies we actually trust: starting from RemoteAddr
// (the genuine TCP peer), peel off trusted hops walking right-to-left
// through XFF; the first NON-trusted entry encountered is the real client.
// An attacker can still write whatever it likes into the left of XFF, but
// those entries sit *beyond* the first untrusted hop and are never selected.
func clientIP(r *http.Request, trustedNets []*net.IPNet) string {
	remote := stripPort(r.RemoteAddr)
	if remote == "" {
		return ""
	}
	// No trust list, or the immediate peer is not a trusted proxy: XFF is
	// untrustworthy, key on the real TCP peer.
	if len(trustedNets) == 0 || !ipInAnyNet(remote, trustedNets) {
		return remote
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return remote
	}
	parts := strings.Split(xff, ",")
	// Walk right-to-left. Each trailing entry that is itself a trusted
	// proxy is peeled off; the first entry that is NOT a trusted proxy is
	// the originating client at the trusted-hop depth.
	for i := len(parts) - 1; i >= 0; i-- {
		candidate := strings.TrimSpace(parts[i])
		if candidate == "" {
			continue
		}
		if net.ParseIP(candidate) == nil {
			// Malformed hop — refuse to trust anything further left.
			return remote
		}
		if ipInAnyNet(candidate, trustedNets) {
			continue
		}
		return candidate
	}
	// Every hop in XFF was a trusted proxy: fall back to the immediate
	// peer (the closest proxy) rather than allow-anonymise.
	return remote
}

func stripPort(addr string) string {
	if addr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// IPv6 raw addresses without ports may end up here — return
		// the original.
		return addr
	}
	return host
}

func ipInAnyNet(ipStr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// limiterStore is a TTL-bounded sync.Map of per-IP rate.Limiters.
// Reaping happens lazily on access (the cleaner goroutine is optional;
// we don't start one because the auth surface is rarely hot enough to
// justify a background goroutine, and lazy reaping bounds the map at
// the steady-state working set).
type limiterStore struct {
	rate    rate.Limit
	burst   int
	ttl     time.Duration
	mu      sync.Mutex
	entries map[string]*limiterEntry
	last    time.Time
}

type limiterEntry struct {
	lim      *rate.Limiter
	lastUsed time.Time
}

func newLimiterStore(r rate.Limit, burst int, ttl time.Duration) *limiterStore {
	return &limiterStore{
		rate:    r,
		burst:   burst,
		ttl:     ttl,
		entries: make(map[string]*limiterEntry),
		last:    time.Now(),
	}
}

func (s *limiterStore) get(key string) *rate.Limiter {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// Lazy sweep: every TTL/2, walk and drop entries idle longer than TTL.
	if now.Sub(s.last) > s.ttl/2 {
		for k, e := range s.entries {
			if now.Sub(e.lastUsed) > s.ttl {
				delete(s.entries, k)
			}
		}
		s.last = now
	}
	e, ok := s.entries[key]
	if !ok {
		e = &limiterEntry{lim: rate.NewLimiter(s.rate, s.burst)}
		s.entries[key] = e
	}
	e.lastUsed = now
	return e.lim
}
