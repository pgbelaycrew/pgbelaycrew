// SPDX-License-Identifier: AGPL-3.0-or-later
// Package apierr defines the RFC 7807 problem+json model and the error
// helpers shared by every handler. Kept as a leaf package to avoid import
// cycles between routing, middleware, and per-domain handlers.
package apierr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
)

// Problem implements RFC 7807 application/problem+json.
type Problem struct {
	Type     string         `json:"type"`
	Title    string         `json:"title"`
	Status   int            `json:"status"`
	Detail   string         `json:"detail,omitempty"`
	Instance string         `json:"instance,omitempty"`
	Errors   []FieldError   `json:"errors,omitempty"`
	Extra    map[string]any `json:"-"`
}

// FieldError is a single per-field validation message.
type FieldError struct {
	Pointer string `json:"pointer"`
	Code    string `json:"code"`
	Detail  string `json:"detail"`
}

// Error makes Problem an error so handlers can return one directly.
func (p *Problem) Error() string {
	return fmt.Sprintf("%d %s: %s", p.Status, p.Title, p.Detail)
}

// reservedProblemKeys are the canonical RFC 7807 members that callers must
// not be able to clobber via Extra — a stray "status" or "type" in Extra would
// otherwise corrupt the problem document (E13).
var reservedProblemKeys = map[string]struct{}{
	"type":   {},
	"title":  {},
	"status": {},
	"detail": {},
	"errors": {},
}

// Write renders a Problem to the response writer.
//
// The document is marshalled to a buffer before any header is written (E13) so
// a serialisation failure doesn't leave a half-written body after WriteHeader,
// and Extra keys that collide with the reserved RFC 7807 members are dropped
// rather than overwriting the canonical fields.
func Write(w http.ResponseWriter, p *Problem) {
	payload := map[string]any{
		"type":   p.Type,
		"title":  p.Title,
		"status": p.Status,
	}
	if p.Detail != "" {
		payload["detail"] = p.Detail
	}
	if p.Instance != "" {
		payload["instance"] = p.Instance
	}
	if len(p.Errors) > 0 {
		payload["errors"] = p.Errors
	}
	for k, v := range p.Extra {
		if _, reserved := reservedProblemKeys[k]; reserved {
			continue
		}
		payload[k] = v
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		// Fall back to a minimal, always-serialisable document.
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"type":"about:blank","title":"Internal Server Error","status":500}`))
		return
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_, _ = w.Write(buf.Bytes())
}

const errBase = "https://pgbelaycrew.io/errors/"

func BadRequest(detail string, fields ...FieldError) *Problem {
	return &Problem{Type: errBase + "bad-request", Title: "Bad Request", Status: http.StatusBadRequest, Detail: detail, Errors: fields}
}
func Unauthorized(detail string) *Problem {
	return &Problem{Type: errBase + "unauthorized", Title: "Unauthorized", Status: http.StatusUnauthorized, Detail: detail}
}
func Forbidden(detail string) *Problem {
	return &Problem{Type: errBase + "forbidden", Title: "Forbidden", Status: http.StatusForbidden, Detail: detail}
}
func NotFound(detail string) *Problem {
	return &Problem{Type: errBase + "not-found", Title: "Not Found", Status: http.StatusNotFound, Detail: detail}
}
func Conflict(detail string) *Problem {
	return &Problem{Type: errBase + "conflict", Title: "Conflict", Status: http.StatusConflict, Detail: detail}
}
func UnprocessableEntity(detail string, fields ...FieldError) *Problem {
	return &Problem{Type: errBase + "unprocessable-entity", Title: "Unprocessable Entity", Status: http.StatusUnprocessableEntity, Detail: detail, Errors: fields}
}
func TooManyRequests(detail string) *Problem {
	return &Problem{Type: errBase + "too-many-requests", Title: "Too Many Requests", Status: http.StatusTooManyRequests, Detail: detail}
}
func NotImplemented(detail string) *Problem {
	return &Problem{Type: errBase + "not-implemented", Title: "Not Implemented", Status: http.StatusNotImplemented, Detail: detail}
}
func ServiceUnavailable(detail string) *Problem {
	return &Problem{Type: errBase + "service-unavailable", Title: "Service Unavailable", Status: http.StatusServiceUnavailable, Detail: detail}
}
func InternalServerError(detail string) *Problem {
	return &Problem{Type: errBase + "internal", Title: "Internal Server Error", Status: http.StatusInternalServerError, Detail: detail}
}

// Internal logs the real error server-side and returns an OPAQUE 500 to the
// caller. Use it instead of InternalServerError(err.Error()), which leaks DB
// DSNs, hostnames, SQL, and upstream S3 bodies verbatim to clients. The
// client correlates via the X-Trace-Id response header (set by the trace
// middleware and emitted on the matching access-log line).
func Internal(logger *slog.Logger, err error) *Problem {
	if logger != nil {
		logger.Error("internal error", "err", err)
	}
	return InternalServerError("an internal error occurred")
}

// Map turns any error into a Problem. Domain errors are translated to the
// matching HTTP code; everything else is hidden as a 500.
func Map(err error, logger *slog.Logger) *Problem {
	var p *Problem
	if errors.As(err, &p) {
		return p
	}
	if logger != nil {
		logger.Error("internal error", "err", err)
	}
	return InternalServerError("an unexpected error occurred")
}
