// SPDX-License-Identifier: AGPL-3.0-or-later
package apierr

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWrite_renders_JSON_with_correct_content_type(t *testing.T) {
	rec := httptest.NewRecorder()
	Write(rec, BadRequest("nope"))

	if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("content-type = %q", got)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["title"] != "Bad Request" {
		t.Fatalf("title = %v", body["title"])
	}
	if body["status"].(float64) != http.StatusBadRequest {
		t.Fatalf("status = %v", body["status"])
	}
	if !strings.HasPrefix(body["type"].(string), "https://pgbelaycrew.io/errors/") {
		t.Fatalf("type = %v", body["type"])
	}
}

func TestMap_passes_through_problems(t *testing.T) {
	original := Conflict("boom")
	mapped := Map(original, nil)
	if mapped != original {
		t.Fatalf("Map should preserve a Problem pointer")
	}
}

func TestMap_wraps_unknown_errors_as_500(t *testing.T) {
	mapped := Map(errors.New("totally unexpected"), nil)
	if mapped.Status != http.StatusInternalServerError {
		t.Fatalf("status = %d", mapped.Status)
	}
}

func TestWrite_skips_reserved_keys_in_Extra(t *testing.T) {
	rec := httptest.NewRecorder()
	p := Conflict("the real detail")
	p.Extra = map[string]any{
		"status": 200,         // reserved: must not clobber the 409
		"type":   "evil",      // reserved
		"detail": "overwrite", // reserved
		"hint":   "keep-me",   // non-reserved: must survive
	}
	Write(rec, p)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"].(float64) != http.StatusConflict {
		t.Fatalf("Extra clobbered status: %v", body["status"])
	}
	if body["detail"] != "the real detail" {
		t.Fatalf("Extra clobbered detail: %v", body["detail"])
	}
	if !strings.HasPrefix(body["type"].(string), "https://pgbelaycrew.io/errors/") {
		t.Fatalf("Extra clobbered type: %v", body["type"])
	}
	if body["hint"] != "keep-me" {
		t.Fatalf("non-reserved Extra key dropped: %v", body["hint"])
	}
}

func TestProblem_validation_errors_are_serialized(t *testing.T) {
	rec := httptest.NewRecorder()
	Write(rec, UnprocessableEntity("validation failed", FieldError{
		Pointer: "/cluster/name",
		Code:    "required",
		Detail:  "name is required",
	}))

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	errs, ok := body["errors"].([]any)
	if !ok || len(errs) != 1 {
		t.Fatalf("errors = %v", body["errors"])
	}
}
