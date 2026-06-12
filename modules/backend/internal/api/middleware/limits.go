// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import "net/http"

// DefaultMaxBodyBytes caps request bodies to 4 MiB. No endpoint legitimately
// accepts more (the largest payloads are walg.json blobs and policy JSON);
// without a cap, two middlewares io.ReadAll the whole body, so an unbounded
// upload is a trivial memory-exhaustion DoS.
const DefaultMaxBodyBytes int64 = 4 << 20

// MaxBodyBytes wraps every request body in http.MaxBytesReader(limit) so a
// read past the limit fails instead of buffering unbounded data. Applied near
// the top of the /api/v1 stack.
func MaxBodyBytes(limit int64) func(http.Handler) http.Handler {
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// SecurityHeaders sets standard browser-hardening response headers that were
// absent repo-wide (http S1). HSTS is gated on secureCookies (i.e. the same
// production-TLS signal) so we don't pin HSTS on a plain-http dev origin.
func SecurityHeaders(secureCookies bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			// The API serves JSON, never inline HTML/script, so a strict CSP
			// is safe and blocks any reflected-content rendering.
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
			if secureCookies {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
			next.ServeHTTP(w, r)
		})
	}
}
