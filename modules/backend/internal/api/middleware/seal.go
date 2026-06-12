// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"net/http"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	pgbcseal "github.com/pgbelaycrew/console/internal/seal"
)

// SealGate blocks every non-allowlisted route unless the seal manager
// is in StateUnsealed. StateUninitialized and StateSealed both yield
// 503 + X-Pgbc-Sealed: true so the SPA can intercept and route the
// operator to login → init/unseal modal rather than spamming requests
// that will fail anyway.
func SealGate(mgr *pgbcseal.Manager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mgr == nil {
				next.ServeHTTP(w, r)
				return
			}
			state := mgr.State()
			if state == pgbcseal.StateUnsealed {
				next.ServeHTTP(w, r)
				return
			}
			if isSealAllowed(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("X-Pgbc-Sealed", "true")
			w.Header().Set("X-Pgbc-Seal-State", string(state))
			apierr.Write(w, apierr.ServiceUnavailable("system sealed; submit unseal password through /api/v1/seal/unseal"))
		})
	}
}
