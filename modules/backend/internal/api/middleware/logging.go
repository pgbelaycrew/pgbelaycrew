// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/pgbelaycrew/console/internal/observability"
)

// statusRecorder wraps a ResponseWriter to capture the HTTP status code.
type statusRecorder struct {
	http.ResponseWriter
	status int
	size   int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(p)
	s.size += n
	return n, err
}

// Flush forwards the underlying http.Flusher (if present). Required so that
// streaming endpoints (SSE) can push bytes to the client through the access
// log middleware without losing flush semantics.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// AccessLog logs one structured line per request with latency, status and size.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			observability.LoggerFromContext(r.Context(), logger).Info(
				"http",
				"method", r.Method,
				"path", r.URL.Path,
				"status", strconv.Itoa(rec.status),
				"bytes", rec.size,
				"duration_ms", time.Since(start).Milliseconds(),
				"remote", r.RemoteAddr,
				"ua", r.UserAgent(),
			)
		})
	}
}
