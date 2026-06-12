// SPDX-License-Identifier: AGPL-3.0-or-later
package pki

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/auth/sessions"
)

// CompoundTokenPrefix marks a self-describing enrollment token so the
// agent can tell it apart from the legacy raw-secret form. The number
// after the dot is the format version — bump it if the JSON shape ever
// changes incompatibly.
const CompoundTokenPrefix = "pgbcv1."

// CompoundClaims is the JSON payload base64url-encoded after the
// CompoundTokenPrefix. Field names are short to keep the resulting token
// reasonable to copy/paste in a terminal.
//
//	u — console HTTP base URL the agent must dial during enroll
//	s — the legacy one-shot secret (the only thing the wire protocol
//	    at /api/v1/agents/enroll actually validates today)
//	f — optional SHA-256 of the console CA's SubjectPublicKeyInfo, in
//	    lowercase hex. When set, the agent pins the TLS handshake against
//	    it. Only meaningful when the enrollment endpoint is served with
//	    a cert minted by that CA — typical deployments front the endpoint
//	    with a public CA (Let's Encrypt) so the field is left empty and
//	    the agent falls back to system trust for the bootstrap hop.
//	e — Unix expiry (matches enrollment_tokens.expires_at)
//	c — optional cluster ID hint (UI side use; the secret already binds it
//	    server-side, but having it in the token lets clients display nice
//	    context without an extra round-trip)
type CompoundClaims struct {
	URL           string `json:"u"`
	Secret        string `json:"s"`
	CAFingerprint string `json:"f,omitempty"`
	ExpiresUnix   int64  `json:"e"`
	ClusterID     string `json:"c,omitempty"`
}

// BuildCompoundToken returns the pgbcv1.<base64url> form. Returns an
// empty string (no error) when URL or secret are missing — callers fall
// back to the legacy "raw secret" token. The CA fingerprint is optional;
// when empty the agent uses system trust for the bootstrap HTTPS hop.
func BuildCompoundToken(claims CompoundClaims) (string, error) {
	if claims.URL == "" || claims.Secret == "" {
		return "", nil
	}
	// #nosec G117 -- The enrollment token is intentionally a serialized
	// envelope of {URL, secret, CA fingerprint}; the secret is the whole
	// point of the token, not a leak.
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return CompoundTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// ParseCompoundToken inspects a token string. Returns (claims, true) for
// a well-formed compound token, (nil, false) for anything else (including
// the legacy raw-secret form). Callers fall back to treating the input
// as a plain secret when ok is false.
func ParseCompoundToken(s string) (*CompoundClaims, bool) {
	if !strings.HasPrefix(s, CompoundTokenPrefix) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, CompoundTokenPrefix))
	if err != nil {
		return nil, false
	}
	var c CompoundClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, false
	}
	return &c, true
}

// EnrollmentTokenManager creates and consumes one-shot enrollment tokens.
type EnrollmentTokenManager struct {
	pool *pgxpool.Pool
}

func NewEnrollmentTokenManager(pool *pgxpool.Pool) *EnrollmentTokenManager {
	return &EnrollmentTokenManager{pool: pool}
}

// EnrollmentToken is the structure returned to the operator. The plaintext
// token is shown only once; the database stores its SHA-256 only.
type EnrollmentToken struct {
	Token     string
	ClusterID uuid.UUID
	ExpiresAt time.Time
}

// Issue generates a new token for a cluster.
func (m *EnrollmentTokenManager) Issue(ctx context.Context, clusterID, createdBy uuid.UUID, ttl time.Duration) (*EnrollmentToken, error) {
	tok, err := sessions.RandomToken()
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(tok))
	exp := time.Now().UTC().Add(ttl)
	const q = `
		INSERT INTO enrollment_tokens (token_hash, cluster_id, created_by, expires_at)
		VALUES ($1, $2, $3, $4)
	`
	if _, err := m.pool.Exec(ctx, q, hex.EncodeToString(hash[:]), clusterID, createdBy, exp); err != nil {
		return nil, err
	}
	return &EnrollmentToken{Token: tok, ClusterID: clusterID, ExpiresAt: exp}, nil
}

// Consume atomically validates and burns a token, returning the cluster ID.
// Concurrent consumption attempts are serialized by the row lock.
func (m *EnrollmentTokenManager) Consume(ctx context.Context, plaintext string) (uuid.UUID, error) {
	hash := sha256.Sum256([]byte(plaintext))
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	const sel = `
		SELECT cluster_id FROM enrollment_tokens
		WHERE token_hash = $1 AND consumed_at IS NULL AND expires_at > now()
		FOR UPDATE
	`
	var clusterID uuid.UUID
	if err := tx.QueryRow(ctx, sel, hex.EncodeToString(hash[:])).Scan(&clusterID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, errors.New("invalid or expired enrollment token")
		}
		return uuid.Nil, err
	}
	const upd = `UPDATE enrollment_tokens SET consumed_at = now() WHERE token_hash = $1`
	if _, err := tx.Exec(ctx, upd, hex.EncodeToString(hash[:])); err != nil {
		return uuid.Nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	return clusterID, nil
}
