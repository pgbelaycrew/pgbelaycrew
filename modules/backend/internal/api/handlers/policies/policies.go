// SPDX-License-Identifier: AGPL-3.0-or-later
// Package policies wires the REST endpoints for /clusters/{id}/policy.
package policies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/robfig/cron/v3"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/backups"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
)

// maxRetentionDays bounds retentionDays so a typo can't request a
// 100-year window. 10 years is comfortably above any real policy.
const maxRetentionDays = 3650

// validCompression is the set wal-g supports; an unknown value would make
// every backup fail on the agent.
var validCompression = map[string]bool{"zstd": true, "lz4": true, "brotli": true, "none": true}

// cronParser mirrors the scheduler's parser EXACTLY (5-field, no seconds) so
// an expression accepted on write is one the scheduler will actually fire.
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

func validateCron(expr string) error {
	_, err := cronParser.Parse(expr)
	return err
}

type Deps struct {
	Store *backups.Store
	Audit *audit.Logger
	Pool  *pgxpool.Pool
	// Dispatcher is used to push a `policy.apply` command to the cluster's
	// primary agent after every successful PUT. nil disables the push
	// (the policy is still persisted; agent picks it up on next
	// snapshot/drift cycle). Tests that don't care about the push pass nil.
	Dispatcher *pgbcagents.Dispatcher
	// Storage is used by the dispatcher to fetch the storage
	// backend's libsodium key when the policy turns encryption on.
	// nil disables that part of the push — encryption stays declarative.
	Storage *pgbcstorage.Store
}

// Get returns the active policy.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	p, err := d.Store.GetActivePolicy(r.Context(), id)
	if err != nil {
		if errors.Is(err, backups.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("no active policy"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, p)
}

// Put creates v+1. Fields omitted from the body are inherited from the
// current active policy so the UI's partial "edit runtime" / "edit
// schedule" flows don't zero-out unrelated fields. On a fresh cluster
// (no active policy yet) the body must supply the required fields.
func (d *Deps) Put(w http.ResponseWriter, r *http.Request) {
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
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	// Two-pass decode: typed struct for values + key map for presence.
	// Presence lets us distinguish "field omitted (inherit)" from
	// "field explicitly null (clear/zero)" — which matters for
	// deltaSchedule, since the UI sends `null` to clear it.
	var body struct {
		StorageBackendID  *uuid.UUID `json:"storageBackendId"`
		FullSchedule      *string    `json:"fullSchedule"`
		DeltaSchedule     *string    `json:"deltaSchedule"`
		RetentionDays     *int       `json:"retentionDays"`
		RetentionMinFulls *int       `json:"retentionMinFulls"`
		Compression       *string    `json:"compression"`
		Encryption        *bool      `json:"encryption"`
		Notes             *string    `json:"notes"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	has := func(k string) bool { _, ok := present[k]; return ok }

	active, activeErr := d.Store.GetActivePolicy(r.Context(), id)
	if activeErr != nil && !errors.Is(activeErr, backups.ErrNotFound) {
		apierr.Write(w, apierr.Internal(slog.Default(), activeErr))
		return
	}
	hasActive := active != nil

	in := backups.PolicyInput{AppliedBy: actor.UserID}
	if hasActive {
		in.FullSchedule = active.FullSchedule
		in.DeltaSchedule = active.DeltaSchedule
		in.RetentionDays = active.RetentionDays
		in.RetentionMinFulls = active.RetentionMinFulls
		in.Compression = active.Compression
		in.Encryption = active.Encryption
		in.Notes = active.Notes
	} else {
		// Fresh-policy default: encryption is OFF. The flag is currently
		// declarative (the agent has no path to a libsodium key without
		// the operator placing one on disk), so a default of "true"
		// shipped a checkbox that ticked-by-default without any actual
		// effect — confusing operators. Off-by-default tells the truth:
		// no key wired = no encryption. Existing policies keep whatever
		// value they were last saved with.
		in.Encryption = false
	}

	if body.FullSchedule != nil {
		in.FullSchedule = *body.FullSchedule
	}
	// deltaSchedule: present-and-null OR present-as-"" both clear; present
	// non-empty sets; absent inherits. The UI emits `null` for "none".
	if has("deltaSchedule") {
		if body.DeltaSchedule == nil || *body.DeltaSchedule == "" {
			in.DeltaSchedule = nil
		} else {
			s := *body.DeltaSchedule
			in.DeltaSchedule = &s
		}
	}
	if body.RetentionDays != nil {
		in.RetentionDays = *body.RetentionDays
	}
	if body.RetentionMinFulls != nil {
		in.RetentionMinFulls = *body.RetentionMinFulls
	}
	if body.Compression != nil {
		in.Compression = *body.Compression
	}
	if body.Encryption != nil {
		in.Encryption = *body.Encryption
	}
	if body.Notes != nil {
		in.Notes = *body.Notes
	}

	if !hasActive {
		var missing []string
		if in.FullSchedule == "" {
			missing = append(missing, "fullSchedule")
		}
		if in.RetentionDays <= 0 {
			missing = append(missing, "retentionDays")
		}
		if in.RetentionMinFulls <= 0 {
			missing = append(missing, "retentionMinFulls")
		}
		if in.Compression == "" {
			missing = append(missing, "compression")
		}
		if len(missing) > 0 {
			apierr.Write(w, apierr.UnprocessableEntity(
				"first policy version requires: "+strings.Join(missing, ", ")))
			return
		}
	}

	// Validate the effective (merged) policy on EVERY version — not just the
	// first. C11: an invalid cron silently makes the scheduler skip the
	// cluster, so backups never run (silent data-loss). U2: bound retention
	// and constrain compression. Validate with the SAME parser the scheduler
	// uses so "accepted here" == "will actually fire".
	if in.FullSchedule != "" {
		if err := validateCron(in.FullSchedule); err != nil {
			apierr.Write(w, apierr.UnprocessableEntity("invalid fullSchedule cron: "+err.Error()))
			return
		}
	}
	if in.DeltaSchedule != nil && *in.DeltaSchedule != "" {
		if err := validateCron(*in.DeltaSchedule); err != nil {
			apierr.Write(w, apierr.UnprocessableEntity("invalid deltaSchedule cron: "+err.Error()))
			return
		}
	}
	if in.RetentionDays < 1 || in.RetentionDays > maxRetentionDays {
		apierr.Write(w, apierr.UnprocessableEntity(
			fmt.Sprintf("retentionDays must be between 1 and %d", maxRetentionDays)))
		return
	}
	if in.RetentionMinFulls < 1 {
		apierr.Write(w, apierr.UnprocessableEntity("retentionMinFulls must be at least 1"))
		return
	}
	if !validCompression[in.Compression] {
		apierr.Write(w, apierr.UnprocessableEntity("compression must be one of: zstd, lz4, brotli, none"))
		return
	}

	storageBackendID, problemErr := d.resolveStorageBackend(r.Context(), id, body.StorageBackendID)
	if problemErr != nil {
		apierr.Write(w, problemErr)
		return
	}
	in.StorageBackendID = storageBackendID

	p, err := d.Store.PutPolicy(r.Context(), id, in)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// Push the new policy down to the cluster's primary agent so wal-g
	// runtime knobs (compression, schedule) take effect on the next
	// scheduled run. Failure to dispatch is logged but not surfaced to
	// the caller — the policy is already persisted and drift detection
	// will catch the divergence if the push didn't land.
	if d.Dispatcher != nil {
		if err := d.dispatcher().DispatchForCluster(r.Context(), id, p); err != nil {
			slog.Warn("policy.apply dispatch failed",
				"cluster_id", id, "version", p.Version, "err", err)
		}
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "policy.updated", ResourceType: "cluster", ResourceID: &id, Status: "success",
		Details: map[string]any{"version": p.Version},
	})
	writeJSON(w, p)
}

// History returns every version of the policy.
func (d *Deps) History(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.History(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, out)
}

// Rollback reactivates an old version.
func (d *Deps) Rollback(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		ToVersion int `json:"toVersion"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	p, err := d.Store.RollbackTo(r.Context(), id, body.ToVersion, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	if d.Dispatcher != nil {
		if err := d.dispatcher().DispatchForCluster(r.Context(), id, p); err != nil {
			slog.Warn("policy.apply dispatch failed",
				"cluster_id", id, "version", p.Version, "err", err)
		}
	}
	writeJSON(w, p)
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// resolveStorageBackend resolves the storage backend ID for a Put policy
// request. Order: explicit body field → existing active policy → cluster's
// storage_backend_id column. If none yields a backend, returns 422 with a
// message that points the operator at the right next step.
func (d *Deps) resolveStorageBackend(ctx context.Context, clusterID uuid.UUID, fromBody *uuid.UUID) (uuid.UUID, *apierr.Problem) {
	if fromBody != nil && *fromBody != uuid.Nil {
		return *fromBody, nil
	}
	// Authoritative source for "the cluster's current backend" is the
	// clusters row: PutPolicy updates it on every successful apply, so a
	// look-up here matches the last-applied policy too.
	if d.Pool != nil {
		// Scan the cast-to-text form — pgx scanning a nullable uuid column
		// directly into *uuid.UUID is fragile; text is unambiguous.
		var sb *string
		err := d.Pool.QueryRow(ctx,
			"SELECT storage_backend_id::text FROM clusters WHERE id = $1 AND deleted_at IS NULL",
			clusterID,
		).Scan(&sb)
		if err == nil && sb != nil {
			if u, perr := uuid.Parse(*sb); perr == nil && u != uuid.Nil {
				return u, nil
			}
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, apierr.Internal(slog.Default(), err)
		}
	}
	return uuid.Nil, apierr.UnprocessableEntity(
		"this cluster has no storage backend yet — declare one (Storage page) and attach it to the cluster before applying a profile")
}

// dispatcher returns a backups.PolicyDispatcher configured with the
// handler's deps. Wrapped so callers don't carry the field plumbing.
func (d *Deps) dispatcher() *backups.PolicyDispatcher {
	if d.Dispatcher == nil {
		return nil
	}
	var storage backups.StorageLookup
	if d.Storage != nil {
		storage = d.Storage
	}
	return &backups.PolicyDispatcher{
		Pool:       d.Pool,
		Dispatcher: d.Dispatcher,
		Storage:    storage,
	}
}
