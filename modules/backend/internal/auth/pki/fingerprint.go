// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
)

// fingerprintFromCert returns the SHA-256 hex digest of the DER-encoded cert.
// Used as the unique identifier for revocation lookups.
func fingerprintFromCert(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}
