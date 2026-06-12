// SPDX-License-Identifier: AGPL-3.0-or-later
// Package auth wires the OIDC handshake handlers and /auth/me.
package auth

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	pgbcauth "github.com/pgbelaycrew/console/internal/auth"
	pgbcoidc "github.com/pgbelaycrew/console/internal/auth/oidc"
	"github.com/pgbelaycrew/console/internal/auth/sessions"
)

// Deps groups dependencies for the auth handlers.
type Deps struct {
	OIDC        *pgbcoidc.Authenticator
	Sessions    *sessions.Manager
	UserStore   *pgbcauth.UserStore
	Audit       *audit.Logger
	Pool        *pgxpool.Pool
	UIBaseURL   string
	OIDCEnabled bool
	// SecureCookies mirrors sessions.Manager's `secure`: true when the
	// console is served over HTTPS in production, false in dev where
	// the validation harness uses plain HTTP. Threaded into the OIDC
	// state cookie so it doesn't get sent over HTTP in prod.
	SecureCookies bool
}

// Login starts the OIDC redirect flow.
func (d *Deps) Login(w http.ResponseWriter, r *http.Request) {
	if !d.OIDCEnabled {
		apierr.Write(w, apierr.ServiceUnavailable("OIDC not configured"))
		return
	}
	state, err := pgbcoidc.State()
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("could not derive state"))
		return
	}
	verifier, err := pgbcoidc.PKCEVerifier()
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("could not derive pkce verifier"))
		return
	}
	nonce, err := pgbcoidc.Nonce()
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("could not derive nonce"))
		return
	}
	pgbcoidc.SetTransientStateCookie(w, state, d.SecureCookies)
	pgbcoidc.SetTransientPKCECookie(w, verifier, d.SecureCookies)
	pgbcoidc.SetTransientNonceCookie(w, nonce, d.SecureCookies)
	http.Redirect(w, r, d.OIDC.AuthCodeURL(state, verifier, nonce), http.StatusFound)
}

// Callback consumes the auth code, validates the state, exchanges with the
// IDP, upserts the user, and issues a session cookie.
func (d *Deps) Callback(w http.ResponseWriter, r *http.Request) {
	if !d.OIDCEnabled {
		apierr.Write(w, apierr.ServiceUnavailable("OIDC not configured"))
		return
	}
	q := r.URL.Query()
	code := q.Get("code")
	state := q.Get("state")
	if code == "" || state == "" {
		apierr.Write(w, apierr.BadRequest("missing code or state"))
		return
	}
	if !pgbcoidc.CompareTransientState(w, r, state) {
		apierr.Write(w, apierr.Unauthorized("state mismatch"))
		return
	}
	verifier := pgbcoidc.ConsumeTransientPKCECookie(w, r)
	if verifier == "" {
		apierr.Write(w, apierr.Unauthorized("missing pkce verifier cookie"))
		return
	}
	nonce := pgbcoidc.ConsumeTransientNonceCookie(w, r)
	if nonce == "" {
		apierr.Write(w, apierr.Unauthorized("missing nonce cookie"))
		return
	}
	identity, err := d.OIDC.Exchange(r.Context(), code, verifier, nonce)
	if err != nil {
		if errors.Is(err, pgbcoidc.ErrMFA) {
			apierr.Write(w, apierr.Forbidden("multi-factor authentication required"))
			return
		}
		apierr.Write(w, apierr.Unauthorized(err.Error()))
		return
	}
	// Reject accounts whose email the IdP has not verified (auth S3). Gated
	// on SecureCookies (the production-TLS signal) so the dev/validation
	// harness — whose Dex local connector may not emit email_verified — keeps
	// working; real IdPs set the claim.
	if d.SecureCookies && !identity.EmailVerified {
		apierr.Write(w, apierr.Forbidden("email address is not verified by the identity provider"))
		return
	}
	user, err := d.UserStore.UpsertFromOIDC(r.Context(), identity.Subject, identity.Email, identity.Name, identity.EmailVerified)
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("user upsert failed"))
		return
	}
	cookie, err := d.Sessions.Issue(r.Context(), user.ID, identity.RefreshToken, r.UserAgent(), clientIP(r))
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("session creation failed"))
		return
	}
	http.SetCookie(w, cookie)
	uid := user.ID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: user.Email, ActorUserID: &uid,
		Action: "login", ResourceType: "session", Status: "success",
		Details: map[string]any{"acr": identity.ACR, "amr": identity.AMR},
	})
	target := d.UIBaseURL
	if target == "" {
		target = "/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// Logout revokes the current session.
func (d *Deps) Logout(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if err := d.Sessions.Revoke(r.Context(), r); err != nil {
		apierr.Write(w, apierr.InternalServerError("logout failed"))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "logout", ResourceType: "session", Status: "success",
	})
	http.SetCookie(w, &http.Cookie{Name: sessions.CookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	w.WriteHeader(http.StatusNoContent)
}

// Me returns the current actor's identity, role, and scopes.
func (d *Deps) Me(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	role := pgbcauth.HighestRole(actor.Grants)
	scopes := []string{}
	for _, g := range actor.Grants {
		if g.ClusterID == nil {
			scopes = append(scopes, "cluster:*:"+g.RoleName)
		} else {
			scopes = append(scopes, "cluster:"+g.ClusterID.String()+":"+g.RoleName)
		}
	}
	body := map[string]any{
		"email":  actor.Email,
		"role":   role,
		"scopes": scopes,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		for i := 0; i < len(v); i++ {
			if v[i] == ',' {
				return strings.TrimSpace(v[:i])
			}
		}
		return strings.TrimSpace(v)
	}
	// r.RemoteAddr is `host:port`; the sessions row stores host only (inet).
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
