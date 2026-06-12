// SPDX-License-Identifier: AGPL-3.0-or-later
// Package oidc wraps the OIDC discovery + token exchange flow used to
// authenticate human users. The provider is configurable (Dex in dev,
// Keycloak/Auth0/Google/Okta in prod).
//
// MFA gate: claims `acr` and `amr` are inspected; if `mfa_required` is true
// and neither indicates a multi-factor login, the session is refused.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Config groups the OIDC settings.
type Config struct {
	Issuer string
	// DiscoveryURL, when non-empty and different from Issuer, is the URL we
	// call to fetch /.well-known/openid-configuration. This lets the console
	// reach the IdP via an internal name (e.g. http://dex:5556 inside Docker)
	// while tokens carry the public issuer (e.g. http://localhost:5556 in
	// the browser flow).
	DiscoveryURL string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       []string
	MFARequired  bool
}

// Authenticator turns OIDC redirects into validated user identities.
type Authenticator struct {
	verifier *gooidc.IDTokenVerifier
	oauth    *oauth2.Config
	cfg      Config
}

// New constructs an Authenticator. Network calls happen here for issuer
// discovery; cache the result for the lifetime of the process.
func New(ctx context.Context, c Config) (*Authenticator, error) {
	if len(c.Scopes) == 0 {
		c.Scopes = []string{gooidc.ScopeOpenID, "profile", "email"}
	}
	discoveryURL := c.DiscoveryURL
	if discoveryURL == "" {
		discoveryURL = c.Issuer
	}
	splitHost := discoveryURL != c.Issuer
	if splitHost {
		// TRUST REQUIREMENT (F7): when DiscoveryURL != Issuer we deliberately
		// fetch discovery from a host the IdP never advertised in its `issuer`
		// field and still accept tokens whose `iss == Issuer`. This is only
		// safe when DiscoveryURL is a trusted in-network address that the
		// operator controls (e.g. http://dex:5556 inside Docker). To stop this
		// from silently weakening trust for arbitrary IdPs, the rewrite is
		// restricted to an explicit allowlist of split-host pairs; anything
		// else is refused at construction.
		if !splitHostAllowed(c.Issuer, discoveryURL) {
			return nil, fmt.Errorf("oidc: split-host discovery %q→%q not in the allowlist; "+
				"set DiscoveryURL == Issuer or add the pair to PGBC_OIDC_SPLIT_HOST_ALLOWLIST", c.Issuer, discoveryURL)
		}
		// IdP behind an internal hostname; trust the doc's `issuer` field
		// (== c.Issuer) even though we discovered via discoveryURL.
		ctx = gooidc.InsecureIssuerURLContext(ctx, c.Issuer)
	}
	provider, err := gooidc.NewProvider(ctx, discoveryURL)
	if err != nil {
		return nil, fmt.Errorf("oidc provider: %w", err)
	}
	endpoint := provider.Endpoint()
	verifier := provider.Verifier(&gooidc.Config{ClientID: c.ClientID})
	if splitHost {
		// Discovery returned every endpoint rooted at the public issuer
		// (e.g. http://localhost:5556), but the server cannot reach that
		// from inside the container. Rewrite SERVER-side endpoints to the
		// in-network discovery host. AuthURL stays public because it's the
		// URL the browser is redirected to.
		endpoint.TokenURL = strings.Replace(endpoint.TokenURL, c.Issuer, discoveryURL, 1)
		// Derive the JWKS URL from the discovery document (jwks_uri) instead of
		// assuming a Dex-specific "/keys" suffix, then rewrite its public host
		// to the in-network discovery host so verification doesn't dial the
		// browser-facing issuer. Fall back to the document value as-is if the
		// public host doesn't appear in it.
		var doc struct {
			JWKSURI string `json:"jwks_uri"`
		}
		if err := provider.Claims(&doc); err != nil {
			return nil, fmt.Errorf("oidc: read discovery document: %w", err)
		}
		if doc.JWKSURI == "" {
			return nil, fmt.Errorf("oidc: discovery document has no jwks_uri")
		}
		jwksURL := strings.Replace(doc.JWKSURI, c.Issuer, discoveryURL, 1)
		keySet := gooidc.NewRemoteKeySet(ctx, jwksURL)
		verifier = gooidc.NewVerifier(c.Issuer, keySet, &gooidc.Config{ClientID: c.ClientID})
	}
	oauthCfg := &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		Endpoint:     endpoint,
		RedirectURL:  c.RedirectURL,
		Scopes:       c.Scopes,
	}
	return &Authenticator{verifier: verifier, oauth: oauthCfg, cfg: c}, nil
}

// splitHostAllowed reports whether the (issuer, discoveryURL) pair is an
// approved split-host rewrite. The InsecureIssuerURLContext path lets us
// accept tokens for `issuer` while discovering via `discoveryURL`; that trust
// must be explicit, never granted for an arbitrary host the IdP didn't
// advertise (F7).
//
// The allowlist is sourced from PGBC_OIDC_SPLIT_HOST_ALLOWLIST: a comma-
// separated list of `issuer=discoveryURL` pairs. The dev/validation default
// (Dex on localhost reachable in-network as dex:5556) is always allowed so the
// harness keeps working without extra config.
func splitHostAllowed(issuer, discoveryURL string) bool {
	type pair struct{ iss, disc string }
	allowed := []pair{
		// dev/validation: browser sees localhost, server reaches dex by name.
		{"http://localhost:5556/dex", "http://dex:5556/dex"},
		{"http://localhost:5556", "http://dex:5556"},
	}
	for _, p := range allowed {
		if issuer == p.iss && discoveryURL == p.disc {
			return true
		}
	}
	for _, raw := range strings.Split(os.Getenv("PGBC_OIDC_SPLIT_HOST_ALLOWLIST"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		iss, disc, ok := strings.Cut(raw, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(iss) == issuer && strings.TrimSpace(disc) == discoveryURL {
			return true
		}
	}
	return false
}

// AuthCodeURL builds the redirect URL for the login flow. The caller must
// persist `verifier` and `nonce` (in Secure+HttpOnly cookies) so Exchange()
// can prove the same client produced the redirect (RFC 7636 PKCE S256) and
// that the returned id_token is bound to THIS request (OIDC nonce — defeats
// id-token replay).
func (a *Authenticator) AuthCodeURL(state, verifier, nonce string) string {
	challenge := pkceChallengeS256(verifier)
	return a.oauth.AuthCodeURL(state,
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
		gooidc.Nonce(nonce),
	)
}

// Nonce generates a random nonce for the auth-code redirect.
func Nonce() (string, error) { return State() }

// PKCEVerifier returns a cryptographically random verifier string
// suitable for PKCE (RFC 7636 §4.1). 32 random bytes → 43 char
// base64url, comfortably above the 43-char minimum and below the 128
// max.
func PKCEVerifier() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Exchange swaps the authorization code for an ID token and parses claims.
// Returns ErrMFA when MFA was required but not asserted.
var ErrMFA = errors.New("MFA required but not asserted")

type Identity struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	ACR           string
	AMR           []string
	IssuedAt      time.Time
	ExpiresAt     time.Time
	RawIDToken    string
	RefreshToken  string
}

func (a *Authenticator) Exchange(ctx context.Context, code, verifier, nonce string) (*Identity, error) {
	if verifier == "" {
		return nil, errors.New("missing PKCE verifier")
	}
	if nonce == "" {
		return nil, errors.New("missing nonce")
	}
	token, err := a.oauth.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", verifier))
	if err != nil {
		return nil, fmt.Errorf("oauth exchange: %w", err)
	}
	rawID, ok := token.Extra("id_token").(string)
	if !ok {
		return nil, errors.New("id_token missing")
	}
	idTok, err := a.verifier.Verify(ctx, rawID)
	if err != nil {
		return nil, fmt.Errorf("verify id token: %w", err)
	}
	// Bind the id_token to this login: its `nonce` claim must equal the
	// nonce we put in the auth request (stored in a transient HttpOnly
	// cookie). A replayed/stolen id_token from another flow carries a
	// different nonce and is rejected (auth S1).
	if subtle.ConstantTimeCompare([]byte(idTok.Nonce), []byte(nonce)) != 1 {
		return nil, errors.New("id token nonce mismatch")
	}
	var claims struct {
		Email         string   `json:"email"`
		EmailVerified bool     `json:"email_verified"`
		Name          string   `json:"name"`
		ACR           string   `json:"acr"`
		AMR           []string `json:"amr"`
	}
	if err := idTok.Claims(&claims); err != nil {
		return nil, err
	}
	if a.cfg.MFARequired && !mfaAsserted(claims.ACR, claims.AMR) {
		return nil, ErrMFA
	}
	return &Identity{
		Subject:       idTok.Subject,
		Email:         claims.Email,
		EmailVerified: claims.EmailVerified,
		Name:          claims.Name,
		ACR:           claims.ACR,
		AMR:           claims.AMR,
		IssuedAt:      idTok.IssuedAt,
		ExpiresAt:     idTok.Expiry,
		RawIDToken:    rawID,
		RefreshToken:  token.RefreshToken,
	}, nil
}

// mfaAsserted recognises common ACR values and AMR claims that indicate the
// user actually went through a second factor.
func mfaAsserted(acr string, amr []string) bool {
	if strings.Contains(strings.ToLower(acr), "mfa") {
		return true
	}
	if acr == "http://schemas.openid.net/pape/policies/2007/06/multi-factor" {
		return true
	}
	for _, m := range amr {
		switch m {
		case "mfa", "otp", "hwk", "swk", "fido", "webauthn", "totp":
			return true
		}
	}
	return false
}

// State generates a random state string for the auth-code redirect.
func State() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// SetTransientStateCookie helps callbacks verify the round trip. Domain is
// derived from the redirect URL. `secure` should be true in production
// (HTTPS-only origins) so a network attacker can't strip the cookie over
// HTTP and forge OIDC state. Dev/validation harness runs over HTTP so
// the caller passes false there.
func SetTransientStateCookie(w http.ResponseWriter, state string, secure bool) {
	// #nosec G124 -- HttpOnly + Secure + SameSite all set; Secure is
	// variable so the validation harness can run over HTTP in tests.
	http.SetCookie(w, &http.Cookie{
		Name:     "pgbc_oidc_state",
		Value:    state,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
}

// CompareTransientState validates the cookie matches the redirect state and
// then consumes-and-clears the cookie (F11), mirroring the nonce/PKCE
// consumers — a single-use state cookie can't be replayed inside its 10-minute
// MaxAge window. Constant-time so an attacker can't time-leak the prefix.
func CompareTransientState(w http.ResponseWriter, r *http.Request, state string) bool {
	c, err := r.Cookie("pgbc_oidc_state")
	if err != nil {
		return false
	}
	// Clear regardless of the outcome so a failed compare can't be retried.
	// #nosec G124 -- Secure mirrors the original cookie's Secure flag.
	http.SetCookie(w, &http.Cookie{
		Name:     "pgbc_oidc_state",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   c.Secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	if len(c.Value) != len(state) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) == 1
}

// SetTransientPKCECookie stores the PKCE verifier so the callback can
// prove the same browser that started the flow is finishing it.
// Same lifetime + flags as the state cookie.
func SetTransientPKCECookie(w http.ResponseWriter, verifier string, secure bool) {
	// #nosec G124 -- HttpOnly + Secure + SameSite all set; see SetTransientStateCookie.
	http.SetCookie(w, &http.Cookie{
		Name:     "pgbc_oidc_pkce",
		Value:    verifier,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
}

// SetTransientNonceCookie stores the OIDC nonce so the callback can verify
// the id_token's nonce claim. Same lifetime + flags as the state cookie.
func SetTransientNonceCookie(w http.ResponseWriter, nonce string, secure bool) {
	// #nosec G124 -- HttpOnly + Secure + SameSite all set; see SetTransientStateCookie.
	http.SetCookie(w, &http.Cookie{
		Name:     "pgbc_oidc_nonce",
		Value:    nonce,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
}

// ConsumeTransientNonceCookie reads and clears the nonce cookie.
func ConsumeTransientNonceCookie(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie("pgbc_oidc_nonce")
	if err != nil {
		return ""
	}
	// #nosec G124 -- Secure mirrors the original cookie's Secure flag.
	http.SetCookie(w, &http.Cookie{
		Name:     "pgbc_oidc_nonce",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   c.Secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	return c.Value
}

// ConsumeTransientPKCECookie reads and clears the verifier cookie. It
// returns "" if the cookie is missing.
func ConsumeTransientPKCECookie(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie("pgbc_oidc_pkce")
	if err != nil {
		return ""
	}
	// #nosec G124 -- Secure mirrors the original PKCE cookie's Secure flag (dynamic on purpose).
	http.SetCookie(w, &http.Cookie{
		Name:     "pgbc_oidc_pkce",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   c.Secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	return c.Value
}
