// SPDX-License-Identifier: AGPL-3.0-or-later
package oidc

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSplitHostAllowedDevDefaults(t *testing.T) {
	if !splitHostAllowed("http://localhost:5556/dex", "http://dex:5556/dex") {
		t.Fatal("dev Dex default pair should be allowed")
	}
	if splitHostAllowed("https://evil.example", "http://attacker:1234") {
		t.Fatal("arbitrary split-host pair must be rejected")
	}
}

func TestSplitHostAllowedFromEnv(t *testing.T) {
	t.Setenv("PGBC_OIDC_SPLIT_HOST_ALLOWLIST",
		"https://idp.corp=http://idp.internal:8080 , https://b=http://b-int")
	if !splitHostAllowed("https://idp.corp", "http://idp.internal:8080") {
		t.Fatal("env-allowlisted pair should be allowed")
	}
	if !splitHostAllowed("https://b", "http://b-int") {
		t.Fatal("second env-allowlisted pair should be allowed")
	}
	if splitHostAllowed("https://idp.corp", "http://wrong") {
		t.Fatal("mismatched discovery host must be rejected")
	}
}

func TestCompareTransientStateConsumesCookie(t *testing.T) {
	const state = "abc123"
	r := httptest.NewRequest(http.MethodGet, "/cb", nil)
	r.AddCookie(&http.Cookie{Name: "pgbc_oidc_state", Value: state})
	w := httptest.NewRecorder()

	if !CompareTransientState(w, r, state) {
		t.Fatal("matching state should compare true")
	}
	// The response must clear the cookie (MaxAge < 0) regardless of outcome.
	var cleared bool
	for _, c := range w.Result().Cookies() {
		if c.Name == "pgbc_oidc_state" && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("state cookie was not consumed/cleared (F11)")
	}
}

func TestCompareTransientStateMismatchStillClears(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/cb", nil)
	r.AddCookie(&http.Cookie{Name: "pgbc_oidc_state", Value: "real"})
	w := httptest.NewRecorder()

	if CompareTransientState(w, r, "forged") {
		t.Fatal("mismatched state must compare false")
	}
	cleared := false
	for _, c := range w.Result().Cookies() {
		if c.Name == "pgbc_oidc_state" && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("state cookie must be cleared even on mismatch")
	}
}
