// SPDX-License-Identifier: AGPL-3.0-or-later
package cli

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// CompoundTokenPrefix marks a self-describing enrollment token. Mirrors
// the backend constant in `internal/auth/pki/enrollment.go` — keep in
// sync if the format ever rev's.
const CompoundTokenPrefix = "pgbcv1."

// CompoundClaims mirrors the backend struct of the same name. Field
// tags are intentionally short to keep tokens reasonable to copy/paste.
//
// The `f` field carries the SHA-256 hex of the console CA's SubjectPublicKeyInfo
// (SPKI). When present, enrollment pins the bootstrap TLS connection to a server
// cert whose chain contains a cert with that SPKI fingerprint — closing the
// MITM window on the one-shot secret (C1). When absent, enrollment falls back to
// system trust with a loud warning, and the embedded URL is treated only as a
// hint (C9) since the token is unsigned.
type CompoundClaims struct {
	URL         string `json:"u"`
	Secret      string `json:"s"`
	ExpiresUnix int64  `json:"e"`
	ClusterID   string `json:"c,omitempty"`
	// CAFingerprint is the SHA-256 hex of the console CA SPKI. Hex is
	// case-insensitive on the wire; callers compare lowercased.
	CAFingerprint string `json:"f,omitempty"`
}

// parseCompoundToken returns the parsed claims for a `pgbcv1.…` token.
// Anything else (typically the legacy raw secret) returns ok=false and
// the caller treats `s` as the secret to send on the wire.
func parseCompoundToken(s string) (*CompoundClaims, bool) {
	if !strings.HasPrefix(s, CompoundTokenPrefix) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, CompoundTokenPrefix))
	if err != nil {
		return nil, false
	}
	var c CompoundClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, false
	}
	return &c, true
}
