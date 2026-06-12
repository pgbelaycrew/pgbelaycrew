// SPDX-License-Identifier: AGPL-3.0-or-later
// Package rbac is the authorization engine. The single function the rest of
// the codebase calls is Authorize(actor, resource, action). Permissions are
// stored in the database (table `roles.permissions`) and loaded once at
// startup; cache is invalidated when roles change.
package rbac

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Action is a domain-level verb (read/create/update/delete/abort/approve/…).
type Action string

// Resource is the kind being acted on (cluster, backup, restore, …).
type Resource string

// Wildcard is allowed on either side ("*").
const Wildcard = "*"

// Permission is one cell in the role permission grid.
type Permission struct {
	Resource Resource `json:"resource"`
	Action   Action   `json:"action"`
}

// Role groups permissions, identified by a stable name.
type Role struct {
	ID          uuid.UUID
	Name        string
	Permissions []Permission
}

// Grant is a per-user role grant, optionally scoped to a cluster.
type Grant struct {
	RoleName  string
	ClusterID *uuid.UUID // nil = global
}

// Actor describes a request initiator.
type Actor struct {
	UserID uuid.UUID
	Email  string
	Grants []Grant
}

// ErrForbidden is returned when authorization fails. Callers translate it
// into a 403 problem+json via apierr.Forbidden.
var ErrForbidden = errors.New("forbidden")

// Engine evaluates Authorize calls in O(grants * permissions). Roles are
// fetched once at construction time; Reload() pulls fresh data.
type Engine struct {
	mu    sync.RWMutex
	roles map[string][]Permission
	pool  *pgxpool.Pool
}

// NewEngine connects to the DB and warms the role cache.
func NewEngine(ctx context.Context, pool *pgxpool.Pool) (*Engine, error) {
	e := &Engine{pool: pool}
	if err := e.Reload(ctx); err != nil {
		return nil, err
	}
	return e, nil
}

// NewStaticEngine builds an Engine from an in-memory role→permissions map
// without a database. Used by tests and by callers that want to evaluate
// authorization against a fixed policy.
func NewStaticEngine(roles map[string][]Permission) *Engine {
	cache := make(map[string][]Permission, len(roles))
	for k, v := range roles {
		cache[k] = v
	}
	return &Engine{roles: cache}
}

// Reload refreshes the role permissions from the database.
func (e *Engine) Reload(ctx context.Context) error {
	const q = `SELECT name, permissions FROM roles`
	rows, err := e.pool.Query(ctx, q)
	if err != nil {
		return fmt.Errorf("load roles: %w", err)
	}
	defer rows.Close()
	cache := make(map[string][]Permission)
	for rows.Next() {
		var name string
		var perms []Permission
		if err := rows.Scan(&name, &perms); err != nil {
			return err
		}
		cache[name] = perms
	}
	e.mu.Lock()
	e.roles = cache
	e.mu.Unlock()
	return nil
}

// HasAnyWritePermission reports whether the actor holds at least one
// permission whose action is anything but a pure read. Used by the
// write-method router gate as a coarse "is this caller allowed to
// mutate at all" check; handlers still enforce per-resource scope.
func (e *Engine) HasAnyWritePermission(actor *Actor) bool {
	if actor == nil {
		return false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, g := range actor.Grants {
		perms, ok := e.roles[g.RoleName]
		if !ok {
			continue
		}
		for _, p := range perms {
			switch p.Action {
			case "read", "list", "get", "":
				continue
			default:
				return true
			}
		}
	}
	return false
}

// Authorize returns nil if the actor may perform action on resource for the
// optionally-scoped cluster. Returns ErrForbidden otherwise.
func (e *Engine) Authorize(actor *Actor, resource Resource, action Action, clusterID *uuid.UUID) error {
	if actor == nil {
		return ErrForbidden
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, g := range actor.Grants {
		if g.ClusterID != nil && clusterID != nil && *g.ClusterID != *clusterID {
			continue
		}
		// A grant scoped to a cluster cannot operate on a global request
		// (clusterID == nil) — reject. Conversely, a global grant covers
		// any cluster.
		if g.ClusterID != nil && clusterID == nil {
			continue
		}
		perms, ok := e.roles[g.RoleName]
		if !ok {
			continue
		}
		for _, p := range perms {
			if matches(p.Resource, string(resource)) && matches(Resource(p.Action), string(action)) {
				return nil
			}
		}
	}
	return ErrForbidden
}

func matches(have Resource, want string) bool {
	if string(have) == Wildcard {
		return true
	}
	return string(have) == want
}
