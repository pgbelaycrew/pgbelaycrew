// SPDX-License-Identifier: AGPL-3.0-or-later
// Package team manages team members and pending invites.
package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var ErrNotFound = errors.New("team entity not found")

// Member is the JSON projection returned to the UI.
type Member struct {
	ID           uuid.UUID  `json:"id"`
	Name         string     `json:"name"`
	Email        string     `json:"email"`
	Role         string     `json:"role"`
	Status       string     `json:"status"`
	AddedAt      time.Time  `json:"addedAt"`
	LastActiveAt *time.Time `json:"lastActiveAt"`
}

// ListMembers returns every active+suspended user with their highest role.
func (s *Store) ListMembers(ctx context.Context) ([]Member, error) {
	const q = `
		SELECT u.id, COALESCE(u.name, ''), u.email, u.status, u.created_at, u.last_login_at,
		       (SELECT r.name FROM user_roles ur JOIN roles r ON r.id = ur.role_id WHERE ur.user_id = u.id ORDER BY CASE r.name WHEN 'admin' THEN 1 WHEN 'operator' THEN 2 ELSE 3 END LIMIT 1)
		FROM users u ORDER BY u.email
	`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		m := Member{}
		var role *string
		if err := rows.Scan(&m.ID, &m.Name, &m.Email, &m.Status, &m.AddedAt, &m.LastActiveAt, &role); err != nil {
			return nil, err
		}
		if role != nil {
			m.Role = *role
		} else {
			m.Role = "viewer"
		}
		out = append(out, m)
	}
	return out, nil
}

// UpdateMember changes a user's primary role and/or status.
func (s *Store) UpdateMember(ctx context.Context, id uuid.UUID, role, status *string) (*Member, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if status != nil {
		if _, err := tx.Exec(ctx, `UPDATE users SET status = $2::team_member_status_kind WHERE id = $1`, id, *status); err != nil {
			return nil, err
		}
	}
	if role != nil {
		if _, err := tx.Exec(ctx, `DELETE FROM user_roles WHERE user_id = $1 AND cluster_id IS NULL`, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_roles (user_id, role_id) SELECT $1, r.id FROM roles r WHERE r.name = $2`,
			id, *role,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	members, _ := s.ListMembers(ctx)
	for _, m := range members {
		if m.ID == id {
			return &m, nil
		}
	}
	return nil, ErrNotFound
}

// RemoveMember soft-removes a user (status=suspended, audit retained).
func (s *Store) RemoveMember(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET status = 'suspended' WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Invite is the JSON projection of a team invite returned to the UI. The
// token hash is never exposed; tokenMasked is intentionally blank for
// listed invites (the plaintext is shown once, only at creation time).
type Invite struct {
	ID          uuid.UUID `json:"id"`
	Email       string    `json:"email"`
	Role        string    `json:"role"`
	Status      string    `json:"status"`
	InvitedBy   string    `json:"invitedBy"`
	InvitedAt   time.Time `json:"invitedAt"`
	ExpiresAt   time.Time `json:"expiresAt"`
	TokenMasked string    `json:"tokenMasked"`
}

// ListInvites returns pending (and recently-resolved) invites, newest
// first, with the inviter's email projected. Backs GET /team/invites,
// which previously did not exist (the client returned a hardcoded []).
func (s *Store) ListInvites(ctx context.Context) ([]Invite, error) {
	const q = `
		SELECT ti.id, ti.email, ti.role::text, ti.status,
		       COALESCE(u.email, ''), ti.invited_at, ti.expires_at
		FROM team_invites ti
		LEFT JOIN users u ON u.id = ti.invited_by
		WHERE ti.status IN ('pending', 'expired')
		   OR ti.invited_at > now() - INTERVAL '7 days'
		ORDER BY ti.invited_at DESC
	`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Invite{}
	for rows.Next() {
		var inv Invite
		if err := rows.Scan(&inv.ID, &inv.Email, &inv.Role, &inv.Status, &inv.InvitedBy, &inv.InvitedAt, &inv.ExpiresAt); err != nil {
			return nil, err
		}
		// Mark invites past their expiry as expired in the projection even
		// if no sweeper has flipped the row yet.
		if inv.Status == "pending" && time.Now().After(inv.ExpiresAt) {
			inv.Status = "expired"
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// Invite creates a pending invite. The token plaintext is shown once.
func (s *Store) Invite(ctx context.Context, email, role string, invitedBy uuid.UUID) (string, *uuid.UUID, error) {
	tok := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	hash := sha256.Sum256([]byte(tok))
	id := uuid.New()
	const q = `
		INSERT INTO team_invites (id, email, role, invited_by, expires_at, token_hash)
		VALUES ($1, $2, $3::team_role_kind, $4, now() + INTERVAL '7 days', $5)
	`
	if _, err := s.pool.Exec(ctx, q, id, strings.ToLower(email), role, invitedBy, hex.EncodeToString(hash[:])); err != nil {
		return "", nil, err
	}
	return tok, &id, nil
}

// RevokeInvite cancels a pending invite.
func (s *Store) RevokeInvite(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE team_invites SET status = 'revoked' WHERE id = $1 AND status = 'pending'`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AcceptInvite consumes an invite token: creates the user (if missing),
// applies the role, marks the invite accepted.
func (s *Store) AcceptInvite(ctx context.Context, plaintext string) (*Member, error) {
	hash := sha256.Sum256([]byte(plaintext))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var (
		id    uuid.UUID
		email string
		role  string
	)
	const sel = `
		SELECT id, email, role FROM team_invites
		WHERE token_hash = $1 AND status = 'pending' AND expires_at > now()
		FOR UPDATE
	`
	if err := tx.QueryRow(ctx, sel, hex.EncodeToString(hash[:])).Scan(&id, &email, &role); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	const upUser = `
		INSERT INTO users (email, name) VALUES ($1, $2)
		ON CONFLICT (email) DO UPDATE SET name = EXCLUDED.name
		RETURNING id
	`
	var uid uuid.UUID
	if err := tx.QueryRow(ctx, upUser, email, email).Scan(&uid); err != nil {
		return nil, err
	}
	const grant = `
		INSERT INTO user_roles (user_id, role_id)
		SELECT $1, r.id FROM roles r WHERE r.name = $2
		ON CONFLICT DO NOTHING
	`
	if _, err := tx.Exec(ctx, grant, uid, role); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE team_invites SET status = 'accepted', accepted_user_id = $2 WHERE id = $1`,
		id, uid,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	members, _ := s.ListMembers(ctx)
	for _, m := range members {
		if m.ID == uid {
			return &m, nil
		}
	}
	return nil, ErrNotFound
}
