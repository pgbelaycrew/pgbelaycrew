// SPDX-License-Identifier: AGPL-3.0-or-later
// Package verifications wires the REST endpoints for verifications + assertions.
package verifications

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/domain"
	pgbcverify "github.com/pgbelaycrew/console/internal/verifications"
	"github.com/pgbelaycrew/console/internal/workers"
)

type Deps struct {
	Store      *pgbcverify.Store
	Assertions *pgbcverify.AssertionStore
	Audit      *audit.Logger
	River      *river.Client[pgx.Tx]
}

// List paginates verification runs for a cluster.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.ListByCluster(r.Context(), id, 100)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": nil})
}

// Create enqueues a manual verification.
func (d *Deps) Create(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	var body struct {
		Level    string     `json:"level"`
		BackupID *uuid.UUID `json:"backupId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Store.Enqueue(r.Context(), pgbcverify.EnqueueInput{
		ClusterID: id, BackupID: body.BackupID, Level: body.Level,
	})
	if err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	if d.River != nil {
		_, _ = d.River.Insert(r.Context(), workers.VerificationArgs{RunID: out.ID}, nil)
	}
	writeJSON(w, http.StatusAccepted, out)
}

// Get returns a verification run.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	v, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcverify.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// Abort cancels an in-flight verification.
func (d *Deps) Abort(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.Abort(r.Context(), id); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Attestation returns the signed JSON.
func (d *Deps) Attestation(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	a, err := d.Store.Attestation(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcverify.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("no attestation"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// Score returns the green/orange/red snapshot.
func (d *Deps) Score(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	s, details, err := d.Store.BackupScore(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"score": s, "details": details})
}

// GetScenarios returns the L2/L3/L4 configuration.
func (d *Deps) GetScenarios(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Assertions.GetScenarios(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// PutScenarios updates the L2/L3/L4 config.
func (d *Deps) PutScenarios(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	body := map[string]any{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Assertions.PutScenarios(r.Context(), id, body, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ListAssertions returns the assertions configured on a cluster.
func (d *Deps) ListAssertions(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Assertions.ListAssertions(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateAssertion adds an assertion.
func (d *Deps) CreateAssertion(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	var body domain.VerificationAssertion
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Assertions.CreateAssertion(r.Context(), id, body)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// UpdateAssertion updates an existing assertion in place (PATCH). It used
// to alias CreateAssertion, which INSERTed a brand-new row on every PATCH
// (duplicate assertions, original never changed) — WP-A / C7.
func (d *Deps) UpdateAssertion(w http.ResponseWriter, r *http.Request) {
	cid, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "aid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid assertion id"))
		return
	}
	var body domain.VerificationAssertion
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Assertions.UpdateAssertion(r.Context(), cid, aid, body)
	if err != nil {
		if errors.Is(err, pgbcverify.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("assertion not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteAssertion removes an assertion.
func (d *Deps) DeleteAssertion(w http.ResponseWriter, r *http.Request) {
	cid, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "aid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid assertion id"))
		return
	}
	if err := d.Assertions.DeleteAssertion(r.Context(), cid, aid); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
