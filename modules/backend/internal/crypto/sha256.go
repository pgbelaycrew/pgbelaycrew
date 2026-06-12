// SPDX-License-Identifier: AGPL-3.0-or-later
package crypto

import "crypto/sha256"

func sha256Sum(b []byte) [32]byte {
	return sha256.Sum256(b)
}

// Hash is the public form (hex-friendly via callers).
func Hash(b []byte) [32]byte { return sha256Sum(b) }
