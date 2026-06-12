// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	"github.com/pgbelaycrew/console/internal/observability"
)

const idempotencyHeader = "Idempotency-Key"

// IdempotencyEntry mirrors the row stored in `idempotency_keys`.
type IdempotencyEntry struct {
	Key            string
	ActorID        string
	RequestHash    string
	ResponseStatus int
	ResponseBody   []byte
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// Idempotency is the middleware factory. Pass a database pool that exposes
// the `idempotency_keys` table; entries are short-lived (TTL ~24h).
func Idempotency(pool *pgxpool.Pool, ttl time.Duration, m *observability.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				next.ServeHTTP(w, r)
				return
			}
			key := r.Header.Get(idempotencyHeader)
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}
			// [E10] Reuse the body the OpenAPI validator already read (stashed
			// in context) rather than a second io.ReadAll. Fall back to reading
			// r.Body when no upstream middleware populated it (e.g. a route the
			// validator bypassed).
			body, ok := requestBodyFromContext(r.Context())
			if !ok {
				var err error
				body, err = io.ReadAll(r.Body)
				if err != nil {
					apierr.Write(w, apierr.BadRequest("could not read request body"))
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			// Bind the actor into the request hash so the idempotency cache
			// is per-actor: a different actor reusing the same key gets a
			// 409 (hash mismatch) instead of replaying another actor's
			// cached response. The key column alone is global.
			//
			// actor_id is a uuid column (E5), so we key on the authenticated
			// user's UUID — NOT observability.Actor(), which carries the
			// email / agent fingerprint. Feeding a non-uuid string into the
			// `actor_id::uuid` cast in lookupEntry errors the query (→ 500).
			// Token-authed (agent) requests carry no rbac.Actor; they fall
			// back to the NULL actor_id bucket.
			var actorID string
			if a := ActorFromContext(r.Context()); a != nil {
				actorID = a.UserID.String()
			}
			hash := requestHash(r, body, actorID)

			entry, err := lookupEntry(r.Context(), pool, key, actorID)
			if err != nil && !errors.Is(err, errNoEntry) {
				apierr.Write(w, apierr.InternalServerError("idempotency lookup failed"))
				return
			}
			if entry != nil {
				if entry.RequestHash != hash {
					m.IdempotencyConflicts.Inc()
					apierr.Write(w, apierr.Conflict("Idempotency-Key reused with a different body"))
					return
				}
				m.IdempotencyHits.Inc()
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Idempotency-Replay", "true")
				w.WriteHeader(entry.ResponseStatus)
				_, _ = w.Write(entry.ResponseBody)
				return
			}

			rec := &captureRecorder{ResponseWriter: w, buf: &bytes.Buffer{}}
			next.ServeHTTP(rec, r)

			// Only memoize successful (2xx) responses. Previously anything
			// <500 was cached, so a transient 401/403 (e.g. a session that
			// expired between retries) would be REPLAYED on a later, now-valid
			// request — a stale-authorization bug (http S3). 4xx are not
			// idempotent outcomes worth pinning either.
			if rec.status < 200 || rec.status >= 300 {
				return
			}
			_ = saveEntry(r.Context(), pool, IdempotencyEntry{
				Key:            key,
				ActorID:        actorID,
				RequestHash:    hash,
				ResponseStatus: rec.status,
				ResponseBody:   rec.buf.Bytes(),
				CreatedAt:      time.Now().UTC(),
				ExpiresAt:      time.Now().UTC().Add(ttl),
			})
		})
	}
}

func requestHash(r *http.Request, body []byte, actorID string) string {
	h := sha256.New()
	h.Write([]byte(actorID))
	h.Write([]byte{0})
	h.Write([]byte(r.Method))
	h.Write([]byte{0})
	h.Write([]byte(r.URL.Path))
	h.Write([]byte{0})
	h.Write([]byte(r.URL.RawQuery))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

type captureRecorder struct {
	http.ResponseWriter
	buf    *bytes.Buffer
	status int
}

func (c *captureRecorder) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *captureRecorder) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.buf.Write(p)
	return c.ResponseWriter.Write(p)
}
