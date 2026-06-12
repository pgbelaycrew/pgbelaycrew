// SPDX-License-Identifier: AGPL-3.0-or-later
package handlers

import (
	"net/http"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	"github.com/pgbelaycrew/console/internal/auth/pki"
)

// PKIDeps wraps the lazily-loaded CA used to render the CRL. Returns
// 503 when the system is sealed (CA not yet loaded).
type PKIDeps struct {
	CA *pki.Holder
}

// CRL serves /pki/crl.pem with a short cache lifetime so revocations
// propagate quickly to agents.
func (d *PKIDeps) CRL(w http.ResponseWriter, r *http.Request) {
	ca := d.CA.Get()
	if ca == nil {
		apierr.Write(w, apierr.ServiceUnavailable("CA not yet loaded; system is sealed"))
		return
	}
	pem, err := ca.CRL(r.Context())
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("crl render failed"))
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(pem)
}
