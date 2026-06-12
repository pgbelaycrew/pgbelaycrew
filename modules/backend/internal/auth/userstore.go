// SPDX-License-Identifier: AGPL-3.0-or-later
// Package auth aggregates the user-store helpers shared by the auth handlers.
package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

// UserStore is the auth-package facade over the `users` and `user_roles`
// tables. The handlers package depends on this rather than on raw SQL.
type UserStore struct {
	pool *pgxpool.Pool
}

func NewUserStore(pool *pgxpool.Pool) *UserStore { return &UserStore{pool: pool} }

// User mirrors the row in `users`.
type User struct {
	ID          uuid.UUID
	Email       string
	OIDCSubject string
	Name        string
	Status      string
	CreatedAt   string
	LastLoginAt *string
}

// UpsertFromOIDC inserts or updates a user identified by their OIDC subject.
// The first user ever (no rows in users) is granted the `admin` global role
// to bootstrap the system; subsequent users receive `viewer` by default.
//
// emailVerified is the IdP's email_verified claim. It gates the bootstrap-admin
// grant only: an unverified email can still log in as a viewer, but is NEVER
// auto-promoted to global admin (F1 — bootstrap account takeover via a
// self-asserted email on a fresh install).
func (s *UserStore) UpsertFromOIDC(ctx context.Context, sub, email, name string, emailVerified bool) (*User, error) {
	if sub == "" || email == "" {
		return nil, errors.New("subject and email required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	const upsert = `
		INSERT INTO users (oidc_subject, email, name, last_login_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (oidc_subject) DO UPDATE
			SET email = EXCLUDED.email,
			    name = EXCLUDED.name,
			    last_login_at = now()
		RETURNING id, email, COALESCE(oidc_subject, ''), COALESCE(name, ''), status
	`
	u := &User{}
	if err := tx.QueryRow(ctx, upsert, sub, strings.ToLower(email), name).Scan(
		&u.ID, &u.Email, &u.OIDCSubject, &u.Name, &u.Status,
	); err != nil {
		return nil, fmt.Errorf("upsert user: %w", err)
	}

	// Bootstrap: grant admin to the very first user — but FAIL CLOSED (F1):
	//   1. PGBC_BOOTSTRAP_ADMIN_EMAIL must be set, and the user's email must
	//      match it. An unset env no longer grants first-user admin, so an
	//      attacker who reaches a freshly-installed, internet-reachable console
	//      first cannot become global admin by racing to log in.
	//   2. The IdP must have verified the email. A self-asserted (unverified)
	//      address can never be auto-promoted, even if it matches the env.
	// A first user who does not satisfy both stays a viewer; the operator must
	// log in with the configured, verified email to obtain admin.
	var userCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil {
		return nil, err
	}
	role := "viewer"
	if userCount == 1 {
		bootstrap := strings.ToLower(strings.TrimSpace(os.Getenv("PGBC_BOOTSTRAP_ADMIN_EMAIL")))
		if bootstrap != "" && bootstrap == strings.ToLower(email) && emailVerified {
			role = "admin"
		}
	}
	const grant = `
		INSERT INTO user_roles (user_id, role_id, cluster_id)
		SELECT $1, r.id, NULL FROM roles r WHERE r.name = $2
		ON CONFLICT DO NOTHING
	`
	if _, err := tx.Exec(ctx, grant, u.ID, role); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return u, nil
}

// LoadActor fetches the user + every role grant for use by the RBAC engine.
func (s *UserStore) LoadActor(ctx context.Context, userID uuid.UUID) (*rbac.Actor, error) {
	const q = `
		SELECT r.name, ur.cluster_id
		FROM user_roles ur
		JOIN roles r ON r.id = ur.role_id
		WHERE ur.user_id = $1
	`
	rows, err := s.pool.Query(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := []rbac.Grant{}
	for rows.Next() {
		var role string
		var clusterID *uuid.UUID
		if err := rows.Scan(&role, &clusterID); err != nil {
			return nil, err
		}
		grants = append(grants, rbac.Grant{RoleName: role, ClusterID: clusterID})
	}
	const sel = `SELECT email FROM users WHERE id = $1`
	var email string
	if err := s.pool.QueryRow(ctx, sel, userID).Scan(&email); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.New("user not found")
		}
		return nil, err
	}
	return &rbac.Actor{UserID: userID, Email: email, Grants: grants}, nil
}

// HighestRole returns the most privileged role label for the actor: admin >
// operator > viewer. Used by /auth/me.
func HighestRole(grants []rbac.Grant) string {
	rank := map[string]int{"viewer": 1, "operator": 2, "admin": 3}
	best := "viewer"
	for _, g := range grants {
		if rank[g.RoleName] > rank[best] {
			best = g.RoleName
		}
	}
	return best
}
