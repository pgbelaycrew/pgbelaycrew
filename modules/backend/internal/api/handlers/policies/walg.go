// SPDX-License-Identifier: AGPL-3.0-or-later
package policies

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/backups"
	"github.com/pgbelaycrew/console/internal/backups/walgrender"
)

// WalgPreview handles GET /api/v1/clusters/{id}/walg-config/preview.
//
// Returns the redacted bytes that the dispatcher would put on the
// agent's disk if a policy.apply fired right now. Secret-bearing values
// (S3 secret key, libsodium key, …) are replaced by sha256 digests via
// the same scrub the agent applies before shipping its ConfigSnapshot
// back — so the preview is safe to render in the UI without protecting
// it behind an extra confirmation flow.
//
// 422 when the cluster has no storage backend / credentials / policy
// yet (i.e. nothing to render). The message points the operator at the
// missing piece so they know what to fix.
func (d *Deps) WalgPreview(w http.ResponseWriter, r *http.Request) {
	clusterID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	p, err := d.Store.GetActivePolicy(r.Context(), clusterID)
	if err != nil {
		if errors.Is(err, backups.ErrNotFound) {
			apierr.Write(w, apierr.UnprocessableEntity("no active policy for this cluster — save one before previewing walg.json"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	var sb *string
	if err := d.Pool.QueryRow(r.Context(),
		"SELECT storage_backend_id::text FROM clusters WHERE id = $1 AND deleted_at IS NULL",
		clusterID,
	).Scan(&sb); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.Write(w, apierr.NotFound("cluster not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if sb == nil {
		apierr.Write(w, apierr.UnprocessableEntity("cluster has no storage backend attached"))
		return
	}
	backendID, err := uuid.Parse(*sb)
	if err != nil || backendID == uuid.Nil {
		apierr.Write(w, apierr.UnprocessableEntity("cluster has no storage backend attached"))
		return
	}
	if d.Storage == nil {
		apierr.Write(w, apierr.InternalServerError("storage subsystem unavailable"))
		return
	}
	backend, err := d.Storage.Get(r.Context(), backendID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	creds, err := d.Storage.PrimaryCredentials(r.Context(), backendID)
	if err != nil {
		apierr.Write(w, apierr.UnprocessableEntity("no primary credentials configured for the cluster's storage backend"))
		return
	}
	var libsodiumKey []byte
	if p.Encryption {
		key, kerr := d.Storage.GetLibsodiumKey(r.Context(), backendID)
		if kerr != nil && !errors.Is(kerr, d.Storage.ErrNoKey()) {
			apierr.Write(w, apierr.Internal(slog.Default(), kerr))
			return
		}
		libsodiumKey = key
		// Preview without a key when encryption=true and no key is set
		// would fail the renderer's invariant; explain the missing piece.
		if len(libsodiumKey) == 0 {
			apierr.Write(w, apierr.UnprocessableEntity("policy has encryption=true but the storage backend has no libsodium key configured"))
			return
		}
	}
	rendered, rerr := walgrender.Render(walgrender.Inputs{
		Backend:      backend,
		Credentials:  creds,
		LibsodiumKey: libsodiumKey,
		Policy:       p,
	})
	if rerr != nil {
		apierr.Write(w, apierr.UnprocessableEntity(rerr.Error()))
		return
	}
	// Apply the same redaction the agent would so secrets never leave
	// the seal. The dispatcher path hashes the redacted view; here we
	// surface the redacted JSON so the operator can read the
	// non-secret structure (bucket, prefix, region, endpoint, …).
	redacted := walgrender.RedactPreview(rendered.Bytes)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(redacted))
}

// WalgDispatch handles POST /api/v1/clusters/{id}/policy/dispatch.
//
// Force-pushes the active policy to the cluster's primary agent. Useful
// when an operator just toggled walg_managed_by to "console" and wants
// the rendered walg.json to land immediately rather than waiting for
// the next save. Idempotent — re-dispatching the same policy is a
// no-op for the agent if nothing actually changed.
func (d *Deps) WalgDispatch(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	clusterID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	p, err := d.Store.GetActivePolicy(r.Context(), clusterID)
	if err != nil {
		if errors.Is(err, backups.ErrNotFound) {
			apierr.Write(w, apierr.UnprocessableEntity("no active policy for this cluster"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	pd := d.dispatcher()
	if pd == nil {
		apierr.Write(w, apierr.InternalServerError("dispatcher unavailable"))
		return
	}
	if err := pd.DispatchForCluster(r.Context(), clusterID, p); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "policy.dispatched", ResourceType: "cluster", ResourceID: &clusterID, Status: "success",
	})
	w.WriteHeader(http.StatusAccepted)
}
