// SPDX-License-Identifier: AGPL-3.0-or-later
// Package crypto wraps AES-256-GCM with envelope encryption: a random
// data-encryption-key (DEK) protects the payload; the DEK itself is wrapped
// by the master key (derived from a mounted secret or provided by KMS).
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

// Encrypt protects plaintext under the given key, returning ciphertext that
// includes the random nonce as a 12-byte prefix.
func Encrypt(key, plaintext []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt reverses Encrypt.
func Decrypt(key, payload []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(payload) < gcm.NonceSize() {
		return nil, errors.New("payload too short")
	}
	nonce, ct := payload[:gcm.NonceSize()], payload[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, nil)
}

// NewDEK generates a fresh 256-bit data-encryption key.
func NewDEK() ([]byte, error) {
	dek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return nil, err
	}
	return dek, nil
}

// Versioned envelope (introduced with migration 0027). Format:
//
//	[1B fmt] [1B master_key_version (1..255)] [12B nonce] [ct + 16B tag]
//
// fmt is the envelope schema version (bump if we ever swap algorithms);
// master_key_version selects which row in `master_keys` produced the
// wrapping key. EncryptV/DecryptV are the path new code should take —
// the unversioned Encrypt/Decrypt above are retained only so existing
// data written before the backfill stays readable.
//
// Two fmt bytes are recognised:
//   - fmt=0x01 (legacy): the 2-byte header is NOT authenticated. Decrypt
//     opens the GCM ciphertext with no AAD.
//   - fmt=0x02: the 2-byte header is bound as GCM AAD so the fmt and
//     key-version bytes cannot be tampered with undetected. New writes
//     use this format; DecryptV still opens fmt=0x01 blobs for backward
//     compatibility.
const (
	envelopeFmtV1     byte = 0x01
	envelopeFmtV2     byte = 0x02
	envelopeHeaderLen int  = 2
)

// KeyForVersion returns the unsealed master key for the given version,
// or an error if that version is unavailable (sealed, purged, unknown).
// The seal manager implements this; aesgcm only declares the contract
// so it doesn't depend on the seal package.
type KeyForVersion func(version uint8) ([]byte, error)

// EncryptV stamps the envelope header (fmt=0x02, master-key-version)
// and a fresh 12-byte nonce, then AES-256-GCM-seals the plaintext with
// the 2-byte header bound as additional authenticated data (AAD) so the
// fmt and key-version bytes are tamper-evident. keyVersion must be >= 1
// — version 0 is reserved by DecryptV to signal "not a versioned blob".
func EncryptV(keyVersion uint8, key, plaintext []byte) ([]byte, error) {
	if keyVersion == 0 {
		return nil, errors.New("master key version must be >= 1")
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := make([]byte, envelopeHeaderLen+gcm.NonceSize(), envelopeHeaderLen+gcm.NonceSize()+len(plaintext)+gcm.Overhead())
	out[0] = envelopeFmtV2
	out[1] = keyVersion
	nonce := out[envelopeHeaderLen : envelopeHeaderLen+gcm.NonceSize()]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	// Bind the header [fmt][key_version] as AAD. Seal appends the
	// ciphertext+tag to out (which already holds header+nonce).
	return gcm.Seal(out, nonce, plaintext, out[:envelopeHeaderLen]), nil
}

// DecryptV peels the envelope header, asks getKey for the matching
// master key, and AES-256-GCM-opens the ciphertext. Both envelope
// formats are accepted: fmt=0x02 binds the 2-byte header as AAD (so a
// flipped fmt/version byte fails tag verification); fmt=0x01 is the
// legacy format written before the AAD binding, opened with no AAD so
// existing blobs stay readable. The GCM auth tag is the real format
// discriminator: a legacy unversioned blob whose random first byte
// happens to equal a known fmt will fail tag verification with
// overwhelming probability, so callers can safely fall back to legacy
// Decrypt on auth-tag errors.
func DecryptV(getKey KeyForVersion, blob []byte) ([]byte, error) {
	const minLen = envelopeHeaderLen + 12 + 16 // header + nonce + GCM tag
	if len(blob) < minLen {
		return nil, errors.New("blob too short for versioned envelope")
	}
	if blob[0] != envelopeFmtV1 && blob[0] != envelopeFmtV2 {
		return nil, fmt.Errorf("unsupported envelope fmt 0x%02x", blob[0])
	}
	keyVer := blob[1]
	if keyVer == 0 {
		return nil, errors.New("invalid master key version 0")
	}
	key, err := getKey(keyVer)
	if err != nil {
		return nil, fmt.Errorf("master key v%d unavailable: %w", keyVer, err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("master key v%d wrong length %d", keyVer, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := blob[envelopeHeaderLen : envelopeHeaderLen+gcm.NonceSize()]
	ct := blob[envelopeHeaderLen+gcm.NonceSize():]
	// fmt=0x02 authenticates the header as AAD; fmt=0x01 used no AAD.
	var aad []byte
	if blob[0] == envelopeFmtV2 {
		aad = blob[:envelopeHeaderLen]
	}
	return gcm.Open(nil, nonce, ct, aad)
}

// EnvelopeKeyVersion returns the master-key-version stamped in a
// versioned blob without attempting to decrypt. Used by the rotation
// worker to decide whether a blob still needs re-wrapping. Returns
// (0, false) for blobs that are not in a recognised envelope format.
func EnvelopeKeyVersion(blob []byte) (uint8, bool) {
	if len(blob) < envelopeHeaderLen {
		return 0, false
	}
	if blob[0] != envelopeFmtV1 && blob[0] != envelopeFmtV2 {
		return 0, false
	}
	return blob[1], true
}
