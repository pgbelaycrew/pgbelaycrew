// SPDX-License-Identifier: AGPL-3.0-or-later
package verifications

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/seal"
)

// SigningKey wraps the active Ed25519 keypair used to sign attestations.
type SigningKey struct {
	ID      uuid.UUID
	Public  ed25519.PublicKey
	Private ed25519.PrivateKey
}

// LoadOrCreateSigningKey returns the active signing key, generating one
// on the first call. Encryption of the private key at rest goes through
// the seal manager so it inherits the sealed/unsealed lifecycle: a
// sealed system cannot mint or read this key.
func LoadOrCreateSigningKey(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager) (*SigningKey, error) {
	if sealMgr == nil {
		return nil, errors.New("seal manager is required")
	}
	const sel = `SELECT id, public_key, private_key_encrypted FROM attestation_signing_keys WHERE active = true`
	var id uuid.UUID
	var pub, encPriv []byte
	err := pool.QueryRow(ctx, sel).Scan(&id, &pub, &encPriv)
	if err == nil {
		priv, err := sealMgr.Decrypt(encPriv)
		if err != nil {
			return nil, fmt.Errorf("decrypt signing key: %w", err)
		}
		// Validate the decrypted blob is a well-formed Ed25519 private key
		// (G14). A corrupt/truncated blob would otherwise pass through here
		// and panic deep inside ed25519.Sign at attestation time; fail loud
		// and early instead.
		if len(priv) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("decrypted signing key has wrong length %d (want %d)", len(priv), ed25519.PrivateKeySize)
		}
		return &SigningKey{ID: id, Public: pub, Private: priv}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	encPriv, err = sealMgr.Encrypt(privKey)
	if err != nil {
		return nil, err
	}
	id = uuid.New()
	const ins = `INSERT INTO attestation_signing_keys (id, public_key, private_key_encrypted) VALUES ($1, $2, $3)`
	if _, err := pool.Exec(ctx, ins, id, []byte(pubKey), encPriv); err != nil {
		return nil, err
	}
	return &SigningKey{ID: id, Public: pubKey, Private: privKey}, nil
}
