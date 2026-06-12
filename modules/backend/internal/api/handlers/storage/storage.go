// SPDX-License-Identifier: AGPL-3.0-or-later
// Package storage wires the REST endpoints for /storage-backends.
package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	"github.com/pgbelaycrew/console/internal/backups"
	"github.com/pgbelaycrew/console/internal/domain"
	"github.com/pgbelaycrew/console/internal/seal"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
)

type Deps struct {
	Store      *pgbcstorage.Store
	Prober     *pgbcstorage.Prober
	Audit      *audit.Logger
	Pool       *pgxpool.Pool
	Policies   *backups.Store
	Dispatcher *pgbcagents.Dispatcher
	// RBAC gates the org-wide, credential-bearing operations on storage
	// backends. Storage backends are not cluster-scoped, so the per-cluster
	// authz middleware does not cover them; without an explicit admin gate
	// any writer could read/rotate/delete any backend's S3 credentials and
	// libsodium encryption keys (C5).
	RBAC *rbac.Engine
}

// requireStorageAdmin returns a problem unless the actor is a full admin
// (resource=*, action=* satisfies system:manage). Guards the libsodium key
// and credential-rotation endpoints.
func (d *Deps) requireStorageAdmin(r *http.Request) *apierr.Problem {
	if d.RBAC == nil {
		return nil
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		return problem
	}
	if err := d.RBAC.Authorize(actor, "system", "manage", nil); err != nil {
		return apierr.Forbidden("storage credentials and keys require admin")
	}
	return nil
}

// safeS3Client returns the SSRF-guarded HTTP client used for all
// object-storage egress. It refuses loopback/link-local/private/metadata
// targets unless the prober is explicitly in allow-private (validation) mode.
// nil-safe: with no prober the guard defaults ON.
func (d *Deps) safeS3Client() *http.Client {
	allowPrivate := false
	if d.Prober != nil {
		allowPrivate = d.Prober.AllowPrivate
	}
	return pgbcstorage.SafeHTTPClient(allowPrivate)
}

// storageDispatcher returns the cross-cluster policy dispatcher used to
// re-push policy.apply for every cluster on a storage backend whenever
// backend state visible to the agent changes — libsodium key set /
// rotated / deleted, backend metadata edited (bucket/region/endpoint),
// or credentials promoted. nil-safe: a missing dependency just means
// the dispatch step is skipped (the underlying mutation is still
// persisted).
func (d *Deps) storageDispatcher() *backups.PolicyDispatcher {
	if d.Dispatcher == nil || d.Pool == nil {
		return nil
	}
	var storage backups.StorageLookup
	if d.Store != nil {
		storage = d.Store
	}
	return &backups.PolicyDispatcher{
		Pool:       d.Pool,
		Dispatcher: d.Dispatcher,
		Storage:    storage,
	}
}

// List handles GET /api/v1/storage-backends.
func (d *Deps) List(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	out, err := d.Store.List(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": nil})
}

// Usage handles GET /api/v1/storage-backends/usage. Returns a map keyed
// by storage_backend_id with bucket-truth size + object count: the
// handler issues paginated ListObjectsV2 calls against each S3-compatible
// backend, sums Size and counts entries. WAL files, basebackup tar
// segments, sentinels — everything billed — is captured.
//
// Backends without S3 credentials, or whose ListObjectsV2 call fails,
// fall back to the SQL aggregation (`sum(backup_runs.size_bytes)`) so
// the card never blanks out. The `source` block in the response makes
// the chosen path explicit so the UI can label it honestly.
func (d *Deps) Usage(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	backends, err := d.Store.List(r.Context())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// Pre-compute the SQL fallback once — only used when the live bucket
	// listing fails for a given backend.
	fallback := map[uuid.UUID]pgbcstorage.UsageRow{}
	if rows, err := d.Store.Usage(r.Context()); err == nil {
		for _, row := range rows {
			fallback[row.BackendID] = row
		}
	}

	hc := d.safeS3Client()
	out := map[string]any{}
	for i := range backends {
		b := backends[i]
		out[b.ID.String()] = bucketUsage(r.Context(), d.Store, &b, fallback[b.ID], hc)
	}
	writeJSON(w, http.StatusOK, out)
}

// bucketUsage runs ListObjectsV2 against the backend (when it's
// S3-compatible and we have creds), accumulating size + object count
// across pagination. On any failure it returns the SQL fallback so the
// dashboard always renders something. Capped at 200 pages × 1000 keys =
// 200 000 objects to bound the worst-case latency.
func bucketUsage(
	ctx context.Context, store *pgbcstorage.Store,
	b *domain.StorageBackend, fb pgbcstorage.UsageRow, hc *http.Client,
) map[string]any {
	now := time.Now().UTC()
	source := map[string]any{
		"service": "s3",
		"api":     "list-objects-v2",
		"metric":  "sum(size) ; count(*)",
		"cadence": "on demand",
	}
	var (
		bytes       int64
		objectCount int64
		newestMS    int64
	)
	if b.Type == "s3" {
		creds, err := store.PrimaryCredentials(ctx, b.ID)
		if err == nil {
			endpoint := ""
			if b.Endpoint != nil {
				endpoint = *b.Endpoint
			}
			access, secret := "", ""
			if creds != nil {
				access, secret = creds.AccessKey, creds.SecretKey
			}
			region := b.Region
			if region == "" {
				region = "us-east-1"
			}
			ok := true
			var token string
			const maxPages = 200
			for page := 0; page < maxPages; page++ {
				res, err := pgbcstorage.ListObjectsV2(ctx, pgbcstorage.S3ListInput{
					Endpoint: endpoint, Region: region, Bucket: b.Bucket,
					AccessKey: access, SecretKey: secret,
					ContinuationToken: token, MaxKeys: 1000,
				}, hc)
				if err != nil {
					ok = false
					break
				}
				for _, o := range res.Objects {
					bytes += o.Size
					objectCount++
					if ms := o.LastModified.UnixMilli(); ms > newestMS {
						newestMS = ms
					}
				}
				if !res.IsTruncated || res.NextContinuationToken == "" {
					break
				}
				token = res.NextContinuationToken
			}
			if !ok {
				bytes, objectCount = fb.Bytes, fb.ObjectCount
				source = map[string]any{
					"service": "console",
					"api":     "backup_runs (fallback)",
					"metric":  "sum(size_bytes) where status='success'",
					"cadence": "on demand",
				}
			}
		} else {
			// No credentials → SQL fallback.
			bytes, objectCount = fb.Bytes, fb.ObjectCount
			source = map[string]any{
				"service": "console",
				"api":     "backup_runs (fallback)",
				"metric":  "sum(size_bytes) where status='success'",
				"cadence": "on demand",
			}
		}
	} else {
		// Non-S3 backends — driver-specific listing not implemented yet.
		bytes, objectCount = fb.Bytes, fb.ObjectCount
		source = map[string]any{
			"service": "console",
			"api":     "backup_runs (fallback)",
			"metric":  "sum(size_bytes) where status='success'",
			"cadence": "on demand",
		}
	}

	refreshed := now.Format(time.RFC3339)
	if newestMS > 0 {
		refreshed = time.UnixMilli(newestMS).UTC().Format(time.RFC3339)
	} else if fb.NewestAt != nil {
		refreshed = fb.NewestAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"backendId":   b.ID,
		"usageBytes":  bytes,
		"objectCount": objectCount,
		"refreshedAt": refreshed,
		"source":      source,
	}
}

// Create handles POST /api/v1/storage-backends. Probe is run synchronously;
// the row is rolled back if the probe fails.
func (d *Deps) Create(w http.ResponseWriter, r *http.Request) {
	// C5: storage backends carry S3 credentials and are not cluster-scoped,
	// so the per-cluster authz middleware does not cover them. Gate creation
	// behind the same admin check the 10 sibling storage endpoints enforce —
	// otherwise any actor passing WriteGate could register a backend pointing
	// at an attacker-controlled S3 host (#3).
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Name      string  `json:"name"`
		Type      string  `json:"type"`
		Provider  string  `json:"provider"`
		Endpoint  *string `json:"endpoint"`
		Region    string  `json:"region"`
		Bucket    string  `json:"bucket"`
		AccessKey string  `json:"accessKey"`
		SecretKey string  `json:"secretKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	b, err := d.Store.Create(r.Context(), pgbcstorage.CreateInput{
		Name: body.Name, Type: body.Type, Provider: body.Provider,
		Endpoint: body.Endpoint, Region: body.Region, Bucket: body.Bucket,
		Credentials: pgbcstorage.Credentials{AccessKey: body.AccessKey, SecretKey: body.SecretKey},
	})
	if err != nil {
		if errors.Is(err, pgbcstorage.ErrInvalidEndpoint) {
			apierr.Write(w, apierr.BadRequest(err.Error()))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if err := d.Prober.ProbeOnce(r.Context(), b.ID); err != nil {
		apierr.Write(w, apierr.UnprocessableEntity("probe failed: "+err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "storage.connected", ResourceType: "storage_backend", ResourceID: &b.ID, Status: "success",
	})
	out, _ := d.Store.Get(r.Context(), b.ID)
	writeJSON(w, http.StatusCreated, out)
}

// Get returns the backend.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	b, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcstorage.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// Update applies a non-credential patch + reprobes.
func (d *Deps) Update(w http.ResponseWriter, r *http.Request) {
	// C5/#3: editing bucket/region/endpoint redirects every future backup on
	// this backend (and auto-dispatches a fresh walg.json to its clusters),
	// so it requires the same admin gate as the sibling storage endpoints.
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		Name     *string `json:"name"`
		Endpoint *string `json:"endpoint"`
		Region   *string `json:"region"`
		Bucket   *string `json:"bucket"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	b, err := d.Store.Update(r.Context(), id, body.Name, body.Endpoint, body.Region, body.Bucket)
	if err != nil {
		if errors.Is(err, pgbcstorage.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		if errors.Is(err, pgbcstorage.ErrInvalidEndpoint) {
			apierr.Write(w, apierr.BadRequest(err.Error()))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if err := d.Prober.ProbeOnce(r.Context(), id); err != nil {
		apierr.Write(w, apierr.UnprocessableEntity("probe failed after update: "+err.Error()))
		return
	}
	// Edits to bucket/region/endpoint change what the renderer would
	// emit, so console-managed clusters need a fresh policy.apply for
	// the new metadata to land on disk. Operator-managed clusters are
	// no-ops in the renderer path and the existing walg_env push is
	// unaffected. Best-effort: per-cluster errors are logged inside.
	if pd := d.storageDispatcher(); pd != nil && d.Policies != nil {
		if err := d.Policies.DispatchAllForStorageBackend(r.Context(), pd, id); err != nil {
			slog.Warn("storage backend update: cross-cluster dispatch failed",
				"storage_backend_id", id, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, b)
}

// Delete refuses if any cluster references the backend.
func (d *Deps) Delete(w http.ResponseWriter, r *http.Request) {
	// C5/#3: deleting a backend is a credential-bearing mutation; gate it
	// behind the same admin check the sibling storage endpoints enforce.
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.Delete(r.Context(), id); err != nil {
		if errors.Is(err, pgbcstorage.ErrInUse) {
			apierr.Write(w, apierr.Conflict(err.Error()))
			return
		}
		if errors.Is(err, pgbcstorage.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "storage.deleted", ResourceType: "storage_backend", ResourceID: &id, Status: "success",
	})
	w.WriteHeader(http.StatusNoContent)
}

// Objects handles GET /api/v1/storage-backends/{id}/objects?prefix=…&token=…
// — a thin proxy over S3 ListObjectsV2 used by the bucket-explorer panel on
// the storage detail page. Read-only by design; write operations are not
// exposed. For non-S3 backends we 501 — the GCS/Azure adapters can fill the
// same shape later.
func (d *Deps) Objects(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	b, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcstorage.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if b.Type != "s3" {
		apierr.Write(w, apierr.NotImplemented("explorer only supports s3-compatible backends"))
		return
	}
	creds, err := d.Store.PrimaryCredentials(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("read credentials: "+err.Error()))
		return
	}
	endpoint := ""
	if b.Endpoint != nil {
		endpoint = *b.Endpoint
	}
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delim := q.Get("delimiter")
	if delim == "" {
		delim = "/"
	}
	res, err := pgbcstorage.ListObjectsV2(r.Context(), pgbcstorage.S3ListInput{
		Endpoint:          endpoint,
		Region:            b.Region,
		Bucket:            b.Bucket,
		AccessKey:         creds.AccessKey,
		SecretKey:         creds.SecretKey,
		Prefix:            prefix,
		Delimiter:         delim,
		ContinuationToken: q.Get("token"),
		MaxKeys:           100,
	}, d.safeS3Client())
	if err != nil {
		apierr.Write(w, apierr.ServiceUnavailable("s3 list failed: "+err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Probe runs an immediate probe.
func (d *Deps) Probe(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Prober.ProbeOnce(r.Context(), id); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	b, _ := d.Store.Get(r.Context(), id)
	writeJSON(w, http.StatusOK, b)
}

// RotateStart adds a secondary credential set.
func (d *Deps) RotateStart(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if err := d.Store.AddSecondary(r.Context(), id, pgbcstorage.Credentials{AccessKey: body.AccessKey, SecretKey: body.SecretKey}); err != nil {
		if errors.Is(err, pgbcstorage.ErrSecondaryExists) {
			apierr.Write(w, apierr.Conflict("a credential rotation is already in progress for this backend"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "storage.rotated", ResourceType: "storage_backend", ResourceID: &id, Status: "info",
		Details: map[string]any{"step": "secondary-added"},
	})
	w.WriteHeader(http.StatusAccepted)
}

// RotatePromote swaps secondary into primary.
func (d *Deps) RotatePromote(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.PromoteSecondary(r.Context(), id); err != nil {
		if errors.Is(err, pgbcstorage.ErrNoSecondary) {
			apierr.Write(w, apierr.Conflict("no secondary credential to promote; start a rotation first"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// Promotion swaps the credentials the renderer reads as primary, so
	// console-managed clusters need a fresh walg.json with the new
	// AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY. Without this dispatch
	// the agent would keep using the old (now-revoked) keys until the
	// operator manually resaves the policy — exactly the toil this
	// console-managed flow is meant to remove.
	if pd := d.storageDispatcher(); pd != nil && d.Policies != nil {
		if err := d.Policies.DispatchAllForStorageBackend(r.Context(), pd, id); err != nil {
			slog.Warn("storage rotate-promote: cross-cluster dispatch failed",
				"storage_backend_id", id, "err", err)
		}
	}
	w.WriteHeader(http.StatusOK)
}

// RotateRevoke deletes the now-revoked old primary.
func (d *Deps) RotateRevoke(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.RevokeOld(r.Context(), id); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// GetLibsodiumKey returns metadata about the configured libsodium key
// (fingerprint, timestamps) without exposing the key material itself.
// 404 when no key is configured.
func (d *Deps) GetLibsodiumKey(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid backend id"))
		return
	}
	meta, err := d.Store.LibsodiumKeyMetadata(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcstorage.ErrNoLibsodiumKey) {
			apierr.Write(w, apierr.NotFound("no libsodium key configured"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

// SetLibsodiumKey stores (or replaces) the libsodium key for a storage
// backend. Body forms:
//   - `{"generate": true}`        — server generates a fresh 32-byte key.
//   - `{"key": "<base64-32>"}`    — operator supplies their own (used to
//     migrate an existing wal-g key from
//     a host into the console).
//
// On replace, backups taken under the old key become unrestorable
// without an off-band copy of it; the response includes
// `rotatedAt` so the caller can surface that to operators.
func (d *Deps) SetLibsodiumKey(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid backend id"))
		return
	}
	var body struct {
		Generate bool   `json:"generate"`
		Key      string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	var key []byte
	switch {
	case body.Generate:
		k, gerr := pgbcstorage.GenerateLibsodiumKey()
		if gerr != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), gerr))
			return
		}
		key = k
	case body.Key != "":
		decoded, derr := base64.StdEncoding.DecodeString(body.Key)
		if derr != nil {
			apierr.Write(w, apierr.BadRequest("key must be base64-encoded"))
			return
		}
		if len(decoded) != pgbcstorage.LibsodiumKeySize {
			apierr.Write(w, apierr.UnprocessableEntity("libsodium key must be exactly 32 bytes"))
			return
		}
		key = decoded
	default:
		apierr.Write(w, apierr.BadRequest("body must set either generate=true or key=<base64>"))
		return
	}

	meta, err := d.Store.SetLibsodiumKey(r.Context(), id, key, actor.UserID)
	if err != nil {
		if errors.Is(err, seal.ErrSealed) {
			apierr.Write(w, &apierr.Problem{
				Type: "/errors/sealed", Title: "Sealed",
				Status: http.StatusServiceUnavailable, Detail: err.Error(),
			})
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	action := "storage.libsodium_key.set"
	if meta.RotatedAt != nil {
		action = "storage.libsodium_key.rotated"
	}
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: action, ResourceType: "storage_backend", ResourceID: &id, Status: "success",
		Details: map[string]any{"fingerprint": meta.Fingerprint},
	})
	// Re-push every cluster's policy on this backend so the agent's
	// cached walg_env picks up the new key without the operator having
	// to also resave the policy modal. Best-effort: per-cluster errors
	// are logged inside DispatchAllForStorageBackend; the key itself is
	// already persisted.
	if pd := d.storageDispatcher(); pd != nil && d.Policies != nil {
		if err := d.Policies.DispatchAllForStorageBackend(r.Context(), pd, id); err != nil {
			slog.Warn("libsodium key set: cross-cluster dispatch failed",
				"storage_backend_id", id, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, meta)
}

// DeleteLibsodiumKey removes the libsodium key. Policies whose
// `encryption=true` will still be applied, but the agent will no
// longer receive `WALG_LIBSODIUM_KEY`; backup attempts will fail at
// wal-g invocation with a clear error.
func (d *Deps) DeleteLibsodiumKey(w http.ResponseWriter, r *http.Request) {
	if problem := d.requireStorageAdmin(r); problem != nil {
		apierr.Write(w, problem)
		return
	}
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid backend id"))
		return
	}
	if err := d.Store.DeleteLibsodiumKey(r.Context(), id); err != nil {
		if errors.Is(err, pgbcstorage.ErrNoLibsodiumKey) {
			apierr.Write(w, apierr.NotFound("no libsodium key configured"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "storage.libsodium_key.deleted", ResourceType: "storage_backend",
		ResourceID: &id, Status: "success",
	})
	// Same re-push as on set, so agents drop the now-removed key from
	// their cached walg_env immediately. Future backups against policies
	// that still set encryption=true will fail loudly at wal-g, surfacing
	// the misconfiguration in the run log.
	if pd := d.storageDispatcher(); pd != nil && d.Policies != nil {
		if err := d.Policies.DispatchAllForStorageBackend(r.Context(), pd, id); err != nil {
			slog.Warn("libsodium key delete: cross-cluster dispatch failed",
				"storage_backend_id", id, "err", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
