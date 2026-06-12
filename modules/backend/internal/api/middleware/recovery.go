// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	"github.com/pgbelaycrew/console/internal/observability"
)

// Recovery converts panics into RFC 7807 500 responses without leaking the
// stack to the client. Stack and trace ID land in the structured log.
func Recovery(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					observability.LoggerFromContext(r.Context(), logger).Error(
						"panic",
						"err", rec,
						"stack", string(debug.Stack()),
					)
					apierr.Write(w, apierr.InternalServerError("panic recovered"))
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
