// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"net/http"
	"strings"

	"github.com/pgbelaycrew/console/internal/api/apierr"
)

// CSRF defends cookie-authenticated unsafe requests with an Origin/Referer
// allow-list check (E1).
//
// The session cookie is SameSite=Lax, which still rides along on
// top-level cross-site navigations and form GETs. With no CSRF token,
// custom-header requirement, or origin check, a malicious page could drive
// state-changing POST/PUT/PATCH/DELETE calls against the console using the
// victim's cookie. This middleware requires that the request's Origin (or,
// failing that, Referer) be either:
//   - same-origin as the request itself (scheme+host[:port] of the
//     Host/X-Forwarded headers), or
//   - one of the configured UI origins (RouterDeps.UIBaseURL).
//
// Token-authenticated routes (agent enrollment, invite acceptance, webhook
// integration) do NOT rely on the session cookie, so an attacker's browser
// cannot forge them with ambient credentials — they are skipped. Safe
// methods (GET/HEAD/OPTIONS) pass through.
func CSRF(allowedOrigins []string) func(http.Handler) http.Handler {
	allow := normalizeOrigins(allowedOrigins)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			default:
				next.ServeHTTP(w, r)
				return
			}
			// Token-authenticated (non-cookie) surfaces: not CSRF-able.
			if isPublic(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}

			reqOrigin := requestOrigin(r)
			if src := r.Header.Get("Origin"); src != "" {
				if csrfOriginOK(src, reqOrigin, allow) {
					next.ServeHTTP(w, r)
					return
				}
				apierr.Write(w, apierr.Forbidden("cross-origin request rejected (CSRF)"))
				return
			}
			// No Origin header (older browsers / some same-origin cases):
			// fall back to Referer.
			if ref := r.Header.Get("Referer"); ref != "" {
				if csrfOriginOK(originOf(ref), reqOrigin, allow) {
					next.ServeHTTP(w, r)
					return
				}
				apierr.Write(w, apierr.Forbidden("cross-origin request rejected (CSRF)"))
				return
			}
			// Neither header present on an unsafe, cookie-authed request:
			// a same-origin XHR always sends Origin, so absence is
			// suspicious. Fail closed.
			apierr.Write(w, apierr.Forbidden("cross-origin request rejected (CSRF)"))
		})
	}
}

// csrfOriginOK reports whether src (a scheme://host origin) is the request's
// own origin or an allow-listed UI origin.
func csrfOriginOK(src, reqOrigin string, allow map[string]struct{}) bool {
	src = strings.ToLower(strings.TrimRight(src, "/"))
	if src == "" {
		return false
	}
	if reqOrigin != "" && src == reqOrigin {
		return true
	}
	_, ok := allow[src]
	return ok
}

// requestOrigin reconstructs the console's own origin from the request,
// honoring X-Forwarded-Proto/Host set by a trusted terminating proxy.
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xfp := r.Header.Get("X-Forwarded-Proto"); xfp != "" {
		scheme = strings.ToLower(strings.TrimSpace(strings.Split(xfp, ",")[0]))
	}
	host := r.Host
	if xfh := r.Header.Get("X-Forwarded-Host"); xfh != "" {
		host = strings.TrimSpace(strings.Split(xfh, ",")[0])
	}
	if host == "" {
		return ""
	}
	return strings.ToLower(scheme + "://" + host)
}
