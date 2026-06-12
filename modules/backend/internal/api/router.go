// SPDX-License-Identifier: AGPL-3.0-or-later
package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	pgbcagentsstore "github.com/pgbelaycrew/console/internal/agents"
	"github.com/pgbelaycrew/console/internal/api/handlers"
	agenteventsh "github.com/pgbelaycrew/console/internal/api/handlers/agentevents"
	agentsh "github.com/pgbelaycrew/console/internal/api/handlers/agents"
	approvalh "github.com/pgbelaycrew/console/internal/api/handlers/approvals"
	auditsh "github.com/pgbelaycrew/console/internal/api/handlers/audit"
	authh "github.com/pgbelaycrew/console/internal/api/handlers/auth"
	backupsh "github.com/pgbelaycrew/console/internal/api/handlers/backups"
	clustersh "github.com/pgbelaycrew/console/internal/api/handlers/clusters"
	complianceh "github.com/pgbelaycrew/console/internal/api/handlers/compliance"
	advisorh "github.com/pgbelaycrew/console/internal/api/handlers/configadvisor"
	eventsh "github.com/pgbelaycrew/console/internal/api/handlers/events"
	notifh "github.com/pgbelaycrew/console/internal/api/handlers/notifications"
	pkih "github.com/pgbelaycrew/console/internal/api/handlers/pki"
	policiesh "github.com/pgbelaycrew/console/internal/api/handlers/policies"
	rpsh "github.com/pgbelaycrew/console/internal/api/handlers/restorepoints"
	restoresh "github.com/pgbelaycrew/console/internal/api/handlers/restores"
	sealh "github.com/pgbelaycrew/console/internal/api/handlers/seal"
	storageh "github.com/pgbelaycrew/console/internal/api/handlers/storage"
	teamh "github.com/pgbelaycrew/console/internal/api/handlers/team"
	verifyh "github.com/pgbelaycrew/console/internal/api/handlers/verifications"
	apimw "github.com/pgbelaycrew/console/internal/api/middleware"
	"github.com/pgbelaycrew/console/internal/audit"
	pgbcauth "github.com/pgbelaycrew/console/internal/auth"
	"github.com/pgbelaycrew/console/internal/auth/approvals"
	pgbcoidc "github.com/pgbelaycrew/console/internal/auth/oidc"
	"github.com/pgbelaycrew/console/internal/auth/pki"
	"github.com/pgbelaycrew/console/internal/auth/rbac"
	"github.com/pgbelaycrew/console/internal/auth/sessions"
	pgbcbackups "github.com/pgbelaycrew/console/internal/backups"
	pgbcclusters "github.com/pgbelaycrew/console/internal/clusters"
	pgbccompliance "github.com/pgbelaycrew/console/internal/compliance"
	pgbcadvisor "github.com/pgbelaycrew/console/internal/configadvisor"
	"github.com/pgbelaycrew/console/internal/dockerapi"
	"github.com/pgbelaycrew/console/internal/events"
	pgbcnotif "github.com/pgbelaycrew/console/internal/notifications"
	"github.com/pgbelaycrew/console/internal/observability"
	pgbcrp "github.com/pgbelaycrew/console/internal/restorepoints"
	pgbcrestores "github.com/pgbelaycrew/console/internal/restores"
	pgbcseal "github.com/pgbelaycrew/console/internal/seal"
	pgbcstorage "github.com/pgbelaycrew/console/internal/storage"
	pgbcteam "github.com/pgbelaycrew/console/internal/team"
	pgbcverify "github.com/pgbelaycrew/console/internal/verifications"
)

// RouterDeps wires everything the router needs to construct the HTTP surface.
type RouterDeps struct {
	Logger          *slog.Logger
	Metrics         *observability.Metrics
	DB              *pgxpool.Pool
	Health          *handlers.HealthDeps
	PKI             *handlers.PKIDeps
	System          *handlers.SystemDeps
	OpenAPISpecPath string
	StrictOpenAPI   bool
	IdempotencyTTL  time.Duration
	// UIBaseURL is where the auth callback redirects after a successful
	// login. Empty → "/" on the console origin (mostly fine in prod where
	// the UI is served from the same origin; required when UI runs on a
	// different host/port, e.g. `http://localhost:5173` in dev).
	UIBaseURL string
	// SecureCookies enables Secure on the OIDC state + session cookies;
	// matches sessions.Manager's `secure` flag (true in production).
	SecureCookies bool
	// AgentEnrollURL is the URL the *agent* dials during enrollment;
	// embedded into self-describing enrollment tokens. Defaults to
	// UIBaseURL upstream when unset.
	AgentEnrollURL string

	// AuthRateLimit governs the per-IP token bucket on /auth/login and
	// /auth/callback. Zero PerMinute disables the limiter (dev/test).
	// In prod the operator sets PGBC_AUTH_RATE_LIMIT_PER_MINUTE +
	// PGBC_AUTH_TRUSTED_PROXIES.
	AuthRateLimit apimw.AuthRateLimitConfig

	// EPIC-BE-02
	Sessions         *sessions.Manager
	UserStore        *pgbcauth.UserStore
	RBAC             *rbac.Engine
	OIDC             *pgbcoidc.Authenticator
	OIDCEnabled      bool
	Audit            *audit.Logger
	ApprovalEngine   *approvals.Engine
	EnrollmentTokens *pki.EnrollmentTokenManager
	CA               *pki.Holder
	// CARotator drives the CA rollover/revoke state machine. nil while
	// the system is sealed; the OnUnseal hook fills it in.
	CARotator *pki.Rotator

	// EPIC-BE-03
	Clusters   *pgbcclusters.Store
	Agents     *pgbcagentsstore.Store
	Dispatcher *pgbcagentsstore.Dispatcher

	// EPIC-BE-04
	Storage *pgbcstorage.Store
	Prober  *pgbcstorage.Prober

	// EPIC-BE-05
	Policies      *pgbcbackups.Store
	BackupsRunner *pgbcbackups.Runner

	// EPIC-BE-06
	Advisor       *pgbcadvisor.Store
	AdvisorEngine *pgbcadvisor.Engine

	// EPIC-BE-07
	Verifications *pgbcverify.Store
	Assertions    *pgbcverify.AssertionStore

	// EPIC-BE-08
	Restores *pgbcrestores.Store

	// EPIC-BE-09
	RestorePoints *pgbcrp.Store
	WebhookTokens *pgbcrp.WebhookTokenStore

	// EPIC-BE-10
	Compliance *pgbccompliance.Store
	Team       *pgbcteam.Store

	// EPIC-BE-11
	Notifications   *pgbcnotif.Store
	NotifDispatcher *pgbcnotif.Dispatcher
	// WebhookAllowPrivate permits http:// and private/loopback webhook
	// destinations (validation harness / non-production). False in prod.
	WebhookAllowPrivate bool

	// EPIC-BE-11
	Bus *events.Memory

	// Master-key envelope manager. Wired into every handler that
	// touches encrypted material; Encrypt/Decrypt fail with
	// seal.ErrSealed (→ 503) when the operator has not yet unsealed.
	Seal *pgbcseal.Manager

	// River client used by handlers that fan out work to the queue
	// (EPIC-BE-09 restore-points etc.).
	River *river.Client[pgx.Tx]
	// Docker client used by the validation harness to destroy sandbox
	// containers from the restore page. Optional — nil in production.
	Docker *dockerapi.Client
}

// corsOrigins returns the configured UI origin allow-list used by both the
// CORS and CSRF middlewares. Empty UIBaseURL → no cross-origin entries
// (same-origin only), which is the safe default when the UI is served from
// the console origin.
func corsOrigins(uiBaseURL string) []string {
	if uiBaseURL == "" {
		return nil
	}
	return []string{uiBaseURL}
}

// NewRouter builds the chi router with all v1 routes wired and middleware
// stacked. Routes that are not yet implemented return RFC 7807 501.
func NewRouter(d RouterDeps) (http.Handler, error) {
	validator, err := apimw.LoadOpenAPI(d.OpenAPISpecPath, d.StrictOpenAPI)
	if err != nil {
		return nil, err
	}

	authDeps := apimw.AuthDeps{
		Sessions: d.Sessions, UserStore: d.UserStore, RBAC: d.RBAC, Pool: d.DB,
	}
	authHandlers := &authh.Deps{
		OIDC: d.OIDC, Sessions: d.Sessions, UserStore: d.UserStore,
		Audit: d.Audit, Pool: d.DB, OIDCEnabled: d.OIDCEnabled,
		UIBaseURL: d.UIBaseURL, SecureCookies: d.SecureCookies,
	}
	approvalHandlers := &approvalh.Deps{Engine: d.ApprovalEngine, Audit: d.Audit, RBAC: d.RBAC}
	// The cluster handler reads the CA fingerprint through the holder
	// at request time rather than at construction time, so a fresh
	// boot — where the CA is loaded later by the seal manager's
	// OnUnseal hook — still produces a valid fingerprint when
	// /clusters/{id}/enroll-token is finally called.
	clusterHandlers := &clustersh.Deps{
		Store: d.Clusters, EnrollmentTokens: d.EnrollmentTokens,
		Approvals: d.ApprovalEngine, Audit: d.Audit, Bus: d.Bus,
		AgentEnrollURL: d.AgentEnrollURL, CA: d.CA,
	}
	agentHandlers := &agentsh.Deps{
		Store: d.Agents, Dispatcher: d.Dispatcher, CA: d.CA,
		EnrollmentTokens: d.EnrollmentTokens, Audit: d.Audit,
	}
	storageHandlers := &storageh.Deps{
		Store: d.Storage, Prober: d.Prober, Audit: d.Audit,
		Pool: d.DB, Policies: d.Policies, Dispatcher: d.Dispatcher,
		RBAC: d.RBAC,
	}
	policyHandlers := &policiesh.Deps{Store: d.Policies, Audit: d.Audit, Pool: d.DB, Dispatcher: d.Dispatcher, Storage: d.Storage}
	backupHandlers := &backupsh.Deps{Runner: d.BackupsRunner, Approvals: d.ApprovalEngine, Audit: d.Audit}
	advisorHandlers := &advisorh.Deps{Pool: d.DB, Store: d.Advisor, Engine: d.AdvisorEngine, Audit: d.Audit, Bus: d.Bus, RBAC: d.RBAC, Dispatcher: d.Dispatcher}
	verifyHandlers := &verifyh.Deps{Store: d.Verifications, Assertions: d.Assertions, Audit: d.Audit, River: d.River}
	restoreHandlers := &restoresh.Deps{
		Pool: d.DB, Store: d.Restores,
		Approvals: d.ApprovalEngine, Audit: d.Audit,
		RBAC:   d.RBAC,
		River:  d.River,
		Docker: d.Docker,
		Bus:    d.Bus,
	}
	rpHandlers := &rpsh.Deps{Store: d.RestorePoints, Tokens: d.WebhookTokens, Approvals: d.ApprovalEngine, Audit: d.Audit, River: d.River, Pool: d.DB, RBAC: d.RBAC}
	auditHandlers := &auditsh.Deps{Pool: d.DB, Logger: d.Audit, RBAC: d.RBAC}
	agentEventsHandlers := &agenteventsh.Deps{Pool: d.DB, RBAC: d.RBAC}
	complianceHandlers := &complianceh.Deps{Pool: d.DB, Store: d.Compliance, Audit: d.Audit, RBAC: d.RBAC}
	teamHandlers := &teamh.Deps{Store: d.Team, Audit: d.Audit, RBAC: d.RBAC}
	eventsHandlers := &eventsh.Deps{Bus: d.Bus, RBAC: d.RBAC}
	notifHandlers := &notifh.Deps{Pool: d.DB, Store: d.Notifications, Dispatcher: d.NotifDispatcher, RBAC: d.RBAC, AllowInsecureWebhookURL: d.WebhookAllowPrivate, AllowPrivateWebhookEgress: d.WebhookAllowPrivate}
	sealHandlers := &sealh.Deps{Manager: d.Seal, RBAC: d.RBAC, Audit: d.Audit}
	rotationHandlers := &sealh.RotationDeps{
		Manager: d.Seal, Approvals: d.ApprovalEngine, Audit: d.Audit,
		Deps: *sealHandlers,
	}
	pkiCAHandlers := &pkih.Deps{
		Rotator: d.CARotator, Holder: d.CA,
		Approvals: d.ApprovalEngine, Audit: d.Audit, RBAC: d.RBAC,
	}

	r := chi.NewRouter()
	// Shared middleware applied to every group below (chi forbids Use calls
	// after a route is registered on the same mux).
	r.Use(apimw.TraceID)
	r.Use(apimw.Recovery(d.Logger))
	r.Use(apimw.AccessLog(d.Logger))
	r.Use(apimw.Metrics(d.Metrics))
	// Cap request bodies and set browser-hardening headers before any
	// handler logic (WP7). MaxBodyBytes stops the unbounded io.ReadAll
	// memory-exhaustion DoS; SecurityHeaders adds CSP/HSTS/X-Frame-Options
	// etc. that were absent repo-wide.
	r.Use(apimw.MaxBodyBytes(apimw.DefaultMaxBodyBytes))
	r.Use(apimw.SecurityHeaders(d.SecureCookies))
	// CORS (E2): explicit origin allow-list (same-origin + configured
	// UIBaseURL). Runs before auth so OPTIONS preflight is answered
	// without a session and so a disallowed Origin never reaches a
	// credential-bearing handler with an Allow-Credentials reflection.
	r.Use(apimw.CORS(corsOrigins(d.UIBaseURL)))
	// AuthRateLimit runs before SealGate / Authenticate so brute-force
	// /login or /callback floods are dropped at the gate without
	// touching the seal manager or the OIDC verifier — both of which
	// are expensive surfaces. The limiter no-ops on non-auth paths.
	//
	// CRITICAL ORDERING (WP-G): AuthRateLimit must run BEFORE chimw.RealIP.
	// RealIP rewrites RemoteAddr from the client-controlled X-Forwarded-For
	// header; AuthRateLimit has its own trusted-proxy-aware clientIP() that
	// reads the genuine TCP RemoteAddr and only honours XFF from configured
	// trusted proxies. If RealIP ran first, an attacker could rotate XFF to
	// get a fresh rate-limit bucket per request and defeat the limiter.
	r.Use(apimw.AuthRateLimit(d.AuthRateLimit))
	r.Use(chimw.RealIP)
	// SealGate: before any per-handler logic, refuse routes that need
	// the master key when the system is sealed. The middleware sets
	// X-Pgbc-Sealed and returns 503 for non-allowlisted paths.
	r.Use(apimw.SealGate(d.Seal))

	// SSE branch — must NOT inherit chi's Timeout / Compress middlewares:
	//  - chimw.Timeout() wraps the handler in http.TimeoutHandler, which
	//    buffers the entire response in memory until the handler returns —
	//    fatal for a stream that never closes voluntarily.
	//  - chimw.Compress() is unnecessary for text/event-stream and has been
	//    known to break Flush semantics with some clients.
	r.Group(func(r chi.Router) {
		r.Use(validator.Middleware())
		r.Use(apimw.Authenticate(authDeps))
		r.Get("/api/v1/events", eventsHandlers.Stream)
	})

	// Everything else — full middleware stack including Timeout + Compress.
	r.Group(func(r chi.Router) {
		r.Use(chimw.Timeout(60 * time.Second))
		r.Use(chimw.Compress(5))

		r.Get("/api/v1/healthz", d.Health.Healthz)
		r.Get("/api/v1/readyz", d.Health.Readyz)
		r.Get("/api/v1/version", d.Health.VersionInfo)
		r.Get("/pki/crl.pem", d.PKI.CRL)

		// Seal endpoints. /status is unauthenticated (the SPA polls it
		// before login); init/unseal/seal require an authenticated
		// admin session. They live outside the /api/v1 group below so
		// they bypass the OpenAPI validator + Authenticate middleware
		// (those would loop or 401 the SPA's pre-login status poll).
		r.Get("/api/v1/seal/status", sealHandlers.Status)

		r.Route("/api/v1", func(r chi.Router) {
			r.Use(validator.Middleware())
			r.Use(apimw.Authenticate(authDeps))
			// CSRF (E1): Origin/Referer allow-list on cookie-authed unsafe
			// methods. Runs after Authenticate (so token-authed public
			// paths are already classifiable) and before WriteGate.
			r.Use(apimw.CSRF(corsOrigins(d.UIBaseURL)))
			r.Use(apimw.WriteGate(authDeps))
			// RequireClusterAuthz enforces mandatory per-resource
			// authorization: it binds every cluster-scoped route (by path
			// {id} or by loading the {id}-only resource's owning cluster)
			// and rejects actors whose grants are not scoped to that
			// cluster. Closes the systemic cross-cluster IDOR (C1/C2/C3/C5).
			r.Use(apimw.RequireClusterAuthz(authDeps))
			r.Use(apimw.Idempotency(d.DB, d.IdempotencyTTL, d.Metrics))

			// EPIC-BE-02
			r.Get("/auth/login", authHandlers.Login)
			r.Get("/auth/callback", authHandlers.Callback)
			r.Post("/auth/logout", authHandlers.Logout)
			r.Get("/auth/me", authHandlers.Me)

			// Seal management. Auth is enforced inside the handlers (admin
			// only). These run inside the /api/v1 group so they pick up
			// the Authenticate middleware that populates the actor; the
			// SealGate at the top level lets them through even when
			// sealed.
			r.Post("/seal/init", sealHandlers.Init)
			r.Post("/seal/unseal", sealHandlers.Unseal)
			r.Post("/seal/seal", sealHandlers.Seal)
			r.Post("/master-keys/rotate", rotationHandlers.Begin(pgbcseal.RotationRotate))
			r.Post("/master-keys/revoke", rotationHandlers.Begin(pgbcseal.RotationRevoke))
			r.Post("/master-keys/rotations/{id}/execute", rotationHandlers.Execute)
			r.Get("/master-keys/rotations/{id}", rotationHandlers.Get)
			r.Get("/master-keys/rotations", rotationHandlers.List)
			// Internal-CA rollover / revoke (mirrors master-keys/*).
			r.Post("/pki/ca/rollover", pkiCAHandlers.Begin(pki.RotationRollover))
			r.Post("/pki/ca/revoke", pkiCAHandlers.Begin(pki.RotationRevoke))
			r.Post("/pki/ca/rotations/{id}/execute", pkiCAHandlers.Execute)
			r.Post("/pki/ca/rotations/{id}/cancel", pkiCAHandlers.Cancel)
			r.Get("/pki/ca/rotations/{id}", pkiCAHandlers.Get)
			r.Get("/pki/ca/rotations", pkiCAHandlers.List)
			r.Get("/pki/ca", pkiCAHandlers.ListCAs)
			r.Get("/approvals", approvalHandlers.ListPending)
			r.Post("/approvals/{id}/decide", approvalHandlers.Decide)

			// EPIC-BE-03
			r.Get("/clusters", clusterHandlers.List)
			r.Post("/clusters", clusterHandlers.Create)
			r.Get("/clusters/{id}", clusterHandlers.Get)
			r.Patch("/clusters/{id}", clusterHandlers.Update)
			r.Delete("/clusters/{id}", clusterHandlers.Delete)
			r.Post("/clusters/{id}/deletion-request", clusterHandlers.RequestDeletion)
			r.Post("/clusters/{id}/cancel-deletion", clusterHandlers.CancelDeletion)
			r.Get("/clusters/{id}/health", clusterHandlers.Health)
			r.Get("/clusters/{id}/agents", agentHandlers.ListByCluster)
			r.Get("/clusters/{id}/discovery", agentHandlers.Discovery)
			r.Post("/clusters/{id}/discover", agentHandlers.TriggerDiscovery)
			r.Post("/clusters/{id}/enroll-token", clusterHandlers.EnrollToken)
			r.Post("/agents/{id}/revoke", agentHandlers.Revoke)
			r.Put("/agents/{id}/config", agentHandlers.PushConfig)
			r.Post("/agents/enroll", agentHandlers.Enroll)

			// EPIC-BE-04 — storage backends.
			r.Get("/storage-backends", storageHandlers.List)
			r.Get("/storage-backends/usage", storageHandlers.Usage)
			r.Post("/storage-backends", storageHandlers.Create)
			r.Get("/storage-backends/{id}", storageHandlers.Get)
			r.Patch("/storage-backends/{id}", storageHandlers.Update)
			r.Delete("/storage-backends/{id}", storageHandlers.Delete)
			r.Post("/storage-backends/{id}/probe", storageHandlers.Probe)
			r.Get("/storage-backends/{id}/objects", storageHandlers.Objects)
			r.Post("/storage-backends/{id}/credentials/rotate", storageHandlers.RotateStart)
			r.Post("/storage-backends/{id}/credentials/promote", storageHandlers.RotatePromote)
			r.Post("/storage-backends/{id}/credentials/revoke-old", storageHandlers.RotateRevoke)
			r.Get("/storage-backends/{id}/libsodium-key", storageHandlers.GetLibsodiumKey)
			r.Put("/storage-backends/{id}/libsodium-key", storageHandlers.SetLibsodiumKey)
			r.Delete("/storage-backends/{id}/libsodium-key", storageHandlers.DeleteLibsodiumKey)

			// EPIC-BE-05 — backups & policies.
			r.Get("/clusters/{id}/policy", policyHandlers.Get)
			r.Put("/clusters/{id}/policy", policyHandlers.Put)
			r.Get("/clusters/{id}/policy/history", policyHandlers.History)
			r.Post("/clusters/{id}/policy/rollback", policyHandlers.Rollback)
			r.Post("/clusters/{id}/policy/dispatch", policyHandlers.WalgDispatch)
			r.Get("/clusters/{id}/walg-config/preview", policyHandlers.WalgPreview)
			r.Get("/clusters/{id}/backups", backupHandlers.List)
			r.Post("/clusters/{id}/backups", backupHandlers.Create)
			r.Get("/backups/{id}", backupHandlers.Get)
			r.Post("/backups/{id}/abort", backupHandlers.Abort)
			r.Delete("/backups/{id}", backupHandlers.Delete)
			r.Get("/clusters/{id}/wal-status", backupHandlers.WalStatus)

			// EPIC-BE-06 — config advisor.
			r.Get("/config-profiles", advisorHandlers.ListProfiles)
			r.Post("/config-profiles", advisorHandlers.CreateProfile)
			r.Patch("/config-profiles/{id}", advisorHandlers.UpdateProfile)
			r.Delete("/config-profiles/{id}", advisorHandlers.DeleteProfile)
			r.Get("/clusters/{id}/configuration", advisorHandlers.GetActive)
			r.Get("/clusters/{id}/configuration/effective", advisorHandlers.EffectiveConfig)
			r.Get("/clusters/{id}/configuration/history", advisorHandlers.History)
			r.Post("/clusters/{id}/configuration/audit", advisorHandlers.AuditTrigger)
			r.Post("/clusters/{id}/configuration/propose", advisorHandlers.Propose)
			r.Post("/clusters/{id}/configuration/dry-run", advisorHandlers.DryRun)
			r.Post("/clusters/{id}/configuration/apply", advisorHandlers.Apply)
			r.Post("/clusters/{id}/configuration/rollback", advisorHandlers.Rollback)
			r.Get("/clusters/{id}/findings", advisorHandlers.ListFindings)
			r.Patch("/clusters/{id}/findings/{fid}", advisorHandlers.UpdateFinding)
			r.Get("/configuration/advisor/rules", advisorHandlers.AdvisorRules)
			r.Get("/clusters/{id}/drift-events", advisorHandlers.ListDrift)
			r.Post("/clusters/{id}/drift-events/{did}/resolve", advisorHandlers.ResolveDrift)
			r.Get("/clusters/{id}/configuration/score", advisorHandlers.Score)

			// EPIC-BE-07 — verifications.
			r.Get("/clusters/{id}/verification-scenarios", verifyHandlers.GetScenarios)
			r.Put("/clusters/{id}/verification-scenarios", verifyHandlers.PutScenarios)
			r.Get("/clusters/{id}/assertions", verifyHandlers.ListAssertions)
			r.Post("/clusters/{id}/assertions", verifyHandlers.CreateAssertion)
			r.Patch("/clusters/{id}/assertions/{aid}", verifyHandlers.UpdateAssertion)
			r.Delete("/clusters/{id}/assertions/{aid}", verifyHandlers.DeleteAssertion)
			r.Get("/clusters/{id}/verifications", verifyHandlers.List)
			r.Post("/clusters/{id}/verifications", verifyHandlers.Create)
			r.Get("/verifications/{id}", verifyHandlers.Get)
			r.Post("/verifications/{id}/abort", verifyHandlers.Abort)
			r.Get("/verifications/{id}/attestation", verifyHandlers.Attestation)
			r.Get("/clusters/{id}/health/backup-score", verifyHandlers.Score)

			// EPIC-BE-08 — restore orchestration.
			r.Post("/clusters/{id}/restores", restoreHandlers.Create)
			r.Get("/clusters/{id}/restores", restoreHandlers.List)
			r.Get("/restores/{id}", restoreHandlers.Get)
			r.Get("/restores/{id}/logs", restoreHandlers.Logs)
			r.Post("/restores/{id}/precheck", restoreHandlers.PreCheck)
			r.Post("/restores/{id}/approve", restoreHandlers.Approve)
			r.Post("/restores/{id}/abort", restoreHandlers.Abort)
			r.Post("/restores/{id}/promote", restoreHandlers.Promote)
			r.Post("/restores/{id}/extend", restoreHandlers.Extend)
			r.Get("/restores/{id}/connection", restoreHandlers.Connection)
			r.Get("/restores/{id}/sandbox", restoreHandlers.SandboxPing)
			r.Post("/restores/{id}/sandbox/destroy", restoreHandlers.SandboxDestroy)
			r.Post("/restores/{id}/sandbox/query", restoreHandlers.SandboxQuery)
			r.Get("/restores/{id}/tables", restoreHandlers.ListSandboxTables)
			r.Get("/restores/{id}/tables/{qname}/sql", restoreHandlers.ExportSandboxTable)
			r.Post("/restores/{id}/copy-back", restoreHandlers.CopyBack)
			r.Get("/clusters/{id}/upgrade-tests", restoreHandlers.UpgradeTests)

			// EPIC-BE-09 — restore points + webhook tokens.
			r.Get("/clusters/{id}/restore-points", rpHandlers.List)
			r.Post("/clusters/{id}/restore-points", rpHandlers.Create)
			r.Get("/restore-points/{rpid}", rpHandlers.Get)
			r.Delete("/restore-points/{rpid}", rpHandlers.Delete)
			r.Post("/restore-points/{rpid}/extend", rpHandlers.Extend)
			r.Post("/restore-points/{rpid}/verify", rpHandlers.Verify)
			r.Post("/restore-points/{rpid}/revert", rpHandlers.Revert)
			r.Post("/restore-points/{rpid}/acknowledge", rpHandlers.Acknowledge)
			r.Get("/restore-points/{rpid}/diff", rpHandlers.Diff)
			r.Post("/integrations/webhooks/restore-point", rpHandlers.IntegrationsWebhook)
			r.Post("/webhook-tokens", rpHandlers.CreateToken)
			r.Delete("/webhook-tokens/{id}", rpHandlers.RevokeToken)

			// EPIC-BE-10 — audit + compliance + team.
			r.Get("/audit-log", auditHandlers.List)
			r.Get("/audit-log/verify", auditHandlers.Verify)
			// gRPC control-plane event log (agent connect/disconnect,
			// command outcomes) — backs the UI "Agent events" page.
			r.Get("/agent-events", agentEventsHandlers.List)
			r.Get("/compliance/frameworks", complianceHandlers.Frameworks)
			r.Get("/compliance/controls", complianceHandlers.Controls)
			r.Get("/compliance/controls/{id}", complianceHandlers.Control)
			r.Post("/compliance/controls/{id}/evaluate", complianceHandlers.Evaluate)
			r.Post("/compliance/evaluate", complianceHandlers.Evaluate)
			r.Get("/compliance/matrix", complianceHandlers.Matrix)
			r.Post("/compliance/controls/{id}/waiver", complianceHandlers.Waiver)
			r.Delete("/compliance/waivers/{id}", complianceHandlers.RevokeWaiver)
			r.Get("/compliance/gaps", complianceHandlers.Gaps)
			r.Patch("/compliance/gaps/{id}", complianceHandlers.UpdateGap)
			r.Get("/compliance/history", complianceHandlers.History)
			r.Get("/compliance/ticker", complianceHandlers.Ticker)
			r.Get("/compliance/attestations", complianceHandlers.Attestations)
			r.Post("/compliance/bundles", complianceHandlers.CreateBundle)
			r.Get("/compliance/bundles/{id}/download", complianceHandlers.DownloadBundle)
			r.Get("/team/members", teamHandlers.Members)
			r.Patch("/team/members/{id}", teamHandlers.UpdateMember)
			r.Delete("/team/members/{id}", teamHandlers.RemoveMember)
			r.Get("/team/invites", teamHandlers.Invites)
			r.Post("/team/invites", teamHandlers.CreateInvite)
			r.Delete("/team/invites/{id}", teamHandlers.RevokeInvite)
			r.Post("/team/invites/accept", teamHandlers.AcceptInvite)

			// EPIC-BE-11 — real-time + notifications.
			// /events is registered above on its own no-Timeout sub-router; do
			// NOT add it here or chi will dispatch the wrapped (broken) version.
			r.Get("/webhook-destinations", notifHandlers.ListWebhooks)
			r.Post("/webhook-destinations", notifHandlers.CreateWebhook)
			r.Patch("/webhook-destinations/{id}", notifHandlers.UpdateWebhook)
			r.Delete("/webhook-destinations/{id}", notifHandlers.DeleteWebhook)
			r.Post("/webhook-destinations/{id}/test", notifHandlers.TestWebhook)
			r.Get("/webhook-destinations/{id}/deliveries", notifHandlers.Deliveries)
			r.Post("/webhook-deliveries/{id}/retry", notifHandlers.RetryDelivery)
			r.Get("/email-destinations", notifHandlers.EmailList)
			r.Post("/email-destinations", notifHandlers.EmailCreate)
			r.Patch("/email-destinations/{id}", notifHandlers.EmailUpdate)
			r.Delete("/email-destinations/{id}", notifHandlers.EmailDelete)

			// EPIC-BE-12 — system info / health.
			r.Get("/system/info", d.System.Info)
			r.Get("/system/health/full", d.System.HealthFull)
		})
	}) // close outer Group(Timeout + Compress)

	return r, nil
}
