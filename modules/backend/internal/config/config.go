// SPDX-License-Identifier: AGPL-3.0-or-later
// Package config loads runtime configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Env         string
	HTTPAddr    string
	GRPCAddr    string
	MetricsAddr string
	// GRPCExtraDNSNames is appended to the SAN list of the console's gRPC
	// serving cert. The base list always contains "console" and "localhost"
	// (legacy values agents may have pinned in their TOML); the host of
	// AgentEnrollURL is also auto-included since that is exactly the name
	// every agent will dial. Set this for additional hostnames — internal
	// LB aliases, split-horizon DNS, etc. CSV-separated.
	GRPCExtraDNSNames []string
	DatabaseURL       string
	OIDCIssuer        string
	OIDCDiscoveryURL  string
	OIDCClientID      string
	OIDCClientSec     string
	OIDCRedirectURL   string
	// OIDCMFARequired gates the MFA claim check in the OIDC callback.
	// Defaults to true in production and false in development; operators
	// can override with PGBC_OIDC_MFA_REQUIRED when their IdP can't emit
	// an MFA-asserted AMR/ACR (e.g. when MFA is enforced upstream by a
	// gateway like Conditional Access without surfacing the claim).
	OIDCMFARequired bool
	SessionSecret   []byte
	StrictOpenAPI   bool
	IdempotencyTTL  time.Duration
	HeartbeatTTL    time.Duration
	LogLevel        string
	UIBaseURL       string
	// AgentEnrollURL is the URL embedded into self-describing enrollment
	// tokens (`pgbcv1.…`) so operators can run `pgbelaycrew enroll
	// --token=…` without also supplying `--console`. This is the URL the
	// *agent* will dial — not necessarily the operator-facing UI URL —
	// so production deployments may set it explicitly when the agent
	// network and the UI network differ. Falls back to UIBaseURL when
	// unset.
	AgentEnrollURL string

	// Restore-worker (validation harness only). When DockerSocket is empty
	// the restore worker is not registered; production deployments dispatch
	// restores via the agent and do not give the console a docker socket.
	RestoreDockerSocket   string
	RestoreWalgConfigDir  string
	RestorePgbcNetwork    string
	RestoreAgentImage     string
	RestoreSandboxPGImage string
	RestoreSandboxTTL     time.Duration

	// Auth rate-limit knobs. The defaults give every source IP 20
	// auth-endpoint requests / minute with a burst of 5 — well above
	// any human login flow but tight enough to make credential
	// stuffing impractical against the upstream OIDC provider.
	AuthRateLimitPerMinute int
	AuthRateLimitBurst     int
	// AuthTrustedProxies is a list of CIDRs (or single IPs) for which
	// X-Forwarded-For is trusted when computing the rate-limit key.
	// Empty = never trust XFF (single-process deploy without a reverse
	// proxy). Typical: "10.0.0.0/8,127.0.0.1" inside k8s, or the ALB
	// / nginx subnet.
	AuthTrustedProxies []string

	// HTTPReadTimeout / HTTPWriteTimeout / HTTPIdleTimeout /
	// HTTPMaxHeaderBytes govern http.Server. Defaults are chosen so
	// SSE clients (long-lived, idle-tolerant) work but slow-loris
	// attacks can't pin goroutines indefinitely. SSE is on a separate
	// sub-router that bypasses chimw.Timeout — these values apply to
	// the rest of the API.
	HTTPReadTimeout    time.Duration
	HTTPWriteTimeout   time.Duration
	HTTPIdleTimeout    time.Duration
	HTTPMaxHeaderBytes int

	// Database pool sizing. River queue concurrency + HTTP handlers +
	// background tickers all share this pool, so the default (50) is
	// chosen to leave headroom over the steady-state ~35 worker
	// goroutines plus burst HTTP load. Operators with >50 clusters
	// should bump this and watch pgxpool_acquire_wait_seconds_p99.
	DBMaxConns        int
	DBMinConns        int
	DBMaxConnLifetime time.Duration
	DBMaxConnIdleTime time.Duration

	// AutoMigrate runs the goose schema + River queue migrations in-process
	// at startup (replacing the old one-shot console-migrate container). On
	// by default; set PGBC_AUTO_MIGRATE=false to keep the schema under
	// out-of-band control (e.g. a separate `goose`/`river` step in a
	// regulated change window).
	AutoMigrate bool

	// Retention horizons (in days) for the unbounded time-series
	// tables that the retention worker prunes daily. The defaults
	// match the install docs: 365 days everywhere. Operators with
	// stricter compliance horizons (HIPAA = 6 years) should raise
	// AuditRetentionDays accordingly.
	AuditRetentionDays       int
	RestoreLogsRetentionDays int
	EventLogRetentionDays    int

	// StorageProbeAllowPrivate opts the production prober out of the SSRF
	// guard so it can reach S3-compatible backends on RFC1918 / loopback /
	// link-local addresses (in-cluster MinIO, VPC endpoints, internal Ceph
	// RGW). Off by default — only set this when the operator has
	// independently confirmed the endpoint is a real storage service and
	// not a cloud-metadata pivot.
	StorageProbeAllowPrivate bool

	// SimulateVerify gates the verification SIMULATOR. When false (the
	// production default) a verification run does not fabricate success or
	// sign an attestation — it ends in the honest `simulated` state until
	// the real agent-driven pipeline runs it (WP-B). Set to true only in
	// dev/validation to exercise the UI's trigger→live→terminal+RTO flow.
	SimulateVerify bool

	// RestoreSandboxPGImageDigest / RestoreAgentImageDigest /
	// RestoreUpgradeBaseImageDigest are optional digest-pinned overrides
	// (`name@sha256:…`) for the mutable image tags the restore worker would
	// otherwise pull. When set, the worker uses the pinned ref verbatim
	// instead of resolving `postgres:{major}-alpine` / `busybox:latest`,
	// closing the supply-chain window the mutable tag opens (I9). Empty =
	// keep the tag-based default (validation harness). [I9]
	RestoreSandboxPGImageDigest string
	RestoreAgentImageDigest     string
	RestoreBusyboxImageDigest   string
}

// minSessionSecretLen is the floor on PGBC_SESSION_SECRET length outside
// development. 32 bytes is the HMAC-SHA256 block-equivalent and a sane
// minimum for an unguessable cookie-signing key. [I14]
const minSessionSecretLen = 32

// isDevelopment reports whether the deployment has explicitly opted into the
// development posture. Anything that is NOT exactly "development" (production,
// staging, an empty/typo'd value, etc.) is treated as needing real secrets —
// fail closed rather than silently shipping dev defaults to a real env. [I14]
func (c *Config) isDevelopment() bool { return c.Env == "development" }

func Load() (*Config, error) {
	c := &Config{
		Env:               getenv("PGBC_ENV", "development"),
		HTTPAddr:          getenv("PGBC_HTTP_ADDR", ":8080"),
		GRPCAddr:          getenv("PGBC_GRPC_ADDR", ":9090"),
		GRPCExtraDNSNames: splitCSV(getenv("PGBC_GRPC_DNS_NAMES", "")),
		MetricsAddr:       getenv("PGBC_METRICS_ADDR", ":9091"),
		DatabaseURL:       getenv("DATABASE_URL", "postgres://pgbc:pgbc@localhost:5432/pgbelaycrew?sslmode=disable"),
		OIDCIssuer:        getenv("PGBC_OIDC_ISSUER", "http://localhost:5556"),
		OIDCDiscoveryURL:  getenv("PGBC_OIDC_DISCOVERY_URL", ""),
		OIDCClientID:      getenv("PGBC_OIDC_CLIENT_ID", "pgbelaycrew-console"),
		OIDCClientSec:     getenv("PGBC_OIDC_CLIENT_SECRET", "pgbelaycrew-dev-secret"),
		OIDCRedirectURL:   getenv("PGBC_OIDC_REDIRECT_URL", "http://localhost:8080/api/v1/auth/callback"),
		StrictOpenAPI:     getenvBool("PGBC_STRICT_OPENAPI", false),
		IdempotencyTTL:    getenvDuration("PGBC_IDEMPOTENCY_TTL", 24*time.Hour),
		HeartbeatTTL:      getenvDuration("PGBC_HEARTBEAT_TTL", 30*time.Second),
		LogLevel:          getenv("PGBC_LOG_LEVEL", "info"),
		UIBaseURL:         getenv("PGBC_UI_BASE_URL", ""),
		AgentEnrollURL:    getenv("PGBC_AGENT_ENROLL_URL", ""),

		RestoreDockerSocket:   getenv("PGBC_RESTORE_DOCKER_SOCKET", ""),
		RestoreWalgConfigDir:  getenv("PGBC_RESTORE_WALG_CONFIG_DIR", ""),
		RestorePgbcNetwork:    getenv("PGBC_RESTORE_NETWORK", "pgbc-validation"),
		RestoreAgentImage:     getenv("PGBC_RESTORE_AGENT_IMAGE", "pgbc-validation/agent:latest"),
		RestoreSandboxPGImage: getenv("PGBC_RESTORE_SANDBOX_PG_IMAGE", "postgres:{major}-alpine"),
		RestoreSandboxTTL:     getenvDuration("PGBC_RESTORE_SANDBOX_TTL", 4*time.Hour),

		AuthRateLimitPerMinute: getenvInt("PGBC_AUTH_RATE_LIMIT_PER_MINUTE", 20),
		AuthRateLimitBurst:     getenvInt("PGBC_AUTH_RATE_LIMIT_BURST", 5),
		AuthTrustedProxies:     splitCSV(getenv("PGBC_AUTH_TRUSTED_PROXIES", "")),

		HTTPReadTimeout:    getenvDuration("PGBC_HTTP_READ_TIMEOUT", 30*time.Second),
		HTTPWriteTimeout:   getenvDuration("PGBC_HTTP_WRITE_TIMEOUT", 60*time.Second),
		HTTPIdleTimeout:    getenvDuration("PGBC_HTTP_IDLE_TIMEOUT", 120*time.Second),
		HTTPMaxHeaderBytes: getenvInt("PGBC_HTTP_MAX_HEADER_BYTES", 1<<20), // 1 MiB

		DBMaxConns:        getenvInt("PGBC_DB_MAX_CONNS", 50),
		DBMinConns:        getenvInt("PGBC_DB_MIN_CONNS", 5),
		DBMaxConnLifetime: getenvDuration("PGBC_DB_MAX_CONN_LIFETIME", 30*time.Minute),
		DBMaxConnIdleTime: getenvDuration("PGBC_DB_MAX_CONN_IDLE_TIME", 5*time.Minute),
		AutoMigrate:       getenvBool("PGBC_AUTO_MIGRATE", true),

		AuditRetentionDays:       getenvInt("PGBC_AUDIT_RETENTION_DAYS", 365),
		RestoreLogsRetentionDays: getenvInt("PGBC_RESTORE_LOGS_RETENTION_DAYS", 365),
		EventLogRetentionDays:    getenvInt("PGBC_EVENT_LOG_RETENTION_DAYS", 365),

		StorageProbeAllowPrivate: getenvBool("PGBC_STORAGE_PROBE_ALLOW_PRIVATE", false),
		SimulateVerify:           getenvBool("PGBC_SIMULATE_VERIFY", false),

		RestoreSandboxPGImageDigest: getenv("PGBC_RESTORE_SANDBOX_PG_IMAGE_DIGEST", ""),
		RestoreAgentImageDigest:     getenv("PGBC_RESTORE_AGENT_IMAGE_DIGEST", ""),
		RestoreBusyboxImageDigest:   getenv("PGBC_RESTORE_BUSYBOX_IMAGE_DIGEST", ""),
	}

	c.OIDCMFARequired = getenvBool("PGBC_OIDC_MFA_REQUIRED", c.Env == "production")

	// Secrets are required unless Env is *explicitly* "development". Treat
	// staging / a typo'd value / an empty env the same as production: fail
	// closed rather than silently running with the hardcoded dev defaults. [I14]
	sessionSecret := getenv("PGBC_SESSION_SECRET", "")
	if sessionSecret == "" {
		if !c.isDevelopment() {
			return nil, fmt.Errorf("PGBC_SESSION_SECRET is required unless PGBC_ENV=development (got env %q)", c.Env)
		}
		// Dev-only: derived from a static label so cookies survive restarts.
		c.SessionSecret = []byte("dev-session-secret-do-not-use-in-prod")
	} else {
		if !c.isDevelopment() && len(sessionSecret) < minSessionSecretLen {
			return nil, fmt.Errorf("PGBC_SESSION_SECRET must be at least %d characters (got %d)", minSessionSecretLen, len(sessionSecret))
		}
		c.SessionSecret = []byte(sessionSecret)
	}

	// PGBC_MASTER_KEY is intentionally absent: the master key only
	// lives wrapped under the operator-supplied unseal password, in
	// the master_keys.wrapped_key column. First boot starts in the
	// `uninitialized` state and the first authenticated admin runs
	// the Init flow through the UI to choose a password and generate
	// the master key.

	// Reject dev defaults outside an explicit development env (I14). Staging,
	// a misspelled env, or an empty PGBC_ENV must NOT run with the hardcoded
	// OIDC secret / DB credentials.
	if !c.isDevelopment() {
		if c.OIDCClientSec == "pgbelaycrew-dev-secret" {
			return nil, fmt.Errorf("PGBC_OIDC_CLIENT_SECRET must be set unless PGBC_ENV=development (refusing dev default)")
		}
		// Reject ANY non-TLS issuer (not just localhost): an http:// OIDC
		// issuer means tokens/JWKS travel in cleartext. The dev default
		// (http://localhost:5556) is caught by this same check.
		if strings.HasPrefix(strings.ToLower(c.OIDCIssuer), "http://") {
			return nil, fmt.Errorf("PGBC_OIDC_ISSUER must use https:// unless PGBC_ENV=development (refusing non-TLS issuer %q)", c.OIDCIssuer)
		}
		if strings.Contains(c.DatabaseURL, "pgbc:pgbc@") {
			return nil, fmt.Errorf("DATABASE_URL must be set with non-default credentials unless PGBC_ENV=development")
		}
		if c.UIBaseURL == "" {
			return nil, fmt.Errorf("PGBC_UI_BASE_URL is required unless PGBC_ENV=development")
		}
	}

	// Default the agent-enroll URL to the UI URL when the operator hasn't
	// split them. In single-origin deployments (UI + API on the same
	// host:port via reverse proxy) the agent dials the same place as a
	// browser, so reusing UIBaseURL is the right default.
	if c.AgentEnrollURL == "" {
		c.AgentEnrollURL = c.UIBaseURL
	}

	return c, nil
}

func getenv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func getenvBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok {
		b, err := strconv.ParseBool(v)
		if err == nil {
			return b
		}
	}
	return def
}

func getenvDuration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok {
		d, err := time.ParseDuration(v)
		if err == nil {
			return d
		}
	}
	return def
}

func getenvInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok {
		n, err := strconv.Atoi(v)
		if err == nil {
			return n
		}
	}
	return def
}

// splitCSV splits a comma-separated env value, trims whitespace, and
// drops empty entries. Returns nil for empty input so the trusted-proxy
// list stays a clean "no XFF trust" signal in that case.
func splitCSV(in string) []string {
	in = strings.TrimSpace(in)
	if in == "" {
		return nil
	}
	parts := strings.Split(in, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
