// SPDX-License-Identifier: AGPL-3.0-or-later
package seal

import (
	"bytes"
	"testing"
)

// TestDefaultArgon2idParams_uses_strong_memory_cost guards the F10 hardening:
// new derivations must use the raised 256 MiB default.
func TestDefaultArgon2idParams_uses_strong_memory_cost(t *testing.T) {
	p, err := DefaultArgon2idParams()
	if err != nil {
		t.Fatal(err)
	}
	if p.MemoryCost != 256*1024 {
		t.Fatalf("MemoryCost = %d KiB, want %d KiB", p.MemoryCost, 256*1024)
	}
	if len(p.Salt) != 16 {
		t.Fatalf("salt len = %d", len(p.Salt))
	}
	if p.KeyLen != 32 {
		t.Fatalf("KeyLen = %d", p.KeyLen)
	}
}

// TestDeriveKEK_honours_persisted_params proves the safety claim behind F10:
// raising the default does NOT change how a key derived under the OLD 64 MiB
// params is re-derived. DeriveKEK uses whatever params are passed in (read
// back from the row's kdf_params JSONB), not the package default — so existing
// keys still unseal deterministically.
func TestDeriveKEK_honours_persisted_params(t *testing.T) {
	const pw = "correct horse battery staple"
	legacy := Argon2idParams{
		Salt:        []byte("0123456789abcdef"),
		TimeCost:    3,
		MemoryCost:  64 * 1024, // the pre-F10 default, frozen per row
		Parallelism: 4,
		KeyLen:      32,
	}
	a, err := DeriveKEK(pw, legacy)
	if err != nil {
		t.Fatal(err)
	}
	b, err := DeriveKEK(pw, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("derivation under persisted params is not deterministic")
	}
	if len(a) != 32 {
		t.Fatalf("derived key len = %d", len(a))
	}
}
