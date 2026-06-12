// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
)

// agentCertOverlap is how long the *old* cert remains valid for handshake
// purposes after a successful rotation. New connections present the new
// cert; in-flight streams use the old one until they reconnect. Without
// the overlap a slow agent reconnect after rotation would race the
// expiry timestamp on the old fingerprint and start failing client-cert
// verification.
const agentCertOverlap = 24 * time.Hour

// IssueAgentCertFromCSR signs an agent-supplied CSR and binds the new
// fingerprint to the existing agent_id. Replaces the inline-keypair
// flow used at enrollment with a CSR-based one for ongoing rotation —
// the agent's private key never crosses the wire.
//
// Caller responsibility: agentID is derived from the *current* mTLS peer
// fingerprint (via IsAgentFingerprintValid) before calling this. We do
// not re-derive identity from the CSR itself: a CSR carries no proof of
// who is allowed to use that public key, only a self-signature proving
// possession of the corresponding private key.
//
// The previous fingerprint is kept valid for a 24h overlap so existing
// gRPC streams don't break mid-handshake when the renewal nudge arrives;
// the next reconnect picks up the new cert and the old fingerprint
// expires naturally.
func (ca *CA) IssueAgentCertFromCSR(ctx context.Context, agentID uuid.UUID, csrPEM []byte, commonName string) (certPEM []byte, fingerprint string, notAfter time.Time, err error) {
	csr, err := parseAndValidateCSR(csrPEM)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, "", time.Time{}, err
	}
	notAfter = time.Now().AddDate(0, 0, 90)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, csr.PublicKey, ca.Key)
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("sign cert: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	fingerprint = fingerprintFromCert(cert)

	// Persist the new fingerprint and shorten the old one's validity to
	// the overlap window so revocation/expiry does the right thing.
	if err := ca.persistRotation(ctx, agentID, fingerprint, serial.String(), notAfter); err != nil {
		return nil, "", time.Time{}, err
	}
	return certPEM, fingerprint, notAfter, nil
}

// parseAndValidateCSR enforces the key-policy invariants the console
// requires for any agent cert: PEM-wrapped CSR, well-formed X.509 v1
// CertificateRequest, valid self-signature (proves possession of the
// private key), ECDSA P-256 public key (matches the rest of the PKI).
//
// We do NOT trust the Subject CN: identity is bound at the call site
// from the mTLS peer fingerprint. A misbehaving agent that forges a CN
// in its CSR can't escape its own identity.
func parseAndValidateCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("csr: expected PEM block of type CERTIFICATE REQUEST")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("csr: parse: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("csr: signature: %w", err)
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("csr: public key is not ECDSA")
	}
	if pub.Curve != elliptic.P256() {
		return nil, errors.New("csr: ECDSA curve must be P-256")
	}
	return csr, nil
}

// persistRotation inserts the new fingerprint and shrinks the old
// fingerprint's expiry to the overlap window in a single transaction so
// the IsAgentFingerprintValid lookup never sees a state where neither
// fingerprint resolves to an agent.
func (ca *CA) persistRotation(ctx context.Context, agentID uuid.UUID, newFingerprint, newSerial string, newNotAfter time.Time) error {
	tx, err := ca.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const insert = `
		INSERT INTO agent_certificates (agent_id, fingerprint, serial, expires_at)
		VALUES ($1, $2, $3, $4)
	`
	if _, err := tx.Exec(ctx, insert, agentID, newFingerprint, newSerial, newNotAfter); err != nil {
		return fmt.Errorf("persist new cert: %w", err)
	}
	// Cap older active certs for this agent to a short overlap. Capping
	// (rather than revoking) preserves the in-flight handshake property:
	// the old cert is good enough for one more reconnect, then it ages
	// out. If a key compromise happens, operators still have Revoke.
	const shrink = `
		UPDATE agent_certificates
		SET expires_at = LEAST(expires_at, $3)
		WHERE agent_id = $1
		  AND fingerprint <> $2
		  AND revoked_at IS NULL
		  AND expires_at > $3
	`
	overlapDeadline := time.Now().Add(agentCertOverlap)
	if _, err := tx.Exec(ctx, shrink, agentID, newFingerprint, overlapDeadline); err != nil {
		return fmt.Errorf("shrink old cert: %w", err)
	}
	return tx.Commit(ctx)
}
