// SPDX-License-Identifier: AGPL-3.0-or-later
// Package agents wires the agent REST endpoints (revoke, list-by-cluster,
// discovery snapshot, force-discover).
package agents

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	pgbcagents "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/api/apierr"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	"github.com/pgbelaycrew/console/internal/auth/pki"
)

type Deps struct {
	Store            *pgbcagents.Store
	Dispatcher       *pgbcagents.Dispatcher
	CA               *pki.Holder
	EnrollmentTokens *pki.EnrollmentTokenManager
	Audit            *audit.Logger
}

// caOrSealed pulls the live CA out of the holder. Returns nil after
// writing 503 when the system is sealed (CA not yet loaded).
func (d *Deps) caOrSealed(w http.ResponseWriter) *pki.CA {
	if d.CA == nil {
		apierr.Write(w, apierr.ServiceUnavailable("CA not configured"))
		return nil
	}
	ca := d.CA.Get()
	if ca == nil {
		apierr.Write(w, apierr.ServiceUnavailable("CA not yet loaded; system is sealed"))
		return nil
	}
	return ca
}

// Enroll handles POST /api/v1/agents/enroll — the bootstrap endpoint the
// agent calls with its one-shot token. Authentication on this route is
// the token itself (auth middleware bypasses the path).
//
// On success: a fresh client certificate is issued, an `agents` row is
// created, and the agent receives its cert + key + the CA cert.
func (d *Deps) Enroll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token     string `json:"token"`
		Hostname  string `json:"hostname"`
		MachineID string `json:"machineId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		body.Token == "" || body.Hostname == "" {
		apierr.Write(w, apierr.BadRequest("token and hostname required"))
		return
	}

	ca := d.caOrSealed(w)
	if ca == nil {
		return
	}

	clusterID, err := d.EnrollmentTokens.Consume(r.Context(), body.Token)
	if err != nil {
		apierr.Write(w, apierr.Unauthorized(err.Error()))
		return
	}

	// Mint the cert first (we need its fingerprint to insert the agent row).
	certPEM, keyPEM, fingerprint, err := ca.IssueAgentCert(r.Context(), nil, body.Hostname)
	if err != nil {
		apierr.Write(w, apierr.InternalServerError("issue cert: "+err.Error()))
		return
	}

	// `role`: the schema only knows `primary` / `replica`. D7 — never
	// derive `primary` from the self-reported hostname: a token holder
	// could otherwise enroll as the cluster's primary (the discovery/DSN
	// target) just by naming its host accordingly. Default to `replica`
	// (the least-privileged role) and let the agent's authenticated
	// discovery report reconcile the real role.
	role := "replica"
	// Re-enroll path: any prior live row matching this physical host
	// (by machine_id when present, hostname always) is stale — the new
	// cert just superseded it. Revoking the agents row keeps workers'
	// "latest primary by enrolled_at WHERE revoked_at IS NULL" lookup
	// honest; revoking the underlying CA cert means the lingering
	// keypair on the old machine can no longer reconnect to the console
	// even if its filesystem isn't cleaned up.
	priorFingerprints, err := d.Store.RevokePriorEnrollments(r.Context(), clusterID, body.Hostname, body.MachineID)
	if err != nil {
		// Non-fatal: continue, worst case the worker picks a stale row.
		d.Audit.AppendBestEffort(r.Context(), audit.Entry{
			Action: "agent.enroll.revoke-prior-failed", Status: "warning",
			Details: map[string]any{"hostname": body.Hostname, "err": err.Error()},
		})
	}
	for _, fp := range priorFingerprints {
		if revErr := ca.Revoke(r.Context(), fp, "superseded-by-reenrollment"); revErr != nil {
			d.Audit.AppendBestEffort(r.Context(), audit.Entry{
				Action: "agent.enroll.cert-revoke-failed", Status: "warning",
				Details: map[string]any{"fingerprint": fp, "err": revErr.Error()},
			})
		}
	}
	agent, err := d.Store.CreateOnEnrollment(r.Context(), clusterID, body.Hostname, role, fingerprint, body.MachineID)
	if err != nil {
		// Partial unique index on (cluster_id, machine_id) tripped —
		// most likely a cloned VM that didn't reset /etc/machine-id.
		// Surface a 409 with a hint so the operator knows what to fix
		// instead of seeing a generic 500.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && strings.Contains(pgErr.ConstraintName, "machine") {
			apierr.Write(w, apierr.Conflict(
				"this machine is already enrolled in the cluster (duplicate machine_id). "+
					"If you cloned a VM, run `systemd-machine-id-setup --commit` to regenerate it; "+
					"if you intended to replace the existing agent, revoke it first from the cluster's Enroll tab.",
			))
			return
		}
		apierr.Write(w, apierr.InternalServerError("create agent: "+err.Error()))
		return
	}

	// Backfill the agent_id on the cert row we just created.
	if _, err := ca.LinkCertToAgent(r.Context(), fingerprint, agent.ID); err != nil {
		// Non-fatal but logged in audit.
		d.Audit.AppendBestEffort(r.Context(), audit.Entry{
			Action: "agent.enroll.cert-link-failed", Status: "warning",
			Details: map[string]any{"fingerprint": fingerprint, "err": err.Error()},
		})
	}

	agentID := agent.ID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Action: "agent.enroll", Status: "success",
		ResourceType: "agent",
		ResourceID:   &agentID,
		Details:      map[string]any{"cluster_id": clusterID, "hostname": body.Hostname},
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"cert": string(certPEM),
		"key":  string(keyPEM),
		"ca":   string(ca.CertPEM),
	})
}

// ListByCluster handles GET /api/v1/clusters/{id}/agents.
func (d *Deps) ListByCluster(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid cluster id"))
		return
	}
	out, err := d.Store.ListByCluster(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// Revoke handles POST /api/v1/agents/{id}/revoke. The caller already passed
// RBAC; we revoke the cert (CRL refresh ≤ 5min) and force the agent
// offline. The cert revocation kills the gRPC stream so the console can
// no longer dispatch backups; the local wal-g state on the host
// (walg.json + archive_command wrapper) must be cleared by running
// `pgbelaycrew-agent unenroll` on the host — we surface that in the
// audit entry so operators see the next step.
func (d *Deps) Revoke(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid agent id"))
		return
	}
	a, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcagents.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("agent not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	ca := d.caOrSealed(w)
	if ca == nil {
		return
	}
	if err := ca.Revoke(r.Context(), a.Fingerprint, "operator-initiated"); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	if err := d.Store.Revoke(r.Context(), id); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "agent.revoked", ResourceType: "agent", ResourceID: &id, Status: "success",
		Details: map[string]any{
			"hint": "run `pgbelaycrew-agent unenroll` on " + a.Hostname +
				" to clear the local wal-g config + archive_command wrapper",
		},
	})
	w.WriteHeader(http.StatusNoContent)
}

// Discovery returns the latest discovery snapshot for the cluster's primary.
//
// TODO(D12): this is a STUB. It returns a fixed placeholder body and never
// reads any persisted discovery snapshot — the real snapshot store/query is
// not wired yet. Until that lands, callers must not treat this as live data.
// The route is registered in internal/api/router.go (GET
// /clusters/{id}/discovery); removing the endpoint entirely requires a router
// edit, which is intentionally out of this change's scope.
func (d *Deps) Discovery(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"note":"STUB: agent discovery snapshot not implemented; populated once the snapshot store is wired"}`))
}

// TriggerDiscovery enqueues a discovery command for the cluster's primary.
func (d *Deps) TriggerDiscovery(w http.ResponseWriter, r *http.Request) {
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
	agents, err := d.Store.ListByCluster(r.Context(), id)
	if err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	for _, a := range agents {
		if a.Role != "primary" {
			continue
		}
		_ = d.Dispatcher.Enqueue(r.Context(), pgbcagents.Command{
			AgentID: a.ID, Kind: "discover",
			Payload: map[string]any{"requestedBy": actor.Email},
		})
	}
	w.WriteHeader(http.StatusAccepted)
}

// pushConfigMaxBytes bounds a pushed agent.toml; mirrors the agent-side cap.
const pushConfigMaxBytes = 256 * 1024

// PushConfig enqueues an `agent.config-apply` command carrying a full
// agent.toml for the agent to validate + install + hot-reload. The agent
// is authoritative for validation (it runs the same TOML merge + startup
// invariants as boot); the console only bounds the size. The outcome is
// visible as the command's ack (agent_commands.error_message and the
// agent-events page on failure).
func (d *Deps) PushConfig(w http.ResponseWriter, r *http.Request) {
	actor, problem := apimw.RequireActor(r.Context())
	if problem != nil {
		apierr.Write(w, problem)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		apierr.Write(w, apierr.BadRequest("invalid agent id"))
		return
	}
	a, err := d.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgbcagents.ErrNotFound) {
			apierr.Write(w, apierr.NotFound("agent not found"))
			return
		}
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	var body struct {
		Toml string `json:"toml"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, pushConfigMaxBytes+4096)).Decode(&body); err != nil {
		apierr.Write(w, apierr.BadRequest("invalid body"))
		return
	}
	if strings.TrimSpace(body.Toml) == "" {
		apierr.Write(w, apierr.BadRequest("toml is required"))
		return
	}
	if len(body.Toml) > pushConfigMaxBytes {
		apierr.Write(w, apierr.BadRequest("toml too large"))
		return
	}
	cmd := pgbcagents.Command{
		ID:      uuid.New(),
		AgentID: id,
		Kind:    "agent.config-apply",
		Payload: map[string]any{"toml": []byte(body.Toml)},
	}
	if err := d.Dispatcher.Enqueue(r.Context(), cmd); err != nil {
		apierr.Write(w, apierr.Internal(slog.Default(), err))
		return
	}
	uid := actor.UserID
	d.Audit.AppendBestEffort(r.Context(), audit.Entry{
		Actor: actor.Email, ActorUserID: &uid,
		Action: "agent.config.push", ResourceType: "agent", ResourceID: &id,
		Status: "info",
		Details: map[string]any{
			"hostname":   a.Hostname,
			"bytes":      len(body.Toml),
			"command_id": cmd.ID,
		},
	})
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"commandId": cmd.ID})
}
