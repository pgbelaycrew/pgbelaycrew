// SPDX-License-Identifier: AGPL-3.0-or-later
// Package seal manages the master key lifecycle: at-rest wrapping under
// an Argon2id-derived KEK, in-memory unsealed state (phase 1B), rotation
// and revocation through the existing two-of-N approval engine (phase 2).
//
// This file holds only the password-to-KEK key-derivation primitives.
// They are isolated so the parameters used to derive any historical
// version's KEK can be reconstructed verbatim from kdf_params JSONB —
// even if the defaults below are tightened later.
package seal

import (
	"crypto/rand"
	"errors"
	"io"

	"golang.org/x/crypto/argon2"
)

// Argon2idParams are persisted alongside every master_keys row in
// kdf_params JSONB. JSON tags use single letters to keep the row small;
// the struct field names track the RFC 9106 terminology.
type Argon2idParams struct {
	Salt        []byte `json:"s"`
	TimeCost    uint32 `json:"t"` // iterations
	MemoryCost  uint32 `json:"m"` // KiB
	Parallelism uint8  `json:"p"`
	KeyLen      uint32 `json:"k"` // output bytes; 32 for AES-256
}

// DefaultArgon2idParams targets the stronger end of OWASP's Argon2id guidance
// for a high-value, low-frequency secret (the master-unseal password): a
// 256 MiB working set with t=3, p=4 (F10). Master-key unseal happens rarely
// (on boot / rotation), so the extra cost is paid seldom while materially
// raising the bar for an offline brute force against a leaked wrapped key.
//
// IMPORTANT: these defaults apply ONLY to NEW derivations (key create /
// rotate). The parameters in force when an existing key was derived are
// persisted verbatim in that row's kdf_params JSONB and read back by
// DeriveKEK, so raising the default here does NOT affect — and cannot break —
// unseal of keys created under the old 64 MiB default. Operators can still
// lower these for resource-constrained VMs via the seal config in main.go;
// whatever value is chosen is likewise frozen per row.
func DefaultArgon2idParams() (Argon2idParams, error) {
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return Argon2idParams{}, err
	}
	return Argon2idParams{
		Salt:        salt,
		TimeCost:    3,
		MemoryCost:  256 * 1024,
		Parallelism: 4,
		KeyLen:      32,
	}, nil
}

// DeriveKEK runs Argon2id over the password using the parameters that
// were persisted at master-key creation/rotation time. The returned
// slice is sized to AES-256 (32 bytes) and is the responsibility of
// the caller to zero after use.
func DeriveKEK(password string, p Argon2idParams) ([]byte, error) {
	if password == "" {
		return nil, errors.New("password is required")
	}
	if len(p.Salt) < 8 {
		return nil, errors.New("salt too short")
	}
	if p.KeyLen != 32 {
		return nil, errors.New("KeyLen must be 32 (AES-256)")
	}
	if p.TimeCost == 0 || p.MemoryCost == 0 || p.Parallelism == 0 {
		return nil, errors.New("argon2id cost params must be non-zero")
	}
	return argon2.IDKey([]byte(password), p.Salt, p.TimeCost, p.MemoryCost, p.Parallelism, p.KeyLen), nil
}

// Zero overwrites b with zeros. Best-effort: Go's GC may have copied
// the bytes elsewhere already. Callers should still do it on every
// derived key and master-key slice immediately after use.
func Zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
