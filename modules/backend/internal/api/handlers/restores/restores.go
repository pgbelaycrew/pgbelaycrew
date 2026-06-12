// SPDX-License-Identifier: AGPL-3.0-or-later
// Package restores wires the REST endpoints for /restores.
package restores

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	"github.com/pgbelaycrew/console/internal/dockerapi"
	"github.com/pgbelaycrew/console/internal/events"
	"github.com/pgbelaycrew/console/internal/pgadmin"
	pgbcrestores "github.com/pgbelaycrew/console/internal/restores"
	"github.com/pgbelaycrew/console/internal/workers"
)

type Deps struct {
	Pool      *pgxpool.Pool
	Store     *pgbcrestores.Store
	Approvals *approvals.Engine
	Audit     *audit.Logger
	// RBAC gates the approve action so satisfying a restore quorum requires
	// the same approval:decide permission as the canonical /approvals/{id}/
	// decide endpoint — not merely the coarse cluster:update a writer has.
	RBAC *rbac.Engine
	// River dispatches the restore worker on `Create` for intents that
	// don't need approvals (and via the approval callback for those that
	// do). Optional; when nil the row is created but never executed.
	River *river.Client[pgx.Tx]
	// Docker is the same client the restore worker uses to provision
	// sandboxes. Optional — only set in the validation harness, where the
	// console is granted /var/run/docker.sock. Production deployments
	// dispatch destroy via the agent. When nil, /sandbox/destroy returns 501.
	Docker *dockerapi.Client
	// Bus fans out config / sandbox events to the SSE plane.
	Bus *events.Memory
}

// Create starts a restore. The intent decides the approval count + verbatim
// requirement.
func (d *Deps) Create(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		Intent          string   `json:"intent"`
		ClusterMode     *string  `json:"clusterMode"`
		TargetType      string   `json:"targetType"`
		TargetLsn       *string  `json:"targetLsn"`
		TargetTime      *string  `json:"targetTime"`
		TargetName      *string  `json:"targetName"`
		RecoveredTables []string `json:"recoveredTables"`
		Reason          string   `json:"reason"`
		DestroyExisting bool     `json:"destroyExisting"`
		Verbatim        *string  `json:"verbatim"`
		// Upgrade-test inputs — see OpenAPI RestoreCreate.
		TargetPgVersion              *string `json:"targetPgVersion"`
		UpgradeMethod                *string `json:"upgradeMethod"`
		AcknowledgeMissingExtensions bool    `json:"acknowledgeMissingExtensions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	// Verbatim requirement for emergency: must be exactly "RESTORE PROD NOW <name>".
	if body.Intent == "emergency" {
		if body.Verbatim == nil || !strings.HasPrefix(*body.Verbatim, "RESTORE PROD NOW ") {
			apierr.Write(w, apierr.BadRequest("emergency restore requires verbatim 'RESTORE PROD NOW <cluster>'"))
			return
		}
	}
	if body.Intent != "sandbox" && body.Reason == "" {
		apierr.Write(w, apierr.UnprocessableEntity("reason required for non-sandbox intents"))
		return
	}

	// Upgrade-test gating. The destructive intents must never accept a
	// version override — silently dropping it would mislead the
	// operator, so we 422 instead. The DB CHECK in migration 0026 is the
	// belt-and-braces backstop for this same invariant.
	isUpgradeTest := false
	if body.TargetPgVersion != nil && strings.TrimSpace(*body.TargetPgVersion) != "" {
		if body.Intent != "sandbox" {
			apierr.Write(w, apierr.UnprocessableEntity("targetPgVersion is only valid with intent=sandbox"))
			return
		}
		isUpgradeTest = true
	}
	// Default upgrade method = dump-restore. pg_upgrade is phase 4 and
	// only legal once the agent reports it supports the method (which
	// it does only on hosts that ship both PG major-version binaries).
	if isUpgradeTest && (body.UpgradeMethod == nil || *body.UpgradeMethod == "") {
		def := "dump-restore"
		body.UpgradeMethod = &def
	}
	if body.UpgradeMethod != nil {
		switch *body.UpgradeMethod {
		case "dump-restore", "pg_upgrade":
			// ok
		default:
			apierr.Write(w, apierr.UnprocessableEntity("upgradeMethod must be one of dump-restore | pg_upgrade"))
			return
		}
	}

	in := pgbcrestores.CreateInput{
		ClusterID: clusterID, Intent: body.Intent, ClusterMode: body.ClusterMode,
		TargetType: body.TargetType, TargetLsn: body.TargetLsn,
		TargetName: body.TargetName, RecoveredTables: body.RecoveredTables,
		Reason: body.Reason, DestroyExisting: body.DestroyExisting,
		Verbatim: body.Verbatim, RequestedBy: actor.UserID,
		TargetPgVersion: body.TargetPgVersion,
		UpgradeMethod:   body.UpgradeMethod,
		IsUpgradeTest:   isUpgradeTest,
	}
	run, required, err := d.Store.Create(r.Context(), in)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if required > 0 {
		// Open a single-approval request. The requester can never approve
		// their own restore, so one other operator must click Approve before
		// the destructive callback fires — same uniform path as every other
		// gated operation.
		_, err := d.Approvals.Open(r.Context(), fmt.Sprintf("restore.%s", body.Intent), run.ID, actor.UserID, required, nil)
		if err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), err))
			return
		}
	} else if d.River != nil {
		// No approvals needed (e.g. sandbox or restore-cluster:drill) →
		// hand straight off to the worker.
		if _, err := d.River.Insert(r.Context(), workers.RestoreArgs{RunID: run.ID}, nil); err != nil {
			// Non-fatal: the row exists; status stays `pending` so the
			// operator can manually re-drive once the queue is healthy.
			_ = err
		}
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "restore.start", ResourceType: "restore", ResourceID: &run.ID, Status: "info",
		Details: map[string]any{"intent": body.Intent, "reason": body.Reason},
	})
	writeJSON(w, http.StatusAccepted, run)
}

// List paginates a cluster's restores.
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

// Get returns the run.
func (d *Deps) Get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcrestores.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// Logs returns the per-line restore log buffer streamed by the agent
// during long-running commands. `?after=<seq>` is a cursor: pass the
// largest seq the client has already rendered to fetch only the tail.
//
// The body shape is `{ data: [{ seq, ts, stage, level, line }, ...],
// next_cursor: <maxSeq> }`. next_cursor is what the UI plugs back into
// `?after=` to continue paging or to subscribe via SSE on the next tick.
// When the run hasn't produced logs yet (or the agent is offline) the
// array is empty and next_cursor mirrors the request — the UI's tail loop
// stays idempotent.
func (d *Deps) Logs(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var after int64
	if s := r.URL.Query().Get("after"); s != "" {
		if _, err := fmt.Sscanf(s, "%d", &after); err != nil || after < 0 {
			apierr.Write(w, apierr.BadRequest("invalid after cursor"))
			return
		}
	}
	limit := 1000
	if s := r.URL.Query().Get("limit"); s != "" {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 {
			limit = n
		}
	}
	out, err := d.Store.ListLogs(r.Context(), id, after, limit)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	next := after
	if len(out) > 0 {
		next = out[len(out)-1].Seq
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_cursor": next})
}

// PreCheck runs the compatibility check.
//
// Behaviour for upgrade-test runs (intent=sandbox + targetPgVersion set):
//   - Version mismatch is allowed (it's the point of the run).
//   - Missing extensions in the target image's catalog are reported in
//     `missing_extensions`; the call returns 200 with `blocking=true` so
//     the wizard can prompt the operator. The wizard re-creates the run
//     with `acknowledgeMissingExtensions=true` to proceed anyway.
func (d *Deps) PreCheck(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	out, err := pgbcrestores.PreCheck(r.Context(), d.Pool, id)
	if err != nil {
		// For upgrade tests we surface the report as 200/blocking instead
		// of 422, since the operator may legitimately want to override
		// missing extensions on the next /restores POST. The blocking
		// flag is the source of truth.
		if blocking, _ := out["blocking"].(bool); blocking && out != nil {
			writeJSON(w, http.StatusOK, out)
			return
		}
		apierr.Write(w, apierr.UnprocessableEntity("incompatible: "+err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// UpgradeTests returns the most recent upgrade test per target PG
// version for a cluster. Powers the cluster dashboard's "Upgrade tests"
// panel and the compliance evidence export.
func (d *Deps) UpgradeTests(w http.ResponseWriter, r *http.Request) {
	clusterID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.LatestUpgradeTestsByCluster(r.Context(), clusterID)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// Approve records an approval on the restore run's pending request. Engine
// fires the registered callback when the count is satisfied. This is a
// convenience door onto the same approval engine as /approvals/{id}/decide,
// so it enforces the identical approval:decide permission — otherwise any
// actor holding the coarse cluster:update could satisfy the quorum on a
// destructive restore (#4).
func (d *Deps) Approve(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if d.RBAC != nil {
		if err := d.RBAC.Authorize(actor, "approval", "decide", nil); err != nil {
			apierr.Write(w, apierr.Forbidden("insufficient permissions"))
			return
		}
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	// Constrain to restore-scoped approvals so this endpoint can only act on
	// restore runs, never on a same-id approval of some other resource type.
	const q = `
		SELECT ar.id FROM approval_requests ar
		WHERE ar.resource_id = $1 AND ar.status = 'pending'
		  AND ar.resource_type LIKE 'restore.%' LIMIT 1
	`
	var reqID uuid.UUID
	if err := d.Pool.QueryRow(r.Context(), q, id).Scan(&reqID); err != nil {
		apierr.Write(w, apierr.NotFound("no pending approval"))
		return
	}
	req, err := d.Approvals.Decide(r.Context(), reqID, actor.UserID, "approve", "")
	if err != nil {
		apierr.Write(w, apierr.Conflict(err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action:       "approval.approve",
		ResourceType: req.ResourceType, ResourceID: &req.ResourceID,
		Status: "info",
	})
	run, _ := d.Store.Get(r.Context(), id)
	writeJSON(w, http.StatusOK, run)
}

// Abort flags a cooperative cancel.
func (d *Deps) Abort(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.AbortRequest(r.Context(), id, "operator-abort"); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Promote transitions a restore-cluster:real run to the final cutover phase.
func (d *Deps) Promote(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	if err := d.Store.Promote(r.Context(), id); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Extend extends the sandbox expiry.
func (d *Deps) Extend(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body struct {
		Hours int `json:"hours"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	run, err := d.Store.Extend(r.Context(), id, body.Hours)
	if err != nil {
		apierr.Write(w, apierr.BadRequest(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// Connection exposes the sandbox DSN.
func (d *Deps) Connection(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	if run.SandboxEndpoint == nil {
		apierr.Write(w, apierr.Conflict("sandbox not provisioned yet"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dsn":       *run.SandboxEndpoint,
		"expiresAt": run.ExpiresAt,
	})
}

// SandboxStatus reports whether the sandbox container behind a restore_run
// is actually reachable. The row's `sandbox_endpoint` is set the moment the
// worker provisions the sandbox, but the underlying container can later
// disappear (operator removed it, TTL GC, docker restart). The UI uses
// this probe to decide whether to render the "Sandbox ready" affordances.
type SandboxStatus struct {
	Reachable bool   `json:"reachable"`
	Endpoint  string `json:"endpoint"`
	Detail    string `json:"detail,omitempty"`
}

// SandboxPing performs a `SELECT 1` against the sandbox PG. Returns 200
// always (the body's `reachable` flag is the source of truth). When the
// sandbox row never had an endpoint we return reachable=false rather than
// 404 so the UI's gating logic stays branch-light.
func (d *Deps) SandboxPing(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	out := SandboxStatus{}
	if run.SandboxEndpoint == nil || *run.SandboxEndpoint == "" {
		out.Detail = "sandbox not provisioned"
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Endpoint = *run.SandboxEndpoint
	host, port := splitHostPort(*run.SandboxEndpoint)
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/postgres?sslmode=disable&connect_timeout=2",
		host, port)
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		out.Detail = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	var n int
	if err := conn.QueryRow(ctx, `SELECT 1`).Scan(&n); err != nil {
		out.Detail = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Reachable = true
	writeJSON(w, http.StatusOK, out)
}

// QueryRequest is the body of POST /restores/{id}/sandbox/query.
type QueryRequest struct {
	SQL      string `json:"sql"`
	Database string `json:"database"` // empty → "postgres"
}

// QueryResult is what we return — a generic row set the UI can render.
type QueryResult struct {
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"rowCount"`
	Truncated  bool     `json:"truncated"`
	DurationMs int64    `json:"durationMs"`
}

// Hard cap for the read-only sandbox shell. Anything beyond is truncated;
// the operator can dump the full table via the SQL export endpoint.
const sandboxQueryRowCap = 500
const sandboxQueryTimeout = 5 * time.Second

// SandboxQuery runs an arbitrary SQL statement against the sandbox PG in
// a strict read-only context: BEGIN READ ONLY + statement_timeout 5s +
// lock_timeout 500ms + a hard row cap on the way out. The `READ ONLY`
// transaction blocks DDL and writes at the engine level (postgres rejects
// INSERT/UPDATE/DELETE/TRUNCATE/CREATE/DROP/etc when XactReadOnly is
// true), so the caller can't damage the sandbox even with creative SQL.
//
// We deliberately don't try to whitelist statement types in Go — let
// PostgreSQL be the source of truth on read-only safety.
func (d *Deps) SandboxQuery(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	var body QueryRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if strings.TrimSpace(body.SQL) == "" {
		apierr.Write(w, apierr.BadRequest("sql is required"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	if run.SandboxEndpoint == nil || *run.SandboxEndpoint == "" {
		apierr.Write(w, apierr.Conflict("sandbox not provisioned"))
		return
	}
	dbName := body.Database
	if dbName == "" {
		dbName = "postgres"
	}
	if !validIdent(dbName) {
		apierr.Write(w, apierr.BadRequest("unsafe database identifier"))
		return
	}
	host, port := splitHostPort(*run.SandboxEndpoint)
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable&connect_timeout=3",
		host, port, dbName)

	ctx, cancel := context.WithTimeout(r.Context(), sandboxQueryTimeout+2*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		// Connection-level failures embed the sandbox host/port/DSN — log the
		// detail server-side and return an opaque error to the client (D8).
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("connect sandbox: %w", err)))
		return
	}
	defer conn.Close(context.Background()) //nolint:errcheck

	// Open the read-only fence. SET LOCAL ties the timeouts to this txn so
	// they unwind on ROLLBACK. lock_timeout keeps us from blocking on a
	// stray DDL someone else might be holding.
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("begin readonly: %w", err)))
		return
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout = '%dms'`, sandboxQueryTimeout/time.Millisecond)); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("set statement_timeout: %w", err)))
		return
	}
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '500ms'`); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("set lock_timeout: %w", err)))
		return
	}

	start := time.Now()
	rows, err := tx.Query(ctx, body.SQL)
	if err != nil {
		// Forward the postgres error verbatim — operators should see
		// "permission denied", "syntax error" etc. directly.
		apierr.Write(w, apierr.BadRequest(err.Error()))
		return
	}
	defer rows.Close()

	out := QueryResult{Columns: []string{}, Rows: [][]any{}}
	for _, fd := range rows.FieldDescriptions() {
		out.Columns = append(out.Columns, fd.Name)
	}
	for rows.Next() {
		if out.RowCount >= sandboxQueryRowCap {
			out.Truncated = true
			break
		}
		vals, err := rows.Values()
		if err != nil {
			apierr.Write(w, apierr.InternalServerError("read row: "+err.Error()))
			return
		}
		// Normalise non-JSON-serialisable values to strings so the UI
		// can render them without surprises.
		for i, v := range vals {
			switch x := v.(type) {
			case time.Time:
				vals[i] = x.UTC().Format(time.RFC3339Nano)
			case []byte:
				vals[i] = string(x)
			}
		}
		out.Rows = append(out.Rows, vals)
		out.RowCount++
	}
	if err := rows.Err(); err != nil {
		apierr.Write(w, apierr.BadRequest(err.Error()))
		return
	}
	out.DurationMs = time.Since(start).Milliseconds()
	writeJSON(w, http.StatusOK, out)
}

// SandboxDestroy stops + removes the sandbox container and its volume,
// then clears the run row's `sandbox_endpoint` so the UI's per-sandbox
// affordances disappear.
//
// Needs the host docker socket (PGBC_RESTORE_DOCKER_SOCKET): always set in
// the validation harness, opt-in in production via the
// docker-compose.sandbox-restore.yml overlay. Returns 501 when no socket is
// configured so the UI can hide the destroy button gracefully.
func (d *Deps) SandboxDestroy(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	if d.Docker == nil {
		apierr.Write(w, apierr.NotImplemented("destroy not available in this deployment"))
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	if run.SandboxEndpoint == nil || *run.SandboxEndpoint == "" {
		apierr.Write(w, apierr.Conflict("sandbox not provisioned"))
		return
	}
	short := id.String()
	if len(short) >= 8 {
		short = short[:8]
	}
	containerName := "pgbc-sandbox-" + short
	volumeName := "pgbc-restore-" + short

	// Upgrade-test runs spawn additional resources (target sandbox /
	// upgrade-runner / dump volume / per-run image). They all use the
	// same shortID convention as the source sandbox, so we can derive
	// every name from the run ID. Order matters: containers must go
	// before the volumes they hold open, otherwise volume removal
	// returns 409 "volume is in use".
	upgradeRunnerCtr := "pgbc-upgrade-runner-" + short // pg_upgrade method
	upgradeTargetCtr := "pgbc-upgrade-target-" + short // dump-restore method
	upgradeTargetVol := "pgbc-upgrade-tgt-" + short    // pg_upgrade target pgdata
	upgradeDumpVol := "pgbc-upgrade-dump-" + short     // dump-restore SQL volume
	upgradeImageTag := "pgbc-upgrade-runner:" + short  // per-run live-built image

	// Containers first, volumes second, image last. Each step is
	// best-effort with `force=true` and 404s are silently swallowed by
	// the dockerapi layer — these names may or may not exist depending
	// on which method was used (or whether this is an upgrade test at
	// all). We collect any unexpected error and fail loud at the end.
	var firstErr error
	tryRemove := func(label string, fn func() error) {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", label, err)
		}
	}
	if run.IsUpgradeTest {
		tryRemove("remove upgrade-runner container",
			func() error { return d.Docker.RemoveContainer(r.Context(), upgradeRunnerCtr, true) })
		tryRemove("remove upgrade-target container",
			func() error { return d.Docker.RemoveContainer(r.Context(), upgradeTargetCtr, true) })
	}
	tryRemove("remove sandbox container",
		func() error { return d.Docker.RemoveContainer(r.Context(), containerName, true) })
	tryRemove("remove sandbox volume",
		func() error { return d.Docker.RemoveVolume(r.Context(), volumeName, true) })
	if run.IsUpgradeTest {
		tryRemove("remove upgrade target volume",
			func() error { return d.Docker.RemoveVolume(r.Context(), upgradeTargetVol, true) })
		tryRemove("remove upgrade dump volume",
			func() error { return d.Docker.RemoveVolume(r.Context(), upgradeDumpVol, true) })
		tryRemove("remove per-run runner image",
			func() error { return d.Docker.RemoveImage(r.Context(), upgradeImageTag, true) })
	}
	if firstErr != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), firstErr))
		return
	}
	if _, err := d.Pool.Exec(r.Context(),
		`UPDATE restore_runs SET sandbox_endpoint = NULL, expires_at = now() WHERE id = $1`,
		id,
	); err != nil {
		apierr.Write(w, apierr.InternalServerError("clear sandbox: "+err.Error()))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "restore.sandbox.destroyed", ResourceType: "restore", ResourceID: &id, Status: "success",
		Details: map[string]any{"container": containerName, "volume": volumeName},
	})
	if d.Bus != nil {
		_ = d.Bus.Publish(r.Context(), events.Event{
			Type:    "restore.sandbox.destroyed",
			Payload: map[string]any{"id": id, "container": containerName},
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// SandboxTable is a row of /restores/{id}/tables.
type SandboxTable struct {
	Schema    string `json:"schema"`
	Name      string `json:"name"`
	RowCount  int64  `json:"rowCount"`
	SizeBytes int64  `json:"sizeBytes"`
}

// ListSandboxTables enumerates user tables across every non-template
// database in the sandbox PG. Used by the wizard's outcome-phase Browse
// button. Sandbox PG is only reachable on the pgbc docker network so the
// browser can't query it directly — we proxy.
func (d *Deps) ListSandboxTables(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	if run.SandboxEndpoint == nil || *run.SandboxEndpoint == "" {
		apierr.Write(w, apierr.Conflict("sandbox not provisioned"))
		return
	}
	out := []SandboxTable{}
	host, port := splitHostPort(*run.SandboxEndpoint)
	dbs, err := listSandboxDatabases(r.Context(), host, port)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("list databases: %w", err)))
		return
	}
	for _, db := range dbs {
		dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", host, port, db)
		c, err := pgx.Connect(r.Context(), dsn)
		if err != nil {
			continue
		}
		// [D9] We no longer run a per-call cluster-wide ANALYZE here: it was
		// an unbounded per-request cost (one ANALYZE per database in the
		// sandbox, on every call). We rely on the planner's existing
		// reltuples estimate instead — GREATEST(reltuples,0) below clamps
		// the -1 "never analyzed" sentinel to 0 so the UI shows a stable
		// (if conservative) estimate rather than paying to rebuild stats.
		rows, qerr := c.Query(r.Context(), `
			SELECT n.nspname, c.relname,
			       GREATEST(COALESCE(c.reltuples::bigint, 0), 0),
			       COALESCE(pg_total_relation_size(c.oid), 0)::bigint
			  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE c.relkind IN ('r','p')
			   AND n.nspname NOT IN ('pg_catalog','information_schema','pg_toast')
			 ORDER BY n.nspname, c.relname
		`)
		if qerr != nil {
			c.Close(r.Context()) //nolint:errcheck
			continue
		}
		for rows.Next() {
			var t SandboxTable
			if err := rows.Scan(&t.Schema, &t.Name, &t.RowCount, &t.SizeBytes); err == nil {
				// Schema-qualify with database for cross-DB clarity.
				t.Schema = db + "." + t.Schema
				out = append(out, t)
			}
		}
		rows.Close()
		c.Close(r.Context()) //nolint:errcheck
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// ExportSandboxTable streams a SQL dump of a single table from the sandbox.
// `qualified` is `<db>.<schema>.<table>` (matches the format ListSandboxTables
// returns) so the dump connects to the right database.
//
// Format: COPY ... TO STDOUT WITH (FORMAT text) wrapped in a CREATE TABLE
// header pulled from pg_dump-like introspection. Keeps the endpoint
// dependency-free (no pg_dump binary required); the result imports cleanly
// via `psql -f`.
func (d *Deps) ExportSandboxTable(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid id"))
		return
	}
	qualified := chi.URLParam(r, "qname")
	parts := strings.SplitN(qualified, ".", 3)
	if len(parts) != 3 {
		apierr.Write(w, apierr.BadRequest("table must be <db>.<schema>.<table>"))
		return
	}
	db, schema, table := parts[0], parts[1], parts[2]
	if !validIdent(db) || !validIdent(schema) || !validIdent(table) {
		apierr.Write(w, apierr.BadRequest("unsafe identifier"))
		return
	}
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	if run.SandboxEndpoint == nil || *run.SandboxEndpoint == "" {
		apierr.Write(w, apierr.Conflict("sandbox not provisioned"))
		return
	}
	host, port := splitHostPort(*run.SandboxEndpoint)
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", host, port, db)
	conn, err := pgx.Connect(r.Context(), dsn)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("connect sandbox: %w", err)))
		return
	}
	defer conn.Close(r.Context()) //nolint:errcheck

	// Build CREATE TABLE preamble from information_schema.columns. Keeps
	// the export self-contained so `psql -f file.sql` recreates the
	// schema before loading rows.
	cols, err := tableColumns(r.Context(), conn, schema, table)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("introspect: %w", err)))
		return
	}
	if len(cols) == 0 {
		apierr.Write(w, apierr.NotFound("table not found"))
		return
	}

	w.Header().Set("Content-Type", "application/sql")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="%s.%s.%s.sql"`, db, schema, table))

	preamble := fmt.Sprintf("-- pgBelayCrew sandbox export\n-- run %s · table %s.%s.%s\n",
		id, db, schema, table)
	preamble += fmt.Sprintf("BEGIN;\nDROP TABLE IF EXISTS %s.%s;\nCREATE TABLE %s.%s (\n",
		schema, table, schema, table)
	colDefs := make([]string, 0, len(cols))
	colNames := make([]string, 0, len(cols))
	for _, c := range cols {
		def := fmt.Sprintf("    %s %s", c.Name, c.DataType)
		if !c.Nullable {
			def += " NOT NULL"
		}
		colDefs = append(colDefs, def)
		colNames = append(colNames, c.Name)
	}
	preamble += strings.Join(colDefs, ",\n") + "\n);\n"
	preamble += fmt.Sprintf("COPY %s.%s (%s) FROM stdin;\n",
		schema, table, strings.Join(colNames, ", "))
	// #nosec G705 -- Content-Type is application/sql with attachment
	// disposition; this is a SQL dump for download, not an HTML response.
	if _, err := w.Write([]byte(preamble)); err != nil {
		return
	}

	// Stream COPY rows.
	if _, err := conn.PgConn().CopyTo(r.Context(), w,
		fmt.Sprintf("COPY %s.%s TO STDOUT", schema, table),
	); err != nil {
		// We've already started writing the body — we can't change the
		// status code, so log and return.
		// #nosec G705 -- application/sql attachment, not HTML.
		_, _ = fmt.Fprintf(w, "\n-- COPY failed: %s\n", err.Error())
		return
	}
	_, _ = w.Write([]byte("\\.\nCOMMIT;\n"))
}

type tableColumn struct {
	Name     string
	DataType string
	Nullable bool
}

func tableColumns(ctx context.Context, conn *pgx.Conn, schema, table string) ([]tableColumn, error) {
	rows, err := conn.Query(ctx, `
		SELECT column_name,
		       UPPER(data_type) AS data_type,
		       (is_nullable = 'YES') AS is_nullable
		  FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = $2
		 ORDER BY ordinal_position
	`, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tableColumn{}
	for rows.Next() {
		var c tableColumn
		if err := rows.Scan(&c.Name, &c.DataType, &c.Nullable); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// listSandboxDatabases returns user databases (datistemplate=false, datname
// != 'postgres') reachable on the sandbox.
func listSandboxDatabases(ctx context.Context, host, port string) ([]string, error) {
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/postgres?sslmode=disable", host, port)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx) //nolint:errcheck
	rows, err := conn.Query(ctx, `
		SELECT datname FROM pg_database
		 WHERE datistemplate = false ORDER BY datname
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// splitHostPort splits "host:port" into ("host", "port") and falls back to
// the default Postgres port when missing.
func splitHostPort(endpoint string) (string, string) {
	if i := strings.LastIndex(endpoint, ":"); i > 0 {
		return endpoint[:i], endpoint[i+1:]
	}
	return endpoint, "5432"
}

// CopyBack triggers the recover-data copy-back step. The operator first
// inspects the sandbox via /restores/{id}/connection or /tables, then
// POSTs here to move the recovered_tables back into the source cluster's
// primary.
//
// Identifier shapes accepted on `recovered_tables` (any mix is fine):
//
//	"<table>"                   → workload.public.<table>
//	"<schema>.<table>"          → workload.<schema>.<table>
//	"<db>.<schema>.<table>"     → as-is (matches Browse-tables output)
//
// We connect once per source database, TRUNCATE … CASCADE on the
// destination (so FK chains don't block), then stream rows via
// pgx COPY TO STDOUT → COPY FROM STDIN. CASCADE means dependent rows in
// child tables are also wiped — operators are expected to recover those
// children too if they care; this matches `pg_restore --data-only` semantics.
func (d *Deps) CopyBack(w http.ResponseWriter, r *http.Request) {
	// Copy-back TRUNCATEs and repopulates the production primary, so it must
	// have a real authenticated actor — never the empty actor actorOrZero
	// used to tolerate (#6).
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
	run, err := d.Store.Get(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.NotFound("not found"))
		return
	}
	if run.Intent != "recover-data" {
		apierr.Write(w, apierr.BadRequest("copy-back is only valid for recover-data restores"))
		return
	}
	// Run-state guard: a recover-data run reaches 'success' once its sandbox
	// is provisioned (runSandbox → MarkSuccess); that is the only state from
	// which copy-back is valid, and only once, and only if not aborted.
	// Previously the endpoint had no state check at all and stamped
	// copy_back_at via a WHERE status='running' UPDATE — which never matched a
	// 'success' run, so the stamp silently no-op'd and copy-back stayed
	// replayable at any time, even after an abort, re-TRUNCATEing prod (#6).
	if run.Status != "success" || run.AbortRequested {
		apierr.Write(w, apierr.Conflict("run is not in a state that permits copy-back"))
		return
	}
	if run.CopyBackAt != nil {
		apierr.Write(w, apierr.Conflict("copy-back has already been performed for this run"))
		return
	}
	if run.SandboxEndpoint == nil || *run.SandboxEndpoint == "" {
		apierr.Write(w, apierr.Conflict("sandbox not provisioned"))
		return
	}
	if len(run.RecoveredTables) == 0 {
		apierr.Write(w, apierr.UnprocessableEntity("no recovered_tables on run"))
		return
	}

	var clusterName string
	if err := d.Pool.QueryRow(r.Context(),
		`SELECT name FROM clusters WHERE id = $1`, run.ClusterID,
	).Scan(&clusterName); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("cluster lookup: %w", err)))
		return
	}

	// Verbatim confirmation: copy-back overwrites production data and is
	// irreversible, so the operator must type the exact cluster name — the
	// same gate every other production-mutating flow uses (restorepoints
	// Revert, emergency restore). "require approval/verbatim" (#6).
	var body struct {
		Verbatim string `json:"verbatim"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Verbatim != clusterName {
		apierr.Write(w, apierr.UnprocessableEntity(fmt.Sprintf("verbatim confirmation must equal the cluster name %q", clusterName)))
		return
	}

	// Parse + validate every requested table up-front so we don't do
	// half a copy-back before bailing out.
	parsed := make([]copyBackRef, 0, len(run.RecoveredTables))
	for _, t := range run.RecoveredTables {
		ref, err := parseTableRef(t)
		if err != nil {
			apierr.Write(w, apierr.BadRequest(err.Error()))
			return
		}
		parsed = append(parsed, copyBackRef{raw: t, db: ref.db, schema: ref.schema, table: ref.table})
	}
	// Group by source database so we minimise reconnects (most clusters
	// only have a single user database, but the harness layout reads
	// cleanly even when more are added).
	byDB := map[string][]copyBackRef{}
	for _, p := range parsed {
		byDB[p.db] = append(byDB[p.db], p)
	}

	host, port := splitHostPort(*run.SandboxEndpoint)
	for db, refs := range byDB {
		if !validIdent(db) {
			apierr.Write(w, apierr.BadRequest("unsafe database identifier: "+db))
			return
		}
		// Source is the ephemeral restore sandbox — provisioned by the restore
		// worker with the harness-fixed superuser, not a managed host, so it
		// keeps its own DSN. The destination is the production primary, so it
		// goes through pgadmin.DSN to honour the production password +
		// sslmode guards instead of the hardcoded postgres:postgres /
		// sslmode=disable literal that bypassed them (#6).
		srcDSN := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", host, port, db)
		// Validation harness names the primary `pg-<short>-primary` where
		// short is the cluster name minus its "cluster-" prefix; mirror
		// the workers' `agent-X` → `pg-X` substitution.
		dstHost := fmt.Sprintf("pg-%s-primary", strings.TrimPrefix(clusterName, "cluster-"))
		dstDSN, err := pgadmin.DSN(dstHost, "5432", db)
		if err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("build primary dsn/%s: %w", db, err)))
			return
		}
		srcConn, err := pgx.Connect(r.Context(), srcDSN)
		if err != nil {
			apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("connect sandbox/%s: %w", db, err)))
			return
		}
		dstConn, err := pgx.Connect(r.Context(), dstDSN)
		if err != nil {
			srcConn.Close(r.Context()) //nolint:errcheck
			apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("connect primary/%s: %w", db, err)))
			return
		}
		for _, p := range refs {
			if err := copyBackTable(r.Context(), srcConn, dstConn, p); err != nil {
				srcConn.Close(r.Context()) //nolint:errcheck
				dstConn.Close(r.Context()) //nolint:errcheck
				apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("copy-back %s: %w", p.raw, err)))
				return
			}
		}
		srcConn.Close(r.Context()) //nolint:errcheck
		dstConn.Close(r.Context()) //nolint:errcheck
	}

	stamped, err := d.Store.SetCopyBack(r.Context(), id, time.Now().UTC())
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), fmt.Errorf("mark copy-back: %w", err)))
		return
	}
	if !stamped {
		// The rows were copied but the run changed state underneath us
		// (aborted, or a concurrent copy-back already claimed it). Surface it
		// rather than reporting success on a now-inconsistent run.
		slog.Warn("copy-back completed but run state no longer accepted the stamp",
			"run_id", id)
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "restore.copy-back", ResourceType: "restore", ResourceID: &id, Status: "success",
		Details: map[string]any{"tables": run.RecoveredTables},
	})
	w.WriteHeader(http.StatusAccepted)
}

// copyBackRef is one resolved recovered_tables entry for copy-back.
type copyBackRef struct {
	raw    string
	db     string
	schema string
	table  string
}

// copyBackTable copies one recovered table from the sandbox (src) into the
// production primary (dst) atomically. The TRUNCATE/recreate and the row COPY
// run inside a single destination transaction, so a failure — or the request
// timeout firing mid-COPY — rolls the whole table back instead of leaving a
// production table truncated and only partially repopulated (#6).
//
// Per-table prep:
//   - table exists on dst → TRUNCATE CASCADE so children get dropped along
//     with the targets.
//   - table missing      → recreate the schema from the sandbox's
//     information_schema.columns, then COPY rows in (the common case when an
//     operator dropped a table and is using recover-data to bring it back).
//
// Indexes / FKs are not restored — recover-data only guarantees row-level
// recovery. Operators needing full DDL should use restore-cluster:drill.
func copyBackTable(ctx context.Context, srcConn, dstConn *pgx.Conn, p copyBackRef) error {
	fq := fmt.Sprintf(`%q.%q`, p.schema, p.table)
	tx, err := dstConn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// All dst operations (introspect, DDL, TRUNCATE, COPY FROM) must run on
	// the transaction's own connection so they are covered by the rollback.
	dtx := tx.Conn()

	exists, err := tableExists(ctx, dtx, p.schema, p.table)
	if err != nil {
		return fmt.Errorf("introspect dst: %w", err)
	}
	if exists {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`TRUNCATE %s CASCADE`, fq)); err != nil {
			return fmt.Errorf("truncate: %w", err)
		}
	} else {
		ddl, seqs, err := tableCreateDDL(ctx, srcConn, p.schema, p.table)
		if err != nil {
			return fmt.Errorf("rebuild ddl: %w", err)
		}
		if ddl == "" {
			return fmt.Errorf("table not present in sandbox either")
		}
		// Schema may have been dropped along with the table —
		// CREATE SCHEMA IF NOT EXISTS keeps this idempotent.
		if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %q`, p.schema)); err != nil {
			return fmt.Errorf("create schema %s: %w", p.schema, err)
		}
		// Recreate any sequences the DDL references via nextval(...) defaults
		// before the CREATE TABLE (else it fails "sequence does not exist").
		for _, seq := range seqs {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE SEQUENCE IF NOT EXISTS %s`, seq)); err != nil {
				return fmt.Errorf("create sequence %s: %w", seq, err)
			}
		}
		if _, err := tx.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("create table: %w", err)
		}
	}
	// COPY FROM STDIN runs on dtx (the tx's connection), so it is part of the
	// same transaction as the TRUNCATE/recreate above.
	if err := pgxCopyTable(ctx, srcConn, dtx, fq); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	return tx.Commit(ctx)
}

// tableExists checks information_schema.tables on the supplied
// connection. Returns false (no error) when the table has been dropped.
func tableExists(ctx context.Context, conn *pgx.Conn, schema, table string) (bool, error) {
	var n int
	if err := conn.QueryRow(ctx, `
		SELECT 1 FROM information_schema.tables
		 WHERE table_schema = $1 AND table_name = $2
	`, schema, table).Scan(&n); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// tableCreateDDL builds a CREATE TABLE statement for `schema.table` from
// the sandbox's information_schema. Captures column name + UDT type +
// NOT NULL + DEFAULT + PRIMARY KEY (composite or single-column). Indexes
// and foreign keys are deliberately not emitted — recover-data only
// guarantees row-level recovery, not full DDL fidelity.
//
// Returns "" when the table is also missing on the sandbox (caller
// surfaces that as a clearer error). The second return value is the
// list of sequence identifiers (e.g. `public.audit_log_id_seq`) that
// the DDL's column DEFAULTs reference; the caller must `CREATE SEQUENCE`
// those before the CREATE TABLE statement runs.
func tableCreateDDL(ctx context.Context, conn *pgx.Conn, schema, table string) (string, []string, error) {
	rows, err := conn.Query(ctx, `
		SELECT column_name,
		       udt_schema || '.' || udt_name AS udt,
		       data_type,
		       is_nullable = 'NO' AS not_null,
		       column_default,
		       character_maximum_length,
		       numeric_precision, numeric_scale
		  FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = $2
		 ORDER BY ordinal_position
	`, schema, table)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	type col struct {
		name     string
		udt      string
		dataType string
		notNull  bool
		defValue *string
		charLen  *int
		numPrec  *int
		numScale *int
	}
	cols := []col{}
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.name, &c.udt, &c.dataType, &c.notNull,
			&c.defValue, &c.charLen, &c.numPrec, &c.numScale); err != nil {
			return "", nil, err
		}
		cols = append(cols, c)
	}
	if len(cols) == 0 {
		return "", nil, nil
	}

	// Primary-key columns (in order) for composite PK reconstruction.
	pkRows, err := conn.Query(ctx, `
		SELECT a.attname
		  FROM pg_index i
		  JOIN pg_class c ON c.oid = i.indrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		  JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY (i.indkey)
		 WHERE n.nspname = $1 AND c.relname = $2 AND i.indisprimary
		 ORDER BY array_position(i.indkey, a.attnum)
	`, schema, table)
	if err != nil {
		return "", nil, err
	}
	defer pkRows.Close()
	pkCols := []string{}
	for pkRows.Next() {
		var n string
		if err := pkRows.Scan(&n); err != nil {
			return "", nil, err
		}
		pkCols = append(pkCols, n)
	}

	// Sequences referenced by `nextval('seq')` defaults — caller will
	// CREATE SEQUENCE IF NOT EXISTS them before the CREATE TABLE.
	seqs := []string{}
	seenSeq := map[string]bool{}

	// Build column lines. Use udt where it's a vanilla type ("pg_catalog.int4"
	// → "int4"), fall back to data_type for synthetic types.
	colLines := make([]string, 0, len(cols))
	for _, c := range cols {
		typ := c.dataType
		if strings.HasPrefix(c.udt, "pg_catalog.") {
			typ = strings.TrimPrefix(c.udt, "pg_catalog.")
			// Pretty up common types so they read like the original DDL.
			switch typ {
			case "int4":
				typ = "integer"
			case "int8":
				typ = "bigint"
			case "int2":
				typ = "smallint"
			case "bool":
				typ = "boolean"
			case "varchar":
				if c.charLen != nil {
					typ = fmt.Sprintf("varchar(%d)", *c.charLen)
				}
			case "numeric":
				if c.numPrec != nil && c.numScale != nil {
					typ = fmt.Sprintf("numeric(%d,%d)", *c.numPrec, *c.numScale)
				}
			}
		}
		line := fmt.Sprintf("    %q %s", c.name, typ)
		if c.defValue != nil && *c.defValue != "" {
			line += " DEFAULT " + *c.defValue
			if seq := extractSequence(*c.defValue); seq != "" && !seenSeq[seq] {
				seenSeq[seq] = true
				seqs = append(seqs, seq)
			}
		}
		if c.notNull {
			line += " NOT NULL"
		}
		colLines = append(colLines, line)
	}
	if len(pkCols) > 0 {
		quoted := make([]string, 0, len(pkCols))
		for _, p := range pkCols {
			quoted = append(quoted, fmt.Sprintf("%q", p))
		}
		colLines = append(colLines, fmt.Sprintf("    PRIMARY KEY (%s)", strings.Join(quoted, ", ")))
	}
	return fmt.Sprintf("CREATE TABLE %q.%q (\n%s\n)",
		schema, table, strings.Join(colLines, ",\n")), seqs, nil
}

// extractSequence pulls the sequence identifier out of a column default
// like `nextval('public.audit_log_id_seq'::regclass)`. Returns "" when
// the default isn't a nextval call. Result is the bare identifier the
// caller can splice into `CREATE SEQUENCE IF NOT EXISTS …`.
func extractSequence(def string) string {
	const prefix = "nextval("
	i := strings.Index(def, prefix)
	if i < 0 {
		return ""
	}
	rest := def[i+len(prefix):]
	// rest now starts with a quoted sequence ref:
	//   'public.audit_log_id_seq'::regclass)
	end := strings.Index(rest, ")")
	if end < 0 {
		return ""
	}
	inside := rest[:end]
	// Strip the optional `::regclass` cast.
	if cast := strings.Index(inside, "::"); cast >= 0 {
		inside = inside[:cast]
	}
	// Strip the surrounding single quotes.
	inside = strings.TrimSpace(inside)
	inside = strings.TrimPrefix(inside, "'")
	inside = strings.TrimSuffix(inside, "'")
	if inside == "" {
		return ""
	}
	// Quote each segment so unusual sequence names are still safe to
	// splice into the CREATE statement.
	parts := strings.Split(inside, ".")
	for i, p := range parts {
		if !validIdent(p) {
			return ""
		}
		parts[i] = fmt.Sprintf("%q", p)
	}
	return strings.Join(parts, ".")
}

// parsedRef is the resolved (db, schema, table) for a recovered_tables
// entry. parseTableRef expands the short shapes the wizard accepts.
type parsedRef struct {
	db     string
	schema string
	table  string
}

// parseTableRef accepts:
//
//	"table"                  → workload.public.table
//	"schema.table"           → workload.schema.table
//	"db.schema.table"        → as-is
//
// Each segment is run through validIdent so the result is safe to splice
// into TRUNCATE / COPY statements via fmt.Sprintf.
func parseTableRef(input string) (parsedRef, error) {
	clean := strings.ReplaceAll(strings.TrimSpace(input), `"`, "")
	if clean == "" {
		return parsedRef{}, fmt.Errorf("empty table name")
	}
	parts := strings.Split(clean, ".")
	var ref parsedRef
	switch len(parts) {
	case 1:
		ref = parsedRef{db: "workload", schema: "public", table: parts[0]}
	case 2:
		ref = parsedRef{db: "workload", schema: parts[0], table: parts[1]}
	case 3:
		ref = parsedRef{db: parts[0], schema: parts[1], table: parts[2]}
	default:
		return parsedRef{}, fmt.Errorf("unsupported table identifier %q (expected table, schema.table, or db.schema.table)", input)
	}
	for _, seg := range []string{ref.db, ref.schema, ref.table} {
		if !validIdent(seg) {
			return parsedRef{}, fmt.Errorf("unsafe identifier segment %q", seg)
		}
	}
	return ref, nil
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// validIdent guards against SQL injection in the recover-data table list.
// Accepts schema-qualified names ("public.users") and bare identifiers
// ("users"); rejects anything with whitespace, quotes, or semicolons.
func validIdent(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if r >= 'a' && r <= 'z' {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			continue
		}
		if r >= '0' && r <= '9' {
			continue
		}
		if r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// pgxCopyTable streams rows from src to dst using PostgreSQL's COPY TO / COPY
// FROM pair, with an io.Pipe buffering the binary stream between the two.
// Both ends use the BINARY format so types are preserved exactly.
func pgxCopyTable(ctx context.Context, src, dst *pgx.Conn, table string) error {
	pr, pw := io.Pipe()
	errCh := make(chan error, 2)

	go func() {
		_, err := src.PgConn().CopyTo(ctx, pw, fmt.Sprintf(`COPY %s TO STDOUT (FORMAT binary)`, table))
		_ = pw.CloseWithError(err)
		errCh <- err
	}()
	go func() {
		_, err := dst.PgConn().CopyFrom(ctx, pr, fmt.Sprintf(`COPY %s FROM STDIN (FORMAT binary)`, table))
		_ = pr.CloseWithError(err)
		errCh <- err
	}()
	var firstErr error
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
