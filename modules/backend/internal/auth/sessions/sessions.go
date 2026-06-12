// SPDX-License-Identifier: AGPL-3.0-or-later
// Package sessions handles the HTTP-only signed cookie that backs every
// authenticated request. The session row in the DB is the source of truth;
// the cookie carries an HMAC-signed reference to the row.
package sessions

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	CookieName = "pgbc_session"
	// maxAge is the sliding inactivity window: a session idle longer than
	// this expires. Active sessions are re-issued (slid) on validation.
	maxAge = time.Hour
	// absoluteMax caps the total lifetime from issued_at regardless of
	// activity, so a stolen-but-kept-active cookie cannot live forever
	// (auth S2).
	absoluteMax = 12 * time.Hour
	// slideThreshold: re-issue once the session is past this fraction of its
	// window, to avoid rewriting the row on every single request.
	slideAfter = maxAge / 2
	// minSecretLen is the minimum length (bytes) of the manager signing key.
	// A short HMAC key is trivially brute-forceable, so New() rejects it.
	minSecretLen = 32
	// sessionSecretLen is the size of the random per-session secret. It is
	// mixed into the HMAC and stored hashed in the row so the cookie is not
	// a pure function of the (guessable/enumerable) session UUID.
	sessionSecretLen = 32
)

// Manager creates, reads, and revokes sessions.
type Manager struct {
	pool   *pgxpool.Pool
	secret []byte
	secure bool
}

// New constructs the manager. It returns an error when the signing secret is
// shorter than minSecretLen — a weak HMAC key undermines every session cookie,
// so we fail closed at construction rather than silently accept it.
func New(pool *pgxpool.Pool, secret []byte, secureCookie bool) (*Manager, error) {
	if len(secret) < minSecretLen {
		return nil, fmt.Errorf("session secret too short: got %d bytes, need >= %d", len(secret), minSecretLen)
	}
	return &Manager{pool: pool, secret: secret, secure: secureCookie}, nil
}

// Issue creates a new session for the user and returns the signed cookie.
// On login a fresh session id AND a fresh per-session secret are minted, so a
// pre-login cookie can never be fixated onto the authenticated session
// (F6: session-fixation defense).
func (m *Manager) Issue(ctx context.Context, userID uuid.UUID, refreshToken, ua, ip string) (*http.Cookie, error) {
	id := uuid.New()
	secret, secretHash, err := newSessionSecret()
	if err != nil {
		return nil, err
	}
	rtHash := sha256.Sum256([]byte(refreshToken))
	expiresAt := time.Now().UTC().Add(maxAge)
	// NOTE(migration): requires a new column on `sessions`:
	//   ALTER TABLE sessions ADD COLUMN secret_hash BYTEA NOT NULL DEFAULT '\x';
	// The per-session secret is stored only as a SHA-256 hash; the raw secret
	// lives solely in the cookie, so a stolen DB row cannot mint a valid cookie.
	const q = `
		INSERT INTO sessions (id, user_id, expires_at, refresh_token_hash, secret_hash, user_agent, ip_addr)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, '')::inet)
	`
	if _, err := m.pool.Exec(ctx, q, id, userID, expiresAt, rtHash[:], secretHash, ua, ip); err != nil {
		return nil, fmt.Errorf("insert session: %w", err)
	}
	return m.cookie(id, secret, expiresAt), nil
}

// newSessionSecret mints a random per-session secret and its SHA-256 hash.
// The raw secret is returned for the cookie; only the hash is persisted.
func newSessionSecret() (secret string, secretHash []byte, err error) {
	b := make([]byte, sessionSecretLen)
	if _, err := rand.Read(b); err != nil {
		return "", nil, fmt.Errorf("session secret: %w", err)
	}
	secret = base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(secret))
	return secret, h[:], nil
}

// Validate parses the cookie and returns the user ID for the active session.
// When the session is past slideAfter and still under its absolute cap, it is
// re-issued (sliding expiry) and a refreshed cookie is returned (nil
// otherwise) for the caller to set on the response.
func (m *Manager) Validate(ctx context.Context, r *http.Request) (uuid.UUID, *http.Cookie, error) {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("session cookie missing: %w", err)
	}
	id, secret, err := m.verifySigned(c.Value)
	if err != nil {
		return uuid.Nil, nil, err
	}
	const q = `
		SELECT user_id, expires_at, issued_at, secret_hash
		FROM sessions
		WHERE id = $1 AND revoked_at IS NULL AND expires_at > now()`
	var (
		userID            uuid.UUID
		expiresAt, issued time.Time
		secretHash        []byte
	)
	if err := m.pool.QueryRow(ctx, q, id).Scan(&userID, &expiresAt, &issued, &secretHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil, errors.New("session expired or revoked")
		}
		return uuid.Nil, nil, err
	}
	// F6: the cookie must carry the per-session secret whose hash is stored on
	// the row. This means the cookie is not a pure function of the (guessable)
	// UUID — an attacker who only knows/enumerates the id cannot forge it, and
	// a row leaked from the DB (hash only) cannot reconstruct a valid cookie.
	gotHash := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare(gotHash[:], secretHash) != 1 {
		return uuid.Nil, nil, errors.New("invalid session secret")
	}

	// Sliding re-issue: if we're past the slide threshold (i.e. the window
	// is more than half elapsed) and the absolute cap hasn't been reached,
	// ROTATE the session — mint a new id + secret, invalidate the old row —
	// and hand back a refreshed cookie. Rotating on slide means a captured
	// cookie has at most one slide window of validity (F6).
	now := time.Now().UTC()
	absoluteDeadline := issued.Add(absoluteMax)
	var refreshed *http.Cookie
	if now.After(expiresAt.Add(-slideAfter)) && now.Before(absoluteDeadline) {
		newExp := now.Add(maxAge)
		if newExp.After(absoluteDeadline) {
			newExp = absoluteDeadline
		}
		if rc, err := m.rotate(ctx, id, newExp); err == nil {
			refreshed = rc
		}
	}
	return userID, refreshed, nil
}

// rotate atomically issues a successor session (new id, new secret, preserved
// issued_at so the absolute cap still applies) and revokes the old one, then
// returns the cookie for the new id. Carrying issued_at forward keeps the
// absolute-lifetime cap honest across rotations.
func (m *Manager) rotate(ctx context.Context, oldID uuid.UUID, newExp time.Time) (*http.Cookie, error) {
	newID := uuid.New()
	secret, secretHash, err := newSessionSecret()
	if err != nil {
		return nil, err
	}
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Carry forward refresh_token_hash, ua, ip from the old row; revoke it
	// only if it is still the live row (guards a concurrent rotate/revoke).
	const ins = `
		INSERT INTO sessions (id, user_id, issued_at, expires_at, refresh_token_hash, secret_hash, user_agent, ip_addr)
		SELECT $1, user_id, issued_at, $3, refresh_token_hash, $4, user_agent, ip_addr
		FROM sessions WHERE id = $2 AND revoked_at IS NULL
	`
	tag, err := tx.Exec(ctx, ins, newID, oldID, newExp, secretHash)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		// Old row already gone/revoked (e.g. concurrent rotate) — abort.
		return nil, errors.New("session no longer active")
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, oldID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return m.cookie(newID, secret, newExp), nil
}

// Revoke flags the session as revoked. Subsequent calls fail Validate().
// No cookie / invalid cookie are not errors at this layer — there is simply
// nothing to revoke, which is the desired post-condition for /logout.
func (m *Manager) Revoke(ctx context.Context, r *http.Request) error {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return nil //nolint:nilerr // no session, nothing to revoke
	}
	id, _, err := m.verifySigned(c.Value)
	if err != nil {
		return nil //nolint:nilerr // forged/expired cookie, nothing to revoke
	}
	_, err = m.pool.Exec(ctx, `UPDATE sessions SET revoked_at = now() WHERE id = $1`, id)
	return err
}

func (m *Manager) cookie(id uuid.UUID, secret string, exp time.Time) *http.Cookie {
	value := m.sign(id, secret)
	// #nosec G124 -- HttpOnly + Secure + SameSite all set; Secure is
	// driven by m.secure so the validation harness can run over HTTP.
	return &http.Cookie{
		Name:     CookieName,
		Value:    value,
		Path:     "/",
		Expires:  exp,
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		Secure:   m.secure,
		SameSite: http.SameSiteLaxMode,
	}
}

// sign produces "<sessionID>.<secret>.<base64url-hmac>". The HMAC covers both
// the id and the per-session secret so neither can be tampered independently.
func (m *Manager) sign(id uuid.UUID, secret string) string {
	body := id.String() + "." + secret
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return body + "." + sig
}

// verifySigned validates the HMAC and returns the session id and the raw
// per-session secret (the caller checks the secret against the row's hash).
func (m *Manager) verifySigned(s string) (uuid.UUID, string, error) {
	parts := strings.SplitN(s, ".", 3)
	if len(parts) != 3 {
		return uuid.Nil, "", errors.New("malformed cookie")
	}
	id, err := uuid.Parse(parts[0])
	if err != nil {
		return uuid.Nil, "", errors.New("malformed session id")
	}
	secret := parts[1]
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(parts[0] + "." + secret))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(parts[2])) {
		return uuid.Nil, "", errors.New("invalid signature")
	}
	return id, secret, nil
}

// RandomToken generates a 32-byte URL-safe token suitable for refresh tokens
// or single-use links.
func RandomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
