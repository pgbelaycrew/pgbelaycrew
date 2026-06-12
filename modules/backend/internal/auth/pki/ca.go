// SPDX-License-Identifier: AGPL-3.0-or-later
// Package pki manages the internal certificate authority used to enroll
// pgBelayCrew agents over mTLS. The CA private key is encrypted at rest with
// the master key (see internal/crypto). Issuance, revocation, and CRL
// generation all go through this package.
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/seal"
)

// CA wraps a CA certificate and its decrypted private key. The private
// key at rest is wrapped through the seal manager so a sealed system
// cannot read or mint a CA. Multiple CA instances coexist while a
// rollover is in progress: an `active` row that signs new things plus
// `pending` / `retiring` / `compromised` rows still in the trust pool.
type CA struct {
	ID      uuid.UUID
	Status  string // active | pending | retiring | retired | compromised | purged
	Cert    *x509.Certificate
	CertPEM []byte
	Key     *ecdsa.PrivateKey
	pool    *pgxpool.Pool
	seal    *seal.Manager
}

// LoadOrCreate fetches the active CA, or generates a new one if absent.
func LoadOrCreate(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager) (*CA, error) {
	ca, err := loadActive(ctx, pool, sealMgr)
	if err == nil {
		return ca, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return create(ctx, pool, sealMgr)
}

// LoadAllForTrust loads every CA row whose status places it in the trust
// pool: `active`, `pending`, `retiring`, `compromised`. The first
// returned CA is the active one (or nil if the system has never been
// initialised); the rest is the trust slice. `purged` and `retired`
// rows are excluded — their cert is no longer presented as a `ClientCA`.
func LoadAllForTrust(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager) (active *CA, trusted []*CA, err error) {
	const q = `
		SELECT id, status, cert_pem, private_key_encrypted
		FROM pki_ca
		WHERE status IN ('active','pending','retiring','compromised')
		ORDER BY CASE status
			WHEN 'active' THEN 0
			WHEN 'pending' THEN 1
			WHEN 'retiring' THEN 2
			WHEN 'compromised' THEN 3
			ELSE 4
		END, created_at
	`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var status string
		var certPEM, encKey []byte
		if err := rows.Scan(&id, &status, &certPEM, &encKey); err != nil {
			return nil, nil, err
		}
		ca, err := buildCA(id, status, certPEM, encKey, pool, sealMgr)
		if err != nil {
			return nil, nil, err
		}
		// Backfill subject_cn / fingerprint / not_before / not_after
		// for rows that pre-date migration 0028 (or were inserted on
		// older code paths that didn't fill them). Idempotent: a
		// NULL guard in the WHERE clause makes a second call a no-op.
		backfillCAMetadata(ctx, pool, ca)
		if status == "active" && active == nil {
			active = ca
		} else {
			trusted = append(trusted, ca)
		}
	}
	return active, trusted, rows.Err()
}

func loadActive(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager) (*CA, error) {
	const q = `SELECT id, status, cert_pem, private_key_encrypted FROM pki_ca WHERE status = 'active'`
	var id uuid.UUID
	var status string
	var certPEM, encKey []byte
	if err := pool.QueryRow(ctx, q).Scan(&id, &status, &certPEM, &encKey); err != nil {
		return nil, err
	}
	ca, err := buildCA(id, status, certPEM, encKey, pool, sealMgr)
	if err != nil {
		return nil, err
	}
	backfillCAMetadata(ctx, pool, ca)
	return ca, nil
}

// LoadByID fetches a single CA row by id (any non-purged status). Used
// by the rotation engine when it wants to re-load a row after a state
// transition.
func LoadByID(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager, id uuid.UUID) (*CA, error) {
	const q = `SELECT id, status, cert_pem, private_key_encrypted FROM pki_ca WHERE id = $1`
	var status string
	var certPEM, encKey []byte
	if err := pool.QueryRow(ctx, q, id).Scan(&id, &status, &certPEM, &encKey); err != nil {
		return nil, err
	}
	if status == "purged" {
		return nil, errors.New("CA is purged")
	}
	return buildCA(id, status, certPEM, encKey, pool, sealMgr)
}

func buildCA(id uuid.UUID, status string, certPEM, encKey []byte, pool *pgxpool.Pool, sealMgr *seal.Manager) (*CA, error) {
	cert, err := decodeCertPEM(certPEM)
	if err != nil {
		return nil, err
	}
	keyBytes, err := sealMgr.Decrypt(encKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt CA key: %w", err)
	}
	key, err := x509.ParseECPrivateKey(keyBytes)
	if err != nil {
		return nil, err
	}
	return &CA{
		ID: id, Status: status, Cert: cert, CertPEM: certPEM, Key: key,
		pool: pool, seal: sealMgr,
	}, nil
}

func create(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager) (*CA, error) {
	cert, certPEM, key, encKey, err := generateCAMaterial(sealMgr, "pgBelayCrew Internal CA")
	if err != nil {
		return nil, err
	}
	id := uuid.New()
	const q = `
		INSERT INTO pki_ca (id, cert_pem, private_key_encrypted, status,
		                   subject_cn, not_before, not_after, fingerprint)
		VALUES ($1, $2, $3, 'active', $4, $5, $6, $7)
	`
	fp, _ := caSPKIHex(cert)
	if _, err := pool.Exec(ctx, q, id, certPEM, encKey,
		cert.Subject.CommonName, cert.NotBefore, cert.NotAfter, fp); err != nil {
		return nil, err
	}
	return &CA{ID: id, Status: "active", Cert: cert, CertPEM: certPEM, Key: key, pool: pool, seal: sealMgr}, nil
}

// MintNewPending generates a fresh ECDSA P-256 key, self-signs a 10-year
// CA cert, and inserts it as a `pending` row. Used by the rollover
// engine on Execute. The pki_ca_one_pending partial index blocks a
// duplicate `pending` row.
func MintNewPending(ctx context.Context, pool *pgxpool.Pool, sealMgr *seal.Manager, subjectCN string) (*CA, error) {
	cert, certPEM, key, encKey, err := generateCAMaterial(sealMgr, subjectCN)
	if err != nil {
		return nil, err
	}
	id := uuid.New()
	const q = `
		INSERT INTO pki_ca (id, cert_pem, private_key_encrypted, status,
		                   subject_cn, not_before, not_after, fingerprint)
		VALUES ($1, $2, $3, 'pending', $4, $5, $6, $7)
	`
	fp, _ := caSPKIHex(cert)
	if _, err := pool.Exec(ctx, q, id, certPEM, encKey,
		cert.Subject.CommonName, cert.NotBefore, cert.NotAfter, fp); err != nil {
		return nil, err
	}
	return &CA{ID: id, Status: "pending", Cert: cert, CertPEM: certPEM, Key: key, pool: pool, seal: sealMgr}, nil
}

func generateCAMaterial(sealMgr *seal.Manager, subjectCN string) (*x509.Certificate, []byte, *ecdsa.PrivateKey, []byte, error) {
	if subjectCN == "" {
		subjectCN = "pgBelayCrew Internal CA"
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: subjectCN},
		NotBefore:             time.Now().Add(-1 * time.Minute),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	encKey, err := sealMgr.Encrypt(keyDER)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return cert, certPEM, key, encKey, nil
}

// IssueAgentCert issues a 90-day client certificate. The agent's public key
// is provided as a CSR-style ECDSA public key (P-256). The returned PEM
// blocks are the certificate and the freshly minted private key — the
// agent receives both at enrollment time.
func (ca *CA) IssueAgentCert(ctx context.Context, agentID *uuid.UUID, commonName string) (certPEM, keyPEM []byte, fingerprint string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().AddDate(0, 0, 90),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
	if err != nil {
		return nil, nil, "", err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, "", err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, "", err
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	fingerprint = fingerprintFromCert(cert)
	const q = `
		INSERT INTO agent_certificates (agent_id, fingerprint, serial, expires_at, ca_id)
		VALUES ($1, $2, $3, $4, $5)
	`
	if _, err := ca.pool.Exec(ctx, q, agentID, fingerprint, serial.String(), tmpl.NotAfter, ca.ID); err != nil {
		return nil, nil, "", err
	}
	return certPEM, keyPEM, fingerprint, nil
}

// IssueServerCert mints a TLS serving cert signed by the internal CA. Used
// by the gRPC AgentService listener so agents can verify the console with
// the same trust root they were enrolled under (`console-ca.pem`).
//
// `dnsNames` populates the SAN list — pass every name an agent's TOML
// might dial (e.g. {"console", "localhost"}).
func (ca *CA) IssueServerCert(commonName string, dnsNames []string) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
	if err != nil {
		return nil, nil, err
	}
	// Bundle the issuing CA after the leaf so the TLS handshake presents
	// the full chain. Agents pin against the CA's SPKI fingerprint carried
	// in their enrollment token, so the CA cert must appear in
	// cs.PeerCertificates for the pin to be satisfied.
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Cert.Raw})
	certPEM = append(leafPEM, caPEM...)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// LinkCertToAgent backfills agent_certificates.agent_id once the agent row
// exists. Used by the enrollment flow which mints the cert first.
func (ca *CA) LinkCertToAgent(ctx context.Context, fingerprint string, agentID uuid.UUID) (int64, error) {
	const q = `UPDATE agent_certificates SET agent_id = $2 WHERE fingerprint = $1 AND agent_id IS NULL`
	tag, err := ca.pool.Exec(ctx, q, fingerprint, agentID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// Revoke marks the certificate as revoked. Subsequent CRL renderings include
// it, and the gRPC handshake middleware refuses connections from this fp.
func (ca *CA) Revoke(ctx context.Context, fingerprint, reason string) error {
	const q = `UPDATE agent_certificates SET revoked_at = now(), revoked_reason = $2 WHERE fingerprint = $1 AND revoked_at IS NULL`
	_, err := ca.pool.Exec(ctx, q, fingerprint, reason)
	return err
}

// CRL renders an X.509 v2 CRL containing every revoked agent cert. Callers
// serve it from /pki/crl.pem with cache-control headers.
func (ca *CA) CRL(ctx context.Context) ([]byte, error) {
	const q = `SELECT serial, revoked_at FROM agent_certificates WHERE revoked_at IS NOT NULL`
	rows, err := ca.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revoked []x509.RevocationListEntry
	for rows.Next() {
		var serialStr string
		var revokedAt time.Time
		if err := rows.Scan(&serialStr, &revokedAt); err != nil {
			return nil, err
		}
		serial := new(big.Int)
		serial.SetString(serialStr, 10)
		revoked = append(revoked, x509.RevocationListEntry{
			SerialNumber:   serial,
			RevocationTime: revokedAt,
		})
	}
	tmpl := &x509.RevocationList{
		Number:                    big.NewInt(time.Now().Unix()),
		ThisUpdate:                time.Now(),
		NextUpdate:                time.Now().Add(5 * time.Minute),
		RevokedCertificateEntries: revoked,
	}
	der, err := x509.CreateRevocationList(rand.Reader, tmpl, ca.Cert, ca.Key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der}), nil
}

// IsAgentFingerprintValid checks whether the cert is currently usable.
func (ca *CA) IsAgentFingerprintValid(ctx context.Context, fp string) (uuid.UUID, error) {
	const q = `SELECT agent_id FROM agent_certificates WHERE fingerprint = $1 AND revoked_at IS NULL AND expires_at > now()`
	var id *uuid.UUID
	if err := ca.pool.QueryRow(ctx, q, fp).Scan(&id); err != nil {
		return uuid.Nil, err
	}
	if id == nil {
		return uuid.Nil, errors.New("cert not bound to an agent yet")
	}
	return *id, nil
}

// CertExpiresAt returns the leaf NotAfter for a fingerprint. Used by the
// gRPC server to decide whether to nudge the agent into a CSR-based
// rotation on connect. Returns the zero time if the fingerprint is
// unknown or revoked, which the caller treats as "no nudge".
func (ca *CA) CertExpiresAt(ctx context.Context, fp string) (time.Time, error) {
	const q = `SELECT expires_at FROM agent_certificates WHERE fingerprint = $1 AND revoked_at IS NULL`
	var t time.Time
	if err := ca.pool.QueryRow(ctx, q, fp).Scan(&t); err != nil {
		return time.Time{}, err
	}
	return t, nil
}

func decodeCertPEM(pemBytes []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("invalid CA cert PEM")
	}
	return x509.ParseCertificate(block.Bytes)
}

// caSPKIHex computes the hex-encoded SHA-256 of a CA cert's
// SubjectPublicKeyInfo. Wrapper around the package-level helper that
// tolerates a nil cert by returning empty.
func caSPKIHex(cert *x509.Certificate) (string, error) {
	if cert == nil {
		return "", errors.New("nil cert")
	}
	return CASPKIFingerprint(&CA{Cert: cert})
}

// backfillCAMetadata populates the subject_cn / not_before / not_after /
// fingerprint columns from the in-memory parsed cert. Rows created
// before migration 0028 ran (or before this code shipped) carry NULLs
// in those columns; the UI then renders dashes. The function only
// writes columns that are still NULL — once filled, subsequent calls
// are no-ops. Errors are logged at the call site (or simply swallowed)
// because metadata backfill is cosmetic; a transient write failure
// should not block CA load.
func backfillCAMetadata(ctx context.Context, pool *pgxpool.Pool, ca *CA) {
	if ca == nil || ca.Cert == nil {
		return
	}
	fp, err := caSPKIHex(ca.Cert)
	if err != nil {
		return
	}
	const q = `
		UPDATE pki_ca
		SET subject_cn  = COALESCE(subject_cn,  $2),
		    not_before  = COALESCE(not_before,  $3),
		    not_after   = COALESCE(not_after,   $4),
		    fingerprint = COALESCE(fingerprint, $5)
		WHERE id = $1
		  AND ( subject_cn  IS NULL
		     OR not_before  IS NULL
		     OR not_after   IS NULL
		     OR fingerprint IS NULL )
	`
	_, _ = pool.Exec(ctx, q, ca.ID, ca.Cert.Subject.CommonName, ca.Cert.NotBefore, ca.Cert.NotAfter, fp)
}
