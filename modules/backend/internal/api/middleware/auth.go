// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	"github.com/pgbelaycrew/console/internal/auth"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	"github.com/pgbelaycrew/console/internal/auth/sessions"
	"github.com/pgbelaycrew/console/internal/observability"
)

type ctxKey int

const ctxActor ctxKey = iota

// AuthDeps groups the dependencies the auth middleware needs.
type AuthDeps struct {
	Sessions  *sessions.Manager
	UserStore *auth.UserStore
	RBAC      *rbac.Engine
	Pool      *pgxpool.Pool
}

// Authenticate enforces a valid session on every request that is not in the
// public allow-list (auth/health/readiness/version/PKI CRL).
func Authenticate(d AuthDeps) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isPublic(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			userID, refreshed, err := d.Sessions.Validate(r.Context(), r)
			if err != nil {
				apierr.Write(w, apierr.Unauthorized("session invalid or expired"))
				return
			}
			// Sliding session re-issue (auth S2): set the extended cookie
			// before the handler writes the response.
			if refreshed != nil {
				http.SetCookie(w, refreshed)
			}
			actor, err := d.UserStore.LoadActor(r.Context(), userID)
			if err != nil {
				apierr.Write(w, apierr.Unauthorized("actor not found"))
				return
			}
			ctx := withActor(r.Context(), actor)
			ctx = observability.WithActor(ctx, actor.Email)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func withActor(ctx context.Context, a *rbac.Actor) context.Context {
	return context.WithValue(ctx, ctxActor, a)
}

// ActorFromContext returns the authenticated actor or nil.
func ActorFromContext(ctx context.Context) *rbac.Actor {
	if a, ok := ctx.Value(ctxActor).(*rbac.Actor); ok {
		return a
	}
	return nil
}

// RequireActor is a small helper handlers use to fail fast.
func RequireActor(ctx context.Context) (*rbac.Actor, *apierr.Problem) {
	a := ActorFromContext(ctx)
	if a == nil {
		return nil, apierr.Unauthorized("authentication required")
	}
	return a, nil
}

// MustAuthorize wraps the RBAC engine with apierr translation.
func MustAuthorize(d AuthDeps, ctx context.Context, resource rbac.Resource, action rbac.Action, clusterID *uuid.UUID) *apierr.Problem {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return apierr.Unauthorized("authentication required")
	}
	if err := d.RBAC.Authorize(actor, resource, action, clusterID); err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			return apierr.Forbidden("insufficient permissions")
		}
		return apierr.InternalServerError(err.Error())
	}
	return nil
}

// WriteGate denies POST/PUT/PATCH/DELETE/UPLOAD requests from actors
// that hold no write permission anywhere in their grants. This is a
// coarse defence-in-depth — handlers still enforce per-resource RBAC —
// so a `viewer` who tries to call a mutating endpoint hits a 403 even
// if a future handler forgets its own check.
//
// GET/HEAD/OPTIONS pass through; some legitimate POST endpoints exist
// for read-only operations (e.g. `compliance/evaluate`), so the
// allow-list below skips paths that are intentionally write-shaped but
// permission-wise read-side.
func WriteGate(d AuthDeps) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			default:
				next.ServeHTTP(w, r)
				return
			}
			if isPublic(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			actor := ActorFromContext(r.Context())
			if actor == nil {
				apierr.Write(w, apierr.Unauthorized("authentication required"))
				return
			}
			// Fail CLOSED (E7): a nil RBAC engine means the write/IDOR
			// defenses are unconfigured. Previously this no-opped, silently
			// disabling the gate on a misconfig. Refuse the mutation instead.
			if d.RBAC == nil {
				apierr.Write(w, apierr.InternalServerError("authorization engine unavailable"))
				return
			}
			if !d.RBAC.HasAnyWritePermission(actor) {
				apierr.Write(w, apierr.Forbidden("insufficient permissions"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
