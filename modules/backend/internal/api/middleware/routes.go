// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import "strings"

// routes.go is the single source of truth for route *classification* (E8).
// Previously four files (auth.go, seal.go, openapi.go, ratelimit.go) each
// carried their own duplicated, already-drifted prefix lists. They now all
// consume the tables below.
//
// Classification distinguishes two match shapes:
//   - exactRoutes:  the full request path must equal the entry. Used for
//     fixed endpoints (/api/v1/auth/login) to avoid the path-confusion bug
//     where strings.HasPrefix let /api/v1/auth/loginXXX slip through.
//   - prefixRoutes: the path must be under the entry. Reserved for genuinely
//     hierarchical surfaces (/pki/..., /api/v1/seal/..., the webhook
//     integration namespace) where the trailing segment varies.

// publicExact are routes reachable with no authenticated session. The token
// itself (enrollment, invite, webhook) authenticates the request.
var publicExact = map[string]struct{}{
	"/api/v1/healthz":             {},
	"/api/v1/readyz":              {},
	"/api/v1/version":             {},
	"/api/v1/auth/login":          {},
	"/api/v1/auth/callback":       {},
	"/api/v1/agents/enroll":       {},
	"/api/v1/team/invites/accept": {},
}

// publicPrefix are public namespaces whose trailing segment varies.
var publicPrefix = []string{
	"/api/v1/integrations/webhooks/",
	"/pki/",
}

// isPublic reports whether the path bypasses Authenticate.
func isPublic(path string) bool {
	if _, ok := publicExact[path]; ok {
		return true
	}
	return matchAnyPrefix(path, publicPrefix)
}

// bruteForceExact / bruteForcePrefix list the unauthenticated,
// secret-/token-guessing surfaces that the per-IP rate limiter protects.
var bruteForceExact = map[string]struct{}{
	"/api/v1/auth/login":          {},
	"/api/v1/auth/callback":       {},
	"/api/v1/agents/enroll":       {},
	"/api/v1/team/invites/accept": {},
}

var bruteForcePrefix = []string{
	"/api/v1/integrations/webhooks/",
}

// isAuthBruteForceSurface reports whether the path is rate-limited.
func isAuthBruteForceSurface(path string) bool {
	if _, ok := bruteForceExact[path]; ok {
		return true
	}
	return matchAnyPrefix(path, bruteForcePrefix)
}

// sealAllowedExact / sealAllowedPrefix are the routes that work even while
// the master key is sealed (health, the OIDC login dance, the seal
// endpoints themselves, a little read-only metadata).
var sealAllowedExact = map[string]struct{}{
	"/api/v1/healthz":       {},
	"/api/v1/readyz":        {},
	"/api/v1/version":       {},
	"/api/v1/auth/login":    {},
	"/api/v1/auth/callback": {},
	"/api/v1/auth/logout":   {},
	"/api/v1/auth/me":       {},
	"/api/v1/system/info":   {},
}

var sealAllowedPrefix = []string{
	"/api/v1/seal/",
	"/pki/",
}

// isSealAllowed reports whether the path is reachable while sealed.
func isSealAllowed(path string) bool {
	if _, ok := sealAllowedExact[path]; ok {
		return true
	}
	return matchAnyPrefix(path, sealAllowedPrefix)
}

// openAPIBypassExact / openAPIBypassPrefix are paths the OpenAPI validator
// skips (not declared in the contract, or pre-auth status probes).
var openAPIBypassExact = map[string]struct{}{
	"/api/v1/healthz": {},
	"/api/v1/readyz":  {},
	"/api/v1/version": {},
}

var openAPIBypassPrefix = []string{
	"/metrics",
	"/pki/",
}

// isOpenAPIBypassed reports whether the validator should pass the path through.
func isOpenAPIBypassed(path string) bool {
	if _, ok := openAPIBypassExact[path]; ok {
		return true
	}
	return matchAnyPrefix(path, openAPIBypassPrefix)
}

func matchAnyPrefix(path string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}
