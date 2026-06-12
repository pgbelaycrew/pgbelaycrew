// SPDX-License-Identifier: AGPL-3.0-or-later
package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"
)

// encryptVLegacy builds a fmt=0x01 (pre-AAD) envelope blob the way the
// old EncryptV did — header NOT bound as AAD — so we can assert DecryptV
// still opens blobs written before the AAD binding shipped.
func encryptVLegacy(t *testing.T, keyVersion uint8, key, plaintext []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, envelopeHeaderLen+gcm.NonceSize())
	out[0] = envelopeFmtV1
	out[1] = keyVersion
	nonce := out[envelopeHeaderLen : envelopeHeaderLen+gcm.NonceSize()]
	// Deterministic nonce is fine for a test fixture.
	return gcm.Seal(out, nonce, plaintext, nil)
}

func TestEncryptRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte("hello, pgBelayCrew")
	ct, err := Encrypt(key, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(ct[12:], plaintext) {
		t.Fatal("ciphertext leaked plaintext")
	}
	pt, err := Decrypt(key, ct)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pt, plaintext) {
		t.Fatalf("plaintext mismatch: %s", pt)
	}
}

func TestEncryptRejectsShortKey(t *testing.T) {
	if _, err := Encrypt([]byte("short"), []byte("x")); err == nil {
		t.Fatal("expected error")
	}
}

func TestEncryptVRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte("hello, sealed pgBelayCrew")

	blob, err := EncryptV(7, key, plaintext)
	if err != nil {
		t.Fatal(err)
	}

	if blob[0] != 0x02 {
		t.Fatalf("envelope fmt byte = 0x%02x, want 0x02 (AAD-bound)", blob[0])
	}
	if blob[1] != 7 {
		t.Fatalf("key version byte = %d, want 7", blob[1])
	}
	if ver, ok := EnvelopeKeyVersion(blob); !ok || ver != 7 {
		t.Fatalf("EnvelopeKeyVersion = (%d, %v), want (7, true)", ver, ok)
	}

	getKey := func(v uint8) ([]byte, error) {
		if v != 7 {
			t.Fatalf("DecryptV asked for v%d, want v7", v)
		}
		return key, nil
	}
	pt, err := DecryptV(getKey, blob)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pt, plaintext) {
		t.Fatalf("plaintext mismatch: %s", pt)
	}
}

func TestEncryptVRejectsZeroVersion(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	if _, err := EncryptV(0, key, []byte("x")); err == nil {
		t.Fatal("expected error for version 0")
	}
}

func TestDecryptVTamperFails(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	blob, err := EncryptV(1, key, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	blob[len(blob)-1] ^= 0xFF // flip a bit in the GCM tag
	getKey := func(uint8) ([]byte, error) { return key, nil }
	if _, err := DecryptV(getKey, blob); err == nil {
		t.Fatal("expected GCM auth failure")
	}
}

func TestDecryptVWrongKeyFails(t *testing.T) {
	good := bytes.Repeat([]byte{0x42}, 32)
	bad := bytes.Repeat([]byte{0x43}, 32)
	blob, err := EncryptV(2, good, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	getKey := func(uint8) ([]byte, error) { return bad, nil }
	if _, err := DecryptV(getKey, blob); err == nil {
		t.Fatal("expected auth failure under wrong key")
	}
}

func TestDecryptVUnknownFmtRejected(t *testing.T) {
	blob := append([]byte{0x99, 1}, bytes.Repeat([]byte{0}, 12+16)...)
	getKey := func(uint8) ([]byte, error) { return bytes.Repeat([]byte{0x42}, 32), nil }
	if _, err := DecryptV(getKey, blob); err == nil {
		t.Fatal("expected error for unknown envelope fmt")
	}
}

// TestDecryptVTamperVersionByte proves the AAD binding (fmt=0x02): flipping
// the master-key-version byte in the header must fail authentication.
func TestDecryptVTamperVersionByte(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	blob, err := EncryptV(3, key, []byte("hello, AAD-bound world"))
	if err != nil {
		t.Fatal(err)
	}
	if blob[0] != envelopeFmtV2 {
		t.Fatalf("expected fmt=0x02, got 0x%02x", blob[0])
	}
	blob[1] ^= 0xFF // tamper the key-version header byte (now AAD)
	getKey := func(uint8) ([]byte, error) { return key, nil }
	if _, err := DecryptV(getKey, blob); err == nil {
		t.Fatal("expected GCM auth failure after tampering the version byte")
	}
}

// TestDecryptVTamperFmtByte proves flipping the fmt byte to the other
// recognised format fails authentication under fmt=0x02 (the header is AAD).
func TestDecryptVTamperFmtByte(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	blob, err := EncryptV(1, key, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	blob[0] = envelopeFmtV1 // downgrade fmt; AAD no longer matches what was sealed
	getKey := func(uint8) ([]byte, error) { return key, nil }
	if _, err := DecryptV(getKey, blob); err == nil {
		t.Fatal("expected GCM auth failure after downgrading the fmt byte")
	}
}

// TestDecryptVLegacyFmtStillDecrypts proves backward compatibility:
// blobs written in the old fmt=0x01 format (header not authenticated)
// still decrypt correctly.
func TestDecryptVLegacyFmtStillDecrypts(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte("a blob written before the AAD upgrade")
	blob := encryptVLegacy(t, 5, key, plaintext)

	if blob[0] != envelopeFmtV1 {
		t.Fatalf("fixture fmt = 0x%02x, want 0x01", blob[0])
	}
	if ver, ok := EnvelopeKeyVersion(blob); !ok || ver != 5 {
		t.Fatalf("EnvelopeKeyVersion(legacy) = (%d, %v), want (5, true)", ver, ok)
	}
	getKey := func(v uint8) ([]byte, error) {
		if v != 5 {
			t.Fatalf("asked for v%d, want v5", v)
		}
		return key, nil
	}
	pt, err := DecryptV(getKey, blob)
	if err != nil {
		t.Fatalf("legacy fmt=0x01 blob failed to decrypt: %v", err)
	}
	if !bytes.Equal(pt, plaintext) {
		t.Fatalf("legacy plaintext mismatch: %s", pt)
	}
}

func TestNewDEK(t *testing.T) {
	a, err := NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewDEK()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) {
		t.Fatal("two DEKs collided")
	}
	if len(a) != 32 {
		t.Fatalf("DEK length = %d", len(a))
	}
}
