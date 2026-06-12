// SPDX-License-Identifier: AGPL-3.0-or-later
// Package config loads agent configuration from TOML + env. Hot reload via
// SIGHUP swaps the live config atomically; in-flight jobs keep their
// pre-reload view via a snapshot taken at job start.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/knadh/koanf/parsers/toml"
	envprov "github.com/knadh/koanf/providers/env"
	fileprov "github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/pgbelaycrew/agent/internal/secretscrub"
)

// Config is the in-memory projection of /etc/pgbelaycrew/agent.toml. Every
// field has a sensible default; production deployments override via TOML or
// environment (`PGBC_AGENT_*`).
type Config struct {
	Console  ConsoleConfig  `koanf:"console"`
	Postgres PostgresConfig `koanf:"postgres"`
	WalG     WalGConfig     `koanf:"walg"`
	Storage  StorageConfig  `koanf:"storage"`
	Sandbox  SandboxConfig  `koanf:"sandbox"`
	Metrics  MetricsConfig  `koanf:"metrics"`
	State    StateConfig    `koanf:"state"`
	Logs     LogsConfig     `koanf:"logs"`
	Update   UpdateConfig   `koanf:"update"`
	Drift    DriftConfig    `koanf:"drift"`
	Restore  RestoreConfig  `koanf:"restore"`
}

type ConsoleConfig struct {
	URL                 string        `koanf:"url"`
	CertPath            string        `koanf:"cert_path"`
	KeyPath             string        `koanf:"key_path"`
	CAPath              string        `koanf:"ca_path"`
	HeartbeatInterval   time.Duration `koanf:"heartbeat_interval"`
	ReconnectMaxBackoff time.Duration `koanf:"reconnect_max_backoff"`
	HTTPSProxy          string        `koanf:"https_proxy"`
	SubjectCN           string        `koanf:"subject_cn"`
}

type PostgresConfig struct {
	DSN       string `koanf:"dsn"`
	SocketDir string `koanf:"socket_dir"`
	// DataDir is PGDATA — the path wal-g hands to backup-push. When unset
	// the agent falls back to SocketDir (legacy) which is wrong for any
	// host where the socket and data dirs differ. Set explicitly in
	// production deployments.
	DataDir           string        `koanf:"data_dir"`
	ObserverRole      string        `koanf:"observer_role"`
	StatsInterval     time.Duration `koanf:"stats_interval"`
	DiscoveryInterval time.Duration `koanf:"discovery_interval"`
	DiscoveryCacheTTL time.Duration `koanf:"discovery_cache_ttl"`
}

type WalGConfig struct {
	BinaryPath string            `koanf:"binary_path"`
	ConfigFile string            `koanf:"config_file"`
	WrapperDir string            `koanf:"wrapper_dir"`
	Env        map[string]string `koanf:"env"`
	LogDir     string            `koanf:"log_dir"`
	// MaxDuration caps a single wal-g invocation. A hung wal-g (e.g. an S3
	// endpoint that stalls without timing out) would otherwise wedge the
	// per-cluster backup lock forever (B13). When the limit is hit the
	// process' context is cancelled, CommandContext kills wal-g, and the
	// caller releases the lock. Zero falls back to the built-in default.
	MaxDuration time.Duration `koanf:"max_duration"`
}

type StorageConfig struct {
	DiskTempPath          string  `koanf:"disk_temp_path"`
	BackupSpaceMultiplier float64 `koanf:"backup_space_multiplier"`
}

type SandboxConfig struct {
	HostDriverEnabled bool          `koanf:"host_driver_enabled"`
	DockerSocket      string        `koanf:"docker_socket"`
	WorkDir           string        `koanf:"work_dir"`
	HardTTL           time.Duration `koanf:"hard_ttl"`
	GcInterval        time.Duration `koanf:"gc_interval"`
}

type MetricsConfig struct {
	Listen string `koanf:"listen"`
}

type StateConfig struct {
	Path string `koanf:"path"`
}

type LogsConfig struct {
	Level  string `koanf:"level"`
	Format string `koanf:"format"`
}

type UpdateConfig struct {
	Enabled       bool   `koanf:"enabled"`
	URL           string `koanf:"url"`
	CosignKeyPath string `koanf:"cosign_key_path"`
	VersionPin    string `koanf:"version_pin"`
}

type DriftConfig struct {
	Mode string `koanf:"mode"` // report-only | pause-on-drift | enforce
}

type RestoreConfig struct {
	DatadirSafetyMultiplier float64 `koanf:"datadir_safety_multiplier"`
	// Upgrade declares which PG-major-version binaries are available
	// on this agent's host so the console can offer pg_upgrade as an
	// upgrade-test method. Each entry maps a major version string
	// ("16", "17", …) to the directory containing pg_upgrade,
	// pg_ctl, postgres, etc. for that version.
	Upgrade UpgradeBinaries `koanf:"upgrade"`
}

// UpgradeBinaries declares the per-major-version Postgres bin dirs
// the agent can use as `--old-bindir` / `--new-bindir` for pg_upgrade.
// Empty (the default) means the agent reports
// `upgrade_methods=[dump-restore]` only — pg_upgrade is rejected with
// a clear message at the worker so the operator can either install
// the missing binaries or fall back to dump-restore.
type UpgradeBinaries struct {
	BinDirs map[string]string `koanf:"bin_dirs"`
}

// Defaults returns the production-default config (development-friendly enough
// to run on a developer laptop with sane bind addresses).
func Defaults() *Config {
	return &Config{
		Console: ConsoleConfig{
			URL:                 "https://console.pgbelaycrew.local:443",
			CertPath:            "/etc/pgbelaycrew/agent.crt",
			KeyPath:             "/etc/pgbelaycrew/agent.key",
			CAPath:              "/etc/pgbelaycrew/console-ca.pem",
			HeartbeatInterval:   10 * time.Second,
			ReconnectMaxBackoff: 60 * time.Second,
			SubjectCN:           "console.pgbelaycrew.local",
		},
		Postgres: PostgresConfig{
			SocketDir:         "/var/run/postgresql",
			ObserverRole:      "pgbelaycrew_observer",
			StatsInterval:     30 * time.Second,
			DiscoveryInterval: 5 * time.Minute,
			DiscoveryCacheTTL: 4 * time.Minute,
		},
		WalG: WalGConfig{
			BinaryPath:  "/usr/local/bin/wal-g",
			ConfigFile:  "/etc/pgbelaycrew/walg.json",
			WrapperDir:  "/var/lib/pgbelaycrew/walg",
			LogDir:      "/var/log/pgbelaycrew/walg",
			MaxDuration: 6 * time.Hour,
		},
		Storage: StorageConfig{
			DiskTempPath:          "/var/lib/pgbelaycrew/tmp",
			BackupSpaceMultiplier: 4.0,
		},
		Sandbox: SandboxConfig{
			HostDriverEnabled: false,
			DockerSocket:      "/var/run/docker.sock",
			WorkDir:           "/var/lib/pgbelaycrew/sandbox",
			HardTTL:           4 * time.Hour,
			GcInterval:        5 * time.Minute,
		},
		Metrics: MetricsConfig{Listen: "127.0.0.1:9234"},
		State:   StateConfig{Path: "/var/lib/pgbelaycrew/agent_state.db"},
		Logs:    LogsConfig{Level: "info", Format: "json"},
		Update:  UpdateConfig{Enabled: false, URL: "https://updates.pgbelaycrew.io/agent/manifest.json"},
		Drift:   DriftConfig{Mode: "report-only"},
		Restore: RestoreConfig{DatadirSafetyMultiplier: 2.0},
	}
}

// Manager wraps the active config and supports hot reload via SIGHUP.
type Manager struct {
	path string
	mu   sync.RWMutex
	live atomic.Pointer[Config]
}

// NewManager loads `path` (TOML) merged with environment variables. Missing
// file = defaults only.
func NewManager(path string) (*Manager, error) {
	m := &Manager{path: path}
	if err := m.Reload(); err != nil {
		return nil, err
	}
	return m, nil
}

// Path returns the TOML file this manager loads from ("" when running on
// defaults+env only). Used by the console-driven agent.toml apply.
func (m *Manager) Path() string { return m.path }

// Get returns a snapshot of the current config. Callers must treat the
// returned value as immutable.
func (m *Manager) Get() *Config {
	if c := m.live.Load(); c != nil {
		return c
	}
	return Defaults()
}

// Reload re-parses the TOML file and the environment. Atomic swap on
// success; on failure the previous config stays live.
func (m *Manager) Reload() error {
	cfg := Defaults()
	k := koanf.New(".")
	// File is optional in dev; required in production wrappers (CLI).
	if m.path != "" {
		if _, err := os.Stat(m.path); err == nil {
			if err := k.Load(fileprov.Provider(m.path), toml.Parser()); err != nil {
				return fmt.Errorf("parse %s: %w", m.path, err)
			}
		}
	}
	// Map PGBC_AGENT_FOO_BAR → foo.bar.
	if err := k.Load(envprov.Provider("PGBC_AGENT_", ".", func(s string) string {
		s = strings.TrimPrefix(s, "PGBC_AGENT_")
		return strings.ReplaceAll(strings.ToLower(s), "_", ".")
	}), nil); err != nil {
		return fmt.Errorf("env: %w", err)
	}
	if err := k.Unmarshal("", cfg); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}
	// Sidecar fallback: when console.url isn't pinned in TOML or env,
	// read it from the file `enroll` writes next to the cert. That's
	// what makes `pgbelaycrew-agent enroll --token=pgbcv1.…` self-
	// sufficient: the token carries the URL, enroll persists it, and
	// every subsequent CLI invocation picks it up here without the
	// operator touching agent.toml.
	if cfg.Console.URL == "" && cfg.Console.CertPath != "" {
		urlPath := filepath.Join(filepath.Dir(cfg.Console.CertPath), "console-url")
		// #nosec G304 -- urlPath is derived from the operator-configured
		// CertPath; the "console-url" leaf is a fixed name written by enroll.
		if data, err := os.ReadFile(urlPath); err == nil {
			candidate := strings.TrimSpace(string(data))
			// C10: a writable secrets dir would otherwise let a local
			// attacker repoint the console. Only adopt a syntactically
			// valid https:// URL with no control characters; anything else
			// is ignored (Validate() then fails closed on the empty URL).
			if err := validateConsoleURL(candidate); err != nil {
				return fmt.Errorf("sidecar console-url %s: %w", urlPath, err)
			}
			cfg.Console.URL = candidate
		}
	}
	m.mu.Lock()
	m.live.Store(cfg)
	m.mu.Unlock()
	return nil
}

// validateConsoleURL enforces the trust requirements for a console URL
// adopted from the operator-writable sidecar file (C10): it must be a
// non-empty, parseable, absolute https:// URL with a host and no embedded
// control characters (which could smuggle CR/LF into log lines or
// downstream parsers).
func validateConsoleURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("empty")
	}
	for _, r := range raw {
		if r == unicode.ReplacementChar || unicode.IsControl(r) {
			return fmt.Errorf("contains control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("unparseable: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("scheme must be https (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("missing host")
	}
	return nil
}

// Validate checks invariants required at startup.
func (c *Config) Validate() error {
	if c.Console.URL == "" {
		return fmt.Errorf("console.url is required")
	}
	if c.State.Path == "" {
		return fmt.Errorf("state.path is required")
	}
	if c.Storage.BackupSpaceMultiplier < 1 {
		return fmt.Errorf("storage.backup_space_multiplier must be >= 1")
	}
	if c.Console.HeartbeatInterval < time.Second {
		return fmt.Errorf("console.heartbeat_interval must be >= 1s")
	}
	return nil
}

// Redact returns a deep copy with secret-like fields masked, suitable for
// the `config print --redact` CLI.
func (c *Config) Redact() *Config {
	clone := *c
	if clone.Console.HTTPSProxy != "" {
		clone.Console.HTTPSProxy = "<redacted>"
	}
	if clone.Postgres.DSN != "" {
		clone.Postgres.DSN = "<redacted>"
	}
	if clone.WalG.Env != nil {
		out := make(map[string]string, len(clone.WalG.Env))
		for k, v := range clone.WalG.Env {
			// Route through the shared secret-key taxonomy (C5/G9) instead
			// of the old weaker substring check that missed _PWD/_AUTH/
			// _PRIVATE and over-redacted *_KEY_ID.
			if secretscrub.IsSecretKey(k) {
				out[k] = "<redacted>"
			} else {
				out[k] = v
			}
		}
		clone.WalG.Env = out
	}
	return &clone
}
