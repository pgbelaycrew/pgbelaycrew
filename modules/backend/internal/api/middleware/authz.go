// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

// errResourceNotFound is returned by a ClusterResolver when the resource
// row does not exist. It is translated into a 404 so callers cannot probe
// for the existence of resources in other clusters via a 403/404 oracle.
var errResourceNotFound = errors.New("resource not found")

// ClusterResolver loads the owning cluster id of a resource by its primary key.
// Used by the authorization middleware for {id}-only routes (e.g.
// /restores/{id}) where the cluster is not present in the URL path.
type ClusterResolver func(ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) (*uuid.UUID, error)

// resolverByTable returns a ClusterResolver that selects cluster_id from the
// given table by primary key. The table name is a compile-time constant in
// this package (never user input), so the string concatenation is safe.
//
// cluster_id is scanned as nullable: a row whose cluster_id is NULL (e.g. a
// fleet-wide webhook destination) resolves to (nil, nil), which the gate
// treats as "no cluster scope — the handler authorizes." A missing row
// returns errResourceNotFound (→ 404, never a 403 existence oracle).
func resolverByTable(table string) ClusterResolver {
	q := "SELECT cluster_id FROM " + table + " WHERE id = $1"
	return func(ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) (*uuid.UUID, error) {
		var cid *uuid.UUID
		if err := pool.QueryRow(ctx, q, id).Scan(&cid); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, errResourceNotFound
			}
			return nil, err
		}
		return cid, nil
	}
}

// resourceResolvers maps the leading path segment of {id}-only resource routes
// (/api/v1/<head>/<uuid>/...) to the resolver that loads their owning cluster.
//
// E3 — coverage of {id}-scoped resources:
//   - restores/backups/verifications/restore-points/agents: cluster-scoped,
//     resolved by their cluster_id column.
//   - webhook-destinations: cluster_id is NULLable; cluster-scoped rows are
//     bound here, fleet-wide rows (NULL) fall through to the handler.
//
// The following {id}-scoped resources have NO cluster_id column and are
// therefore GLOBAL — they cannot be bound to a cluster here and are instead
// gated at the handler level:
//   - storage-backends   → handlers' requireStorageAdmin (D3)
//   - config-profiles    → global config templates (admin-managed)
//   - compliance/controls/{id} → TEXT id, framework-global; handler RBAC (D2)
var resourceResolvers = map[string]ClusterResolver{
	"restores":             resolverByTable("restore_runs"),
	"backups":              resolverByTable("backup_runs"),
	"verifications":        resolverByTable("verification_runs"),
	"restore-points":       resolverByTable("restore_points"),
	"agents":               resolverByTable("agents"),
	"webhook-destinations": resolverByTable("webhook_destinations"),
}

// actionForMethod maps an HTTP method to the coarse cluster-membership action.
// Read methods require "read" on the cluster; mutating methods require
// "update". Fine-grained resource actions (who may create a backup vs abort a
// restore) remain enforced by WriteGate + the role grid; this gate's job is to
// bind the request to the *owning cluster* so a cluster-A actor cannot touch
// cluster-B resources.
func actionForMethod(method string) rbac.Action {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return "read"
	default:
		return "update"
	}
}

// RequireClusterAuthz enforces mandatory per-resource authorization on every
// cluster-scoped route. It resolves the owning cluster either from the
// /clusters/{id}/... path or, for {id}-only resource routes
// (/restores/{id}, /backups/{id}, /verifications/{id}, /restore-points/{id},
// /agents/{id}/...), by loading the resource and reading its cluster_id, then
// calls rbac.Authorize(actor, "cluster", action, &clusterID). Routes with no
// resolvable cluster fall through to their handler (global resources
// self-authorize; self-service auth/seal routes need no cluster scope).
//
// The resolution parses r.URL.Path directly rather than chi's RoutePattern
// because, for middleware registered with Use at the mux level, chi has not
// yet matched the route (and thus RoutePattern/URLParam are empty) when the
// middleware runs.
//
// This is the load-bearing fix for the systemic cross-cluster IDOR: a grant
// scoped to cluster A no longer satisfies a request that targets cluster B.
func RequireClusterAuthz(d AuthDeps) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Fail CLOSED (E7): a nil RBAC engine means the IDOR defense is
			// unconfigured. Refuse rather than silently waving every request
			// through to the handlers.
			if d.RBAC == nil {
				apierr.Write(w, apierr.InternalServerError("authorization engine unavailable"))
				return
			}
			clusterID, resolved, prob := resolveClusterScope(r, d.Pool)
			if prob != nil {
				apierr.Write(w, prob)
				return
			}
			if !resolved {
				next.ServeHTTP(w, r)
				return
			}
			actor := ActorFromContext(r.Context())
			if actor == nil {
				apierr.Write(w, apierr.Unauthorized("authentication required"))
				return
			}
			action := actionForMethod(r.Method)
			if err := d.RBAC.Authorize(actor, "cluster", action, clusterID); err != nil {
				// E4: the resource exists (we just resolved its cluster) but
				// the actor lacks access to that cluster. Return 404, not
				// 403, so a cluster-A actor cannot use the status code to
				// distinguish "exists in cluster B" from "does not exist".
				apierr.Write(w, apierr.NotFound("resource not found"))
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxClusterScope, *clusterID)))
		})
	}
}

// resolveClusterScope returns the owning cluster id for the request, whether a
// cluster scope was resolved at all, and a problem if resolution failed.
func resolveClusterScope(r *http.Request, pool *pgxpool.Pool) (*uuid.UUID, bool, *apierr.Problem) {
	const base = "/api/v1/"
	rest := strings.TrimPrefix(r.URL.Path, base)
	if rest == r.URL.Path { // not under /api/v1/
		return nil, false, nil
	}
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) < 2 {
		return nil, false, nil // e.g. /clusters (list/create) — handler authorizes
	}
	head, idStr := segs[0], segs[1]

	if head == "clusters" {
		cid, err := uuid.Parse(idStr)
		if err != nil {
			return nil, false, apierr.BadRequest("invalid cluster id")
		}
		return &cid, true, nil
	}

	resolver, ok := resourceResolvers[head]
	if !ok {
		return nil, false, nil // global resource — handler authorizes
	}
	rid, err := uuid.Parse(idStr)
	if err != nil {
		// Non-UUID second segment, e.g. /agents/enroll. Not a resource
		// instance route — leave to the handler.
		return nil, false, nil //nolint:nilerr // parse failure means "not a resource route", not an error
	}
	cid, err := resolver(r.Context(), pool, rid)
	if err != nil {
		if errors.Is(err, errResourceNotFound) {
			return nil, false, apierr.NotFound("resource not found")
		}
		return nil, false, apierr.InternalServerError("authorization lookup failed")
	}
	if cid == nil {
		// Row exists but is not cluster-scoped (e.g. a fleet-wide webhook
		// destination with NULL cluster_id). No cluster binding to enforce
		// here — the handler performs its own (admin) authorization.
		return nil, false, nil
	}
	return cid, true, nil
}

const ctxClusterScope ctxKey = iota + 100

// ClusterScopeFromContext returns the cluster id the authz middleware bound
// the request to, if any. Handlers use it to avoid re-parsing the path param.
func ClusterScopeFromContext(ctx context.Context) (uuid.UUID, bool) {
	if v, ok := ctx.Value(ctxClusterScope).(uuid.UUID); ok {
		return v, true
	}
	return uuid.Nil, false
}

// ParseUUIDParam parses a chi URL param as a UUID, writing a 400 problem and
// returning ok=false on failure. Consolidates the ~30 hand-rolled
// uuid.Parse(chi.URLParam(...)) call sites (WP11/DUP2).
func ParseUUIDParam(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid "+name))
		return uuid.Nil, false
	}
	return id, true
}
