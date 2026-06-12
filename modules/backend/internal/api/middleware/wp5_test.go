// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/auth/rbac"
)

// ---- E8: route classification table ----

func TestRouteClassification_ExactNotPrefix(t *testing.T) {
	// Path-confusion guard: a suffix on a public exact route must NOT be
	// classified as public.
	if isPublic("/api/v1/auth/loginXXX") {
		t.Error("isPublic must use exact match; /auth/loginXXX leaked through")
	}
	if !isPublic("/api/v1/auth/login") {
		t.Error("/auth/login must be public")
	}
	if !isPublic("/pki/crl.pem") {
		t.Error("/pki/ prefix must remain public")
	}
	if !isAuthBruteForceSurface("/api/v1/auth/callback") {
		t.Error("callback must be a brute-force surface")
	}
	if isAuthBruteForceSurface("/api/v1/auth/callbackEVIL") {
		t.Error("brute-force surface must be exact, not prefix")
	}
	if !isSealAllowed("/api/v1/seal/unseal") {
		t.Error("/api/v1/seal/ must be seal-allowed")
	}
	if isSealAllowed("/api/v1/clusters") {
		t.Error("/api/v1/clusters must NOT be seal-allowed")
	}
}

// ---- E6/E11: XFF parsing takes IP at fixed depth from the right ----

func newXFFReq(remote, xff string) *http.Request {
	r := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

func TestClientIP_XFFFromRight(t *testing.T) {
	_, trusted, _ := net.ParseCIDR("10.0.0.0/8")
	nets := []*net.IPNet{trusted}

	// One trusted proxy hop: real client is the rightmost non-trusted entry.
	// Attacker prepends a forged leftmost IP — it must be ignored.
	got := clientIP(newXFFReq("10.0.0.1:9000", "6.6.6.6, 203.0.113.7, 10.0.0.1"), nets)
	if got != "203.0.113.7" {
		t.Errorf("expected client 203.0.113.7 (depth-from-right), got %q", got)
	}

	// Spoof attempt: attacker rotates the leftmost IP every request. The
	// selected client IP must stay stable (the real one).
	got2 := clientIP(newXFFReq("10.0.0.1:9000", "9.9.9.9, 203.0.113.7, 10.0.0.1"), nets)
	if got2 != got {
		t.Errorf("XFF spoof rotated the bucket key: %q vs %q", got, got2)
	}

	// Untrusted immediate peer: XFF ignored entirely.
	if got := clientIP(newXFFReq("203.0.113.50:1", "1.2.3.4"), nets); got != "203.0.113.50" {
		t.Errorf("untrusted peer must ignore XFF, got %q", got)
	}
}

// ---- E1: CSRF Origin/Referer allow-list ----

func csrfHandler(t *testing.T, ui string) http.Handler {
	t.Helper()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return CSRF([]string{ui})(next)
}

func TestCSRF_BlocksCrossOrigin(t *testing.T) {
	h := csrfHandler(t, "https://ui.example.com")

	// Cross-origin POST → blocked.
	bad := httptest.NewRequest("POST", "https://console.example.com/api/v1/clusters", nil)
	bad.Host = "console.example.com"
	bad.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, bad)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST expected 403, got %d", rec.Code)
	}

	// Same-origin POST → allowed.
	ok := httptest.NewRequest("POST", "https://console.example.com/api/v1/clusters", nil)
	ok.Host = "console.example.com"
	ok.Header.Set("Origin", "https://console.example.com")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, ok)
	if rec2.Code != http.StatusOK {
		t.Errorf("same-origin POST expected 200, got %d", rec2.Code)
	}

	// Configured UI origin → allowed.
	uiReq := httptest.NewRequest("POST", "https://console.example.com/api/v1/clusters", nil)
	uiReq.Host = "console.example.com"
	uiReq.Header.Set("Origin", "https://ui.example.com")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, uiReq)
	if rec3.Code != http.StatusOK {
		t.Errorf("UI-origin POST expected 200, got %d", rec3.Code)
	}

	// GET is exempt regardless of origin.
	get := httptest.NewRequest("GET", "https://console.example.com/api/v1/clusters", nil)
	get.Header.Set("Origin", "https://evil.example.com")
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, get)
	if rec4.Code != http.StatusOK {
		t.Errorf("GET expected 200, got %d", rec4.Code)
	}

	// Token-authed enrollment path is exempt (no session cookie).
	enroll := httptest.NewRequest("POST", "https://console.example.com/api/v1/agents/enroll", nil)
	enroll.Header.Set("Origin", "https://evil.example.com")
	rec5 := httptest.NewRecorder()
	h.ServeHTTP(rec5, enroll)
	if rec5.Code != http.StatusOK {
		t.Errorf("enroll path expected exempt 200, got %d", rec5.Code)
	}
}

// ---- E2: CORS allow-list, never reflect arbitrary origin ----

func TestCORS_AllowlistOnly(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := CORS([]string{"https://ui.example.com"})(next)

	// Allowed origin: reflected with credentials.
	req := httptest.NewRequest("GET", "/api/v1/clusters", nil)
	req.Header.Set("Origin", "https://ui.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://ui.example.com" {
		t.Error("allowed origin not reflected")
	}
	if rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Error("credentials flag missing for allowed origin")
	}

	// Disallowed origin: NEVER reflected, no credentials.
	bad := httptest.NewRequest("GET", "/api/v1/clusters", nil)
	bad.Header.Set("Origin", "https://evil.example.com")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, bad)
	if rec2.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("arbitrary origin must never be reflected")
	}

	// Preflight from allowed origin → 204.
	pre := httptest.NewRequest("OPTIONS", "/api/v1/clusters", nil)
	pre.Header.Set("Origin", "https://ui.example.com")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, pre)
	if rec3.Code != http.StatusNoContent {
		t.Errorf("preflight expected 204, got %d", rec3.Code)
	}
}

// ---- E7: fail-closed when RBAC is nil ----

func TestWriteGate_FailsClosedNilRBAC(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := WriteGate(AuthDeps{RBAC: nil})(next)
	actor := &rbac.Actor{UserID: uuid.New(), Email: "x@y.z"}
	req := httptest.NewRequest("POST", "/api/v1/clusters", nil)
	req = req.WithContext(withActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Error("WriteGate must fail closed (non-200) when RBAC is nil")
	}
}

func TestRequireClusterAuthz_FailsClosedNilRBAC(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := RequireClusterAuthz(AuthDeps{RBAC: nil})(next)
	req := httptest.NewRequest("GET", "/api/v1/clusters/"+uuid.NewString(), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Error("RequireClusterAuthz must fail closed (non-200) when RBAC is nil")
	}
}
