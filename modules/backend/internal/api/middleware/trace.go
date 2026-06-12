// SPDX-License-Identifier: AGPL-3.0-or-later
// Package middleware contains HTTP middlewares: tracing, logging, recovery,
// idempotency, and OpenAPI request validation.
package middleware

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/pgbelaycrew/console/internal/observability"
)

const traceIDHeader = "X-Trace-Id"

// TraceID generates a request-scoped trace ID, propagates it via response
// header, and stores it in the context for log correlation.
func TraceID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(traceIDHeader)
		if id == "" {
			id = uuid.NewString()
		}
		w.Header().Set(traceIDHeader, id)
		ctx := observability.WithTraceID(r.Context(), id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
