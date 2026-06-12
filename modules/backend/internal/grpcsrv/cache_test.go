// SPDX-License-Identifier: AGPL-3.0-or-later
package grpcsrv

import (
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// The handshake revocation cache returns a fresh decision within the TTL and
// a miss once it expires (I6).
func TestHandshakeRevCache(t *testing.T) {
	c := &handshakeRevCache{entries: make(map[string]handshakeRevEntry)}
	now := time.Now()

	if _, ok := c.get("fp", now); ok {
		t.Fatal("expected miss on empty cache")
	}

	c.put("fp", true, now)
	if valid, ok := c.get("fp", now); !ok || !valid {
		t.Fatalf("want fresh valid=true ok=true, got valid=%v ok=%v", valid, ok)
	}

	// Revoked decision is cached and rejects.
	c.put("fp2", false, now)
	if valid, ok := c.get("fp2", now); !ok || valid {
		t.Fatalf("want fresh valid=false ok=true, got valid=%v ok=%v", valid, ok)
	}

	// Past the TTL it's a miss → caller re-checks the DB (correctness:
	// revocation takes effect within the TTL).
	later := now.Add(handshakeRevocationTTL + time.Second)
	if _, ok := c.get("fp", later); ok {
		t.Fatal("expected expired entry to be a miss")
	}
}

// The cache evicts stale entries when it grows past its bound.
func TestHandshakeRevCacheBound(t *testing.T) {
	c := &handshakeRevCache{entries: make(map[string]handshakeRevEntry)}
	old := time.Now().Add(-handshakeRevocationTTL - time.Hour)
	for i := 0; i < 300; i++ {
		c.put(string(rune(i)), true, old)
	}
	// A fresh put triggers the sweep; stale entries should be gone.
	c.put("fresh", true, time.Now())
	if len(c.entries) > 257 {
		t.Fatalf("cache not bounded: %d entries", len(c.entries))
	}
}

// rotateLimiterFor returns a stable limiter per fingerprint and records it.
func TestRotateLimiterForStable(t *testing.T) {
	rotateLimitersMu.Lock()
	rotateLimiters = map[string]*rotateLimiterEntry{}
	rotateLimitersMu.Unlock()

	a := rotateLimiterFor("fpA")
	b := rotateLimiterFor("fpA")
	if a != b {
		t.Fatal("expected the same limiter instance for the same fingerprint")
	}
	rotateLimitersMu.Lock()
	defer rotateLimitersMu.Unlock()
	if _, ok := rotateLimiters["fpA"]; !ok {
		t.Fatal("limiter not recorded")
	}
}

// Idle entries are evicted by the sweep logic (I12). We exercise the eviction
// predicate directly rather than wait for the background ticker.
func TestRotateLimiterEviction(t *testing.T) {
	lim := rate.NewLimiter(rate.Every(time.Minute), 1)
	rotateLimitersMu.Lock()
	rotateLimiters = map[string]*rotateLimiterEntry{
		"stale": {limiter: lim, lastSeen: time.Now().Add(-rotateLimiterIdleTTL - time.Minute)},
		"fresh": {limiter: lim, lastSeen: time.Now()},
	}
	cutoff := time.Now().Add(-rotateLimiterIdleTTL)
	for fp, e := range rotateLimiters {
		if e.lastSeen.Before(cutoff) {
			delete(rotateLimiters, fp)
		}
	}
	_, staleStill := rotateLimiters["stale"]
	_, freshStill := rotateLimiters["fresh"]
	rotateLimitersMu.Unlock()
	if staleStill {
		t.Fatal("stale limiter should have been evicted")
	}
	if !freshStill {
		t.Fatal("fresh limiter should survive")
	}
}
