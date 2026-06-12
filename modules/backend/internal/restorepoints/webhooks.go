// SPDX-License-Identifier: AGPL-3.0-or-later
package restorepoints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/auth/sessions"
)

// WebhookTokenStore manages service tokens used by CI/CD pipelines to
// create restore points without an interactive session.
type WebhookTokenStore struct{ pool *pgxpool.Pool }

func NewWebhookTokenStore(pool *pgxpool.Pool) *WebhookTokenStore {
	return &WebhookTokenStore{pool: pool}
}

// Issue mints a new token, persisting only its hash.
func (s *WebhookTokenStore) Issue(ctx context.Context, name string, clusterID *uuid.UUID, scopes []string, createdBy uuid.UUID) (string, uuid.UUID, error) {
	plain, err := sessions.RandomToken()
	if err != nil {
		return "", uuid.Nil, err
	}
	hash := sha256.Sum256([]byte(plain))
	id := uuid.New()
	scopeJSON, _ := json.Marshal(scopes)
	const q = `
		INSERT INTO webhook_tokens (id, name, token_hash, cluster_id, scopes, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
	`
	if _, err := s.pool.Exec(ctx, q, id, name, hex.EncodeToString(hash[:]), clusterID, scopeJSON, createdBy); err != nil {
		return "", uuid.Nil, err
	}
	return plain, id, nil
}

// Validate checks the bearer token and returns the (cluster, scopes) pair.
// Returns ErrInvalid if the token is unknown or revoked.
type WebhookContext struct {
	TokenID   uuid.UUID
	ClusterID *uuid.UUID
	Scopes    []string
}

var ErrInvalid = errors.New("invalid webhook token")

func (s *WebhookTokenStore) Validate(ctx context.Context, plaintext string) (*WebhookContext, error) {
	plaintext = strings.TrimPrefix(plaintext, "Bearer ")
	hash := sha256.Sum256([]byte(plaintext))
	const q = `
		SELECT id, cluster_id, scopes FROM webhook_tokens
		WHERE token_hash = $1 AND revoked_at IS NULL
	`
	var (
		id        uuid.UUID
		clusterID *uuid.UUID
		scopeJSON []byte
	)
	if err := s.pool.QueryRow(ctx, q, hex.EncodeToString(hash[:])).Scan(&id, &clusterID, &scopeJSON); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvalid
		}
		return nil, err
	}
	// G15: the last_used_at stamp is a best-effort telemetry write — it must
	// NOT gate authentication. The token has already been matched and is not
	// revoked; a transient failure updating last_used_at (e.g. a lock timeout)
	// previously returned an error here and rejected a perfectly valid CI/CD
	// token. Log and proceed instead.
	if _, err := s.pool.Exec(ctx, `UPDATE webhook_tokens SET last_used_at = now() WHERE id = $1`, id); err != nil {
		slog.Default().Warn("webhook token last_used_at update failed (auth still allowed)", "token_id", id, "err", err)
	}
	wc := &WebhookContext{TokenID: id, ClusterID: clusterID}
	_ = json.Unmarshal(scopeJSON, &wc.Scopes)
	return wc, nil
}

// Revoke disables a token immediately.
func (s *WebhookTokenStore) Revoke(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE webhook_tokens SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrInvalid
	}
	return nil
}
