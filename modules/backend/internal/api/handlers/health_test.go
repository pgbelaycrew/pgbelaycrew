// SPDX-License-Identifier: AGPL-3.0-or-later
package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthz_returns_200(t *testing.T) {
	h := &HealthDeps{}
	rec := httptest.NewRecorder()
	h.Healthz(rec, httptest.NewRequest("GET", "/api/v1/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("body = %+v", body)
	}
}

func TestVersionInfo_serializes_build_metadata(t *testing.T) {
	h := &HealthDeps{VersionTag: "1.0.0", Commit: "abc123", BuildDate: "2026-05-02"}
	rec := httptest.NewRecorder()
	h.VersionInfo(rec, httptest.NewRequest("GET", "/api/v1/version", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["version"] != "1.0.0" || body["commit"] != "abc123" {
		t.Fatalf("body = %+v", body)
	}
}
