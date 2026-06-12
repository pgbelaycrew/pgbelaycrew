// SPDX-License-Identifier: AGPL-3.0-or-later
package api

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestCursorRoundTrip(t *testing.T) {
	now := time.Date(2026, 5, 2, 12, 30, 0, 0, time.UTC)
	original := Cursor{CreatedAt: now, ID: "00000000-0000-0000-0000-000000000001"}
	encoded := original.Encode()
	if encoded == "" {
		t.Fatal("expected non-empty encoding")
	}

	decoded, err := DecodeCursor(encoded)
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if decoded == nil {
		t.Fatal("decoded cursor is nil")
	}
	if !decoded.CreatedAt.Equal(now) || decoded.ID != original.ID {
		t.Fatalf("round trip mismatch: %+v", decoded)
	}
}

func TestDecodeCursor_rejects_garbage(t *testing.T) {
	if _, err := DecodeCursor("!!!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}
	if _, err := DecodeCursor("eyJpIjoiIn0"); err == nil {
		t.Fatal("expected error for empty id")
	}
}

func TestParsePage_defaults(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/v1/clusters", nil)
	p, err := ParsePage(r)
	if err != nil {
		t.Fatal(err)
	}
	if p.Limit != DefaultLimit {
		t.Fatalf("limit = %d", p.Limit)
	}
	if p.Cursor != nil {
		t.Fatal("no cursor expected")
	}
}

func TestParsePage_caps_limit(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/v1/clusters?limit=99999", nil)
	p, err := ParsePage(r)
	if err != nil {
		t.Fatal(err)
	}
	if p.Limit != MaxLimit {
		t.Fatalf("limit not capped: %d", p.Limit)
	}
}

func TestParsePage_rejects_invalid_limit(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/v1/clusters?limit=-1", nil)
	if _, err := ParsePage(r); err == nil {
		t.Fatal("expected error")
	}
}
