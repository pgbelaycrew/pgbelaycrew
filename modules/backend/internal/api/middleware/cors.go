// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"net/http"
	"strings"
)

// CORS implements an explicit, allow-list-based CORS policy (E2).
//
// The console serves a cross-origin SPA in some deployments (dev on
// :5173; a separate UI host in prod). Without an explicit policy the
// behavior depended on an unaudited reverse proxy — and if such a proxy
// reflected Origin together with Allow-Credentials, that is a
// credential-theft vector. This middleware:
//   - allows ONLY same-origin and the configured UI origin(s);
//   - sets Access-Control-Allow-Credentials only for an allow-listed
//     Origin (never for a reflected arbitrary Origin);
//   - answers OPTIONS preflight directly with 204.
//
// allowedOrigins is the operator-configured UI origin allow-list
// (typically just RouterDeps.UIBaseURL's scheme://host[:port]). Empty
// entries are ignored. Requests with no Origin header (same-origin /
// non-browser) pass through untouched.
func CORS(allowedOrigins []string) func(http.Handler) http.Handler {
	allow := normalizeOrigins(allowedOrigins)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin == "" {
				// Not a CORS request (same-origin / non-browser client).
				next.ServeHTTP(w, r)
				return
			}
			if originAllowed(origin, allow) {
				h := w.Header()
				h.Set("Access-Control-Allow-Origin", origin)
				h.Set("Access-Control-Allow-Credentials", "true")
				h.Add("Vary", "Origin")
				if r.Method == http.MethodOptions {
					h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
					reqHdrs := r.Header.Get("Access-Control-Request-Headers")
					if reqHdrs == "" {
						reqHdrs = "Content-Type, Idempotency-Key, X-Requested-With"
					}
					h.Set("Access-Control-Allow-Headers", reqHdrs)
					h.Set("Access-Control-Max-Age", "600")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			} else if r.Method == http.MethodOptions {
				// Disallowed origin preflight: refuse without CORS headers.
				w.WriteHeader(http.StatusForbidden)
				return
			}
			// Disallowed-origin simple requests fall through with NO
			// Allow-Origin header → the browser blocks the response.
			next.ServeHTTP(w, r)
		})
	}
}

// normalizeOrigins lowercases and strips trailing slashes/paths from the
// configured origins, keeping only scheme://host[:port].
func normalizeOrigins(in []string) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for _, o := range in {
		if n := originOf(o); n != "" {
			out[n] = struct{}{}
		}
	}
	return out
}

func originAllowed(origin string, allow map[string]struct{}) bool {
	_, ok := allow[strings.ToLower(strings.TrimRight(origin, "/"))]
	return ok
}

// originOf reduces a URL (possibly with a path) to its scheme://host[:port]
// origin form, lowercased and without a trailing slash. Returns "" if the
// input has no scheme+host (which would never match a browser Origin).
func originOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	i := strings.Index(raw, "://")
	if i < 0 {
		return ""
	}
	rest := raw[i+3:]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" {
		return ""
	}
	return strings.ToLower(raw[:i] + "://" + rest)
}
