// SPDX-License-Identifier: AGPL-3.0-or-later
// Package configadvisor wires the REST endpoints for the configuration
// advisor: profiles, propose / dry-run / apply / rollback, findings, drift.
package configadvisor

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	pgbcadvisor "github.com/pgbelaycrew/console/internal/configadvisor"
	"github.com/pgbelaycrew/console/internal/events"
)

type Deps struct {
	Pool   *pgxpool.Pool
	Store  *pgbcadvisor.Store
	Engine *pgbcadvisor.Engine
	Audit  *audit.Logger
	// Bus fans out cross-user notifications (e.g. config_profile.created)
	// over the SSE plane. Optional: nil disables fan-out.
	Bus *events.Memory
	// RBAC gates the org-wide config-profile writes. These profiles are not
	// cluster-scoped, so the RequireClusterAuthz middleware never sees them
	// — without an explicit admin gate any writer could CRUD them.
	RBAC *rbac.Engine
	// Dispatcher lets AuditTrigger nudge the primary agent for a fresh
	// ConfigSnapshot before evaluating. Optional: nil audits the latest
	// stored snapshot as-is.
	Dispatcher *pgbcagents.Dispatcher
}

// requireProfileAdmin returns 403 unless the actor may manage org-wide
// config profiles (admin). Config profiles are a global, cross-cluster
// resource, so they require the system-manage grant the admin role holds.
func (d *Deps) requireProfileAdmin(actor *rbac.Actor) *apierr.Problem {
	if d.RBAC == nil {
		return apierr.InternalServerError("rbac engine not wired")
	}
	if err := d.RBAC.Authorize(actor, "system", "manage", nil); err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			return apierr.Forbidden("config profiles are admin-only")
		}
		return apierr.Internal(slog.Default(), err)
	}
	return nil
}

// ListProfiles returns built-in + custom profiles in the flat shape the UI
// (`ConfigProfile` in modules/ui/src/lib/domain/index.ts) consumes:
// fullSchedule / deltaSchedule / retentionDays / retentionMinFulls /
// compression. The DB stores them as nested JSON templates; we project on
// the way out so the API contract matches the UI types exactly.
func (d *Deps) ListProfiles(w http.ResponseWriter, r *http.Request) {
	const q = `
		SELECT id, name, workload, description, builtin,
		       walg_template, schedule_template, retention_template
		  FROM config_profiles
		 ORDER BY builtin DESC, name`
	rows, err := d.Pool.Query(r.Context(), q)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var name, workload, desc string
		var builtin bool
		var walgRaw, schedRaw, retRaw []byte
		if err := rows.Scan(&id, &name, &workload, &desc, &builtin,
			&walgRaw, &schedRaw, &retRaw); err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
		var walg, sched, ret map[string]any
		_ = json.Unmarshal(walgRaw, &walg)
		_ = json.Unmarshal(schedRaw, &sched)
		_ = json.Unmarshal(retRaw, &ret)

		out = append(out, map[string]any{
			"id":                id,
			"name":              name,
			"workload":          workload,
			"description":       desc,
			"builtin":           builtin,
			"fullSchedule":      stringFromMap(sched, "full"),
			"deltaSchedule":     stringFromMap(sched, "delta"), // nullable on the wire
			"retentionDays":     intFromMap(ret, "days"),
			"retentionMinFulls": intFromMap(ret, "minFulls"),
			"compression":       stringFromMap(walg, "compression"),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func stringFromMap(m map[string]any, key string) any {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return nil
}

func intFromMap(m map[string]any, key string) int {
	if v, ok := m[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		case int64:
			return int(n)
		}
	}
	return 0
}

// CreateProfile is admin-only and validated against a strict JSON schema in
// production. The handler accepts the unsigned input here for V1.
func (d *Deps) CreateProfile(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireProfileAdmin(actor); problem != nil {
		apierr.Write(w, problem)
		return
	}
	var body struct {
		Name              string         `json:"name"`
		Workload          string         `json:"workload"`
		Description       string         `json:"description"`
		WalgTemplate      map[string]any `json:"walgTemplate"`
		PostgresTemplate  map[string]any `json:"postgresTemplate"`
		ScheduleTemplate  map[string]any `json:"scheduleTemplate"`
		RetentionTemplate map[string]any `json:"retentionTemplate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	id := uuid.New()
	walg, _ := json.Marshal(body.WalgTemplate)
	pg, _ := json.Marshal(body.PostgresTemplate)
	schedule, _ := json.Marshal(body.ScheduleTemplate)
	retention, _ := json.Marshal(body.RetentionTemplate)
	const ins = `
		INSERT INTO config_profiles (id, name, workload, description, builtin,
			walg_template, postgres_template, schedule_template, retention_template, created_by)
		VALUES ($1, $2, $3, $4, false, $5, $6, $7, $8, $9)
	`
	if _, err := d.Pool.Exec(r.Context(), ins, id, body.Name, body.Workload, body.Description,
		walg, pg, schedule, retention, actor.UserID,
	); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	// Fan out so other connected operators see the new profile without a
	// hard refresh. Best-effort — failure to publish doesn't fail create.
	if d.Bus != nil {
		_ = d.Bus.Publish(r.Context(), events.Event{
			Type:    "config_profile.created",
			Payload: map[string]any{"id": id, "name": body.Name},
		})
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": body.Name})
}

// UpdateProfile patches a custom profile's metadata + templates. Built-ins
// are immutable; any attempt to PATCH one returns 403 so the UI can hide
// the edit affordance for them.
func (d *Deps) UpdateProfile(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireProfileAdmin(actor); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid profile id"))
		return
	}
	var existing struct{ Builtin bool }
	if err := d.Pool.QueryRow(r.Context(),
		`SELECT builtin FROM config_profiles WHERE id = $1`, id,
	).Scan(&existing.Builtin); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.Write(w, apierr.NotFound("profile not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if existing.Builtin {
		apierr.Write(w, apierr.Forbidden("built-in profiles cannot be edited"))
		return
	}
	var body struct {
		Name              string         `json:"name"`
		Workload          string         `json:"workload"`
		Description       string         `json:"description"`
		WalgTemplate      map[string]any `json:"walgTemplate"`
		PostgresTemplate  map[string]any `json:"postgresTemplate"`
		ScheduleTemplate  map[string]any `json:"scheduleTemplate"`
		RetentionTemplate map[string]any `json:"retentionTemplate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	walg, _ := json.Marshal(body.WalgTemplate)
	pg, _ := json.Marshal(body.PostgresTemplate)
	schedule, _ := json.Marshal(body.ScheduleTemplate)
	retention, _ := json.Marshal(body.RetentionTemplate)
	const upd = `
		UPDATE config_profiles SET
			name = $2, workload = $3, description = $4,
			walg_template = $5, postgres_template = $6,
			schedule_template = $7, retention_template = $8
		WHERE id = $1 AND builtin = false
	`
	if _, err := d.Pool.Exec(r.Context(), upd,
		id, body.Name, body.Workload, body.Description,
		walg, pg, schedule, retention,
	); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if d.Bus != nil {
		_ = d.Bus.Publish(r.Context(), events.Event{
			Type:    "config_profile.updated",
			Payload: map[string]any{"id": id, "name": body.Name},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": body.Name})
}

// DeleteProfile removes a custom profile. Built-ins are protected (403).
// Deletion is hard — there's no soft-delete column on config_profiles and
// no FK constraint that would orphan dependent rows (cluster policies
// snapshot the templates at apply time, not by id reference).
func (d *Deps) DeleteProfile(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if problem := d.requireProfileAdmin(actor); problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid profile id"))
		return
	}
	var existing struct {
		Builtin bool
		Name    string
	}
	if err := d.Pool.QueryRow(r.Context(),
		`SELECT builtin, name FROM config_profiles WHERE id = $1`, id,
	).Scan(&existing.Builtin, &existing.Name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apierr.Write(w, apierr.NotFound("profile not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if existing.Builtin {
		apierr.Write(w, apierr.Forbidden("built-in profiles cannot be deleted"))
		return
	}
	if _, err := d.Pool.Exec(r.Context(),
		`DELETE FROM config_profiles WHERE id = $1 AND builtin = false`, id,
	); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if d.Bus != nil {
		_ = d.Bus.Publish(r.Context(), events.Event{
			Type:    "config_profile.deleted",
			Payload: map[string]any{"id": id, "name": existing.Name},
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// EffectiveConfig returns the latest config snapshot the agent reported
// for a cluster — the actual wal-g env + postgresql.conf settings the
// primary is running with. Backs the UI's "WAL-G configuration" panel so
// it stops synthesizing values from the policy + storage backend (which
// drifted from reality whenever the host config wasn't a literal mirror
// of the policy template).
//
// Postgres settings ride in the agent's ConfigSnapshot frames. For
// snapshots taken by older agents (which shipped wal-g env only) we fall
// back to the primary agent's last DiscoveryReport settings — also
// agent-reported, already in the console DB — and persist them back onto
// the snapshot row so subsequent reads skip the lookup. No path here
// dials the managed host.
func (d *Deps) EffectiveConfig(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.LatestSnapshot(r.Context(), id)
	snapshotMissing := false
	if err != nil {
		if !errors.Is(err, pgbcadvisor.ErrNotFound) {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
		snapshotMissing = true
		out = &pgbcadvisor.EffectiveConfig{
			WalgEnv:          map[string]string{},
			PostgresSettings: map[string]string{},
		}
	}

	if len(out.PostgresSettings) == 0 {
		if disc := d.discoveryPGSettings(r.Context(), id); len(disc) > 0 {
			out.PostgresSettings = disc
			// Best-effort persist; only meaningful when a snapshot row
			// already exists. A failure here just means the next call
			// repeats the lookup — not worth surfacing.
			if !snapshotMissing {
				_ = d.Store.AttachPGSettings(r.Context(), id, out.PostgresSettings)
			}
		}
	}

	if snapshotMissing && len(out.PostgresSettings) == 0 && len(out.WalgEnv) == 0 {
		apierr.Write(w, apierr.NotFound("no configuration snapshot reported yet"))
		return
	}

	// The agent ships raw env values so its drift hash matches what's
	// actually running on the host; we redact secret-shaped keys at the
	// API boundary so they never reach the operator's browser.
	out.WalgEnv = redactSecrets(out.WalgEnv)
	writeJSON(w, http.StatusOK, out)
}

// discoveryPGSettings returns the primary agent's last DiscoveryReport
// pg_settings for a cluster (agent_discovery is fed by the gRPC discovery
// handler). Empty map when no primary has reported yet.
func (d *Deps) discoveryPGSettings(ctx context.Context, clusterID uuid.UUID) map[string]string {
	var raw []byte
	if err := d.Pool.QueryRow(ctx, `
		SELECT ad.pg_settings
		  FROM agent_discovery ad
		  JOIN agents a ON a.id = ad.agent_id
		 WHERE a.cluster_id = $1 AND a.role = 'primary' AND a.revoked_at IS NULL
		 ORDER BY ad.captured_at DESC LIMIT 1`, clusterID).Scan(&raw); err != nil {
		return nil
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// redactSecrets masks values for any env key whose name suggests a secret
// (matches the agent's `Config.Redact` heuristic so the wire format is
// consistent with the agent CLI's `config print --redact`).
func redactSecrets(env map[string]string) map[string]string {
	if env == nil {
		return env
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if v != "" && isSecretKey(k) {
			out[k] = "<redacted>"
		} else {
			out[k] = v
		}
	}
	return out
}

func isSecretKey(k string) bool {
	lk := strings.ToLower(k)
	return strings.Contains(lk, "secret") || strings.Contains(lk, "password") || strings.Contains(lk, "key")
}

// GetActive returns the cluster's active configuration row.
func (d *Deps) GetActive(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.GetActive(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcadvisor.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("no active configuration"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// History returns the cluster's recent configuration snapshots (newest
// first). It used to return a hardcoded empty list despite config_snapshots
// being continuously populated by the agents.
func (d *Deps) History(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.SnapshotHistory(r.Context(), id, 50)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// AdvisorRules returns the static catalogue of advisor rules — every
// (code, severity, title, description, impact, recommendation) tuple
// the engine knows how to evaluate. Backs the Findings help modal so
// operators can read the full rule book without triggering an audit.
func (d *Deps) AdvisorRules(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, pgbcadvisor.Rules())
}

// AuditTrigger builds an advisor Snapshot from the latest agent-reported
// configuration, runs every rule, and persists findings via the engine.
// Synchronous so the UI can re-fetch the findings list on the next render.
//
// The console used to dial the primary's PostgreSQL directly here — that
// required a console→host superuser DSN, which production refuses (the
// pgadmin guardrail). The data now comes from the agent: pg_settings ride
// in the periodic ConfigSnapshot (captured over the agent's local socket),
// archiver health in the DiscoveryReport-fed wal_archive_status row. We
// nudge the primary agent for a fresh snapshot first so the audit reflects
// the host as of "now", not the last 60s tick.
func (d *Deps) AuditTrigger(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	d.requestFreshSnapshot(r.Context(), id)
	snap, err := d.buildSnapshot(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.ServiceUnavailable("snapshot: "+err.Error()))
		return
	}
	if err := d.Engine.Evaluate(r.Context(), id, snap); err != nil {
		apierr.Write(w, apierr.InternalServerError("evaluate: "+err.Error()))
		return
	}
	out, err := d.Store.ListFindings(r.Context(), id, "", "")
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// requestFreshSnapshot asks the cluster's primary agent to push a
// ConfigSnapshot immediately and waits briefly for it to land. Best-effort
// by design: an offline agent, a missing dispatcher (tests) or a timeout
// all fall through to auditing the most recent stored snapshot — stale
// data with a captured_at the UI can show beats a hard failure.
func (d *Deps) requestFreshSnapshot(ctx context.Context, clusterID uuid.UUID) {
	if d.Dispatcher == nil {
		return
	}
	var agentID uuid.UUID
	if err := d.Pool.QueryRow(ctx, `
		SELECT id FROM agents
		 WHERE cluster_id = $1 AND role = 'primary' AND revoked_at IS NULL
		 ORDER BY enrolled_at DESC LIMIT 1`, clusterID).Scan(&agentID); err != nil {
		return
	}
	requested := time.Now().UTC()
	if err := d.Dispatcher.Enqueue(ctx, pgbcagents.Command{
		AgentID: agentID, Kind: "config.snapshot-request", Payload: map[string]any{},
	}); err != nil {
		return
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(400 * time.Millisecond):
		}
		latest, err := d.Store.LatestSnapshot(ctx, clusterID)
		if err == nil && !latest.CapturedAt.Before(requested) {
			return
		}
	}
}

// buildSnapshot assembles the advisor Snapshot from agent-reported data:
// the latest ConfigSnapshot row (wal-g env, pg_settings, wal-g version),
// the storage_backends row (bucket versioning / object lock — console
// state, not host state) and wal_archive_status.last_failed_at (fed by the
// agent's DiscoveryReport) for archiver health.
func (d *Deps) buildSnapshot(ctx context.Context, clusterID uuid.UUID) (pgbcadvisor.Snapshot, error) {
	var snap pgbcadvisor.Snapshot
	latest, err := d.Store.LatestSnapshot(ctx, clusterID)
	if err != nil {
		if errors.Is(err, pgbcadvisor.ErrNotFound) {
			return snap, errors.New("no agent configuration snapshot reported yet — check the cluster's primary agent is connected")
		}
		return snap, err
	}
	if len(latest.PostgresSettings) == 0 {
		return snap, errors.New("agent snapshot carries no pg_settings yet — the agent may still be completing its first discovery, or needs an update")
	}
	snap.PostgresSettings = toAnyMap(latest.PostgresSettings)
	snap.WalgEnv = toAnyMap(latest.WalgEnv)
	snap.WalgVersion = latest.WalgVersion

	// Bucket versioning + object lock from the cluster's storage backend —
	// console-side state the agent has no view of.
	const sb = `
		SELECT COALESCE(sb.versioning, false), COALESCE(sb.object_lock, false)
		  FROM clusters c
		  LEFT JOIN storage_backends sb ON sb.id = c.storage_backend_id
		 WHERE c.id = $1`
	var versioning, objectLock bool
	_ = d.Pool.QueryRow(ctx, sb, clusterID).Scan(&versioning, &objectLock)
	snap.WalgEnv["S3_VERSIONING"] = versioning
	snap.WalgEnv["S3_OBJECT_LOCK"] = objectLock

	var failedRecently bool
	_ = d.Pool.QueryRow(ctx, `
		SELECT COALESCE(last_failed_at > now() - INTERVAL '24 hours', false)
		  FROM wal_archive_status WHERE cluster_id = $1`, clusterID).Scan(&failedRecently)
	snap.ArchiverFailedRecently = failedRecently
	return snap, nil
}

// toAnyMap widens the snapshot store's map[string]string to the
// map[string]any the rule predicates consume.
func toAnyMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Propose accepts a profile + overrides and returns a diff + impact estimates.
// The math is conservative — we report the recommended values without
// computing detailed cost impact (deferred to BE-12 calibration).
func (d *Deps) Propose(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	var body struct {
		ProfileID *uuid.UUID     `json:"profileId"`
		Overrides map[string]any `json:"overrides"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	out := map[string]any{
		"clusterId": id,
		"profile":   body.ProfileID,
		"overrides": body.Overrides,
		"estimates": map[string]any{
			"durationConfidence": "medium",
			"sizeConfidence":     "medium",
			"costConfidence":     "low",
		},
	}
	writeJSON(w, http.StatusOK, out)
}

// DryRun would delegate config validation to the agent. It previously
// returned a hardcoded {"status":"ok"} — telling the operator the change
// validated cleanly without ever asking the agent. Until the agent round-trip
// is wired, fail honestly rather than fabricate an all-clear.
func (d *Deps) DryRun(w http.ResponseWriter, _ *http.Request) {
	apierr.Write(w, apierr.NotImplemented("config dry-run is not implemented; no validation was performed"))
}

// Apply previously audited "config.applied" and returned 202 while applying
// nothing — recording (and showing) a configuration change that never reached
// the cluster. Fail honestly with 501 instead of fabricating an applied
// change and a misleading audit entry.
func (d *Deps) Apply(w http.ResponseWriter, r *http.Request) {
	if _, problem := apimw.RequireActor(r.Context()); problem != nil {
		apierr.Write(w, problem)
		return
	}
	apierr.Write(w, apierr.NotImplemented("config apply is not implemented; no configuration was changed"))
}

// Rollback previously returned 202 without reactivating any prior version.
func (d *Deps) Rollback(w http.ResponseWriter, _ *http.Request) {
	apierr.Write(w, apierr.NotImplemented("config rollback is not implemented; no configuration was changed"))
}

// ListFindings filters by severity/status.
func (d *Deps) ListFindings(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.ListFindings(r.Context(), id, r.URL.Query().Get("severity"), r.URL.Query().Get("status"))
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// UpdateFinding handles ack/ignore.
func (d *Deps) UpdateFinding(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	cid, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	fid, err := uuid.Parse(chi.URLParam(r, "fid"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid finding id"))
		return
	}
	var body struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Store.UpdateFinding(r.Context(), cid, fid, body.Status, body.Note, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ListDrift returns drift events.
func (d *Deps) ListDrift(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.ListDrift(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ResolveDrift transitions a drift event.
func (d *Deps) ResolveDrift(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	cid, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	did, err := uuid.Parse(chi.URLParam(r, "did"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid drift id"))
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	out, err := d.Store.ResolveDrift(r.Context(), cid, did, body.Action, actor.UserID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Score returns the 0-100 health score with breakdown.
func (d *Deps) Score(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	score, breakdown, err := d.Engine.HealthScore(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"score": score, "breakdown": breakdown})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
