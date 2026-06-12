// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// CASPKIFingerprint returns the SHA-256 hex of the CA cert's
// SubjectPublicKeyInfo. We pin this (rather than the leaf serving cert)
// because the console's TLS cert is dynamically minted on every boot
// from the same CA — the leaf hash changes, the CA SPKI does not. The
// agent walks the verified chain at TLS handshake time and refuses to
// proceed unless one of the certs in the chain has this SPKI hash.
func CASPKIFingerprint(ca *CA) (string, error) {
	if ca == nil || ca.Cert == nil {
		return "", errors.New("CA cert not loaded")
	}
	sum := sha256.Sum256(ca.Cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:]), nil
}
