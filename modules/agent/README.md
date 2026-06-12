# pgBelayCrew Agent

The local guardian for a single PostgreSQL instance: wraps WAL-G,
runs verifications, executes restorations on console command, and never
exposes a public port.

## Highlights

- Static Go binary, distributed as `.deb`, `.rpm`, tarball, Docker, Homebrew.
- mTLS-only outbound connection to the console; pull-only.
- Local SQLite state — the agent keeps cron-driven backups running even
  when the console is unreachable.
- Configuration via `/etc/pgbelaycrew/agent.toml`, hot-reloaded on `SIGHUP`.
- Prometheus exporter on `127.0.0.1:9234`.

## Layout

```
modules/agent/
├── cmd/agent/                entrypoint (cobra CLI)
├── internal/
│   ├── cli/                  command tree
│   ├── config/               koanf TOML + env
│   ├── controlplane/         mTLS gRPC client, heartbeats, ack registry
│   ├── discovery/            PostgreSQL discovery + health
│   ├── backups/              wal-g wrapper + cron + archive script
│   ├── configadvisor/        snapshot, dry-run, apply, drift
│   ├── verify/               L1 / L2 / L3 / L4 pipelines
│   ├── sandbox/              Docker + host driver
│   ├── restore/              sandbox / recover-data / takeover / emergency
│   ├── restorepoints/        SQL + pre_state_snapshot
│   ├── runtime/              logger, signals, lockfile, diag
│   ├── store/                SQLite (modernc.org/sqlite, no CGO)
│   ├── metrics/              Prometheus collectors
│   └── supervisor/           goroutine-per-subsystem orchestrator
├── packaging/                .deb/.rpm scripts, AppArmor, SELinux, SQL helpers
├── systemd/                  unit file
└── .goreleaser.yaml
```

## Quick install (after release)

```bash
# Debian / Ubuntu
sudo apt install ./pgbelaycrew-agent_1.0.0_amd64.deb

# Provision the observer role.
sudo -u postgres psql -f /usr/share/pgbelaycrew/observer-role.sql

# Edit /etc/pgbelaycrew/agent.toml (set console URL + paths).

# Enroll.
sudo -u pgbelaycrew pgbelaycrew-agent enroll \
    --token <one-shot-token> \
    --console https://console.example.com

# Start.
sudo systemctl enable --now pgbelaycrew-agent
```

## CLI

```
pgbelaycrew-agent run                          # service mode
pgbelaycrew-agent version                      # version + commit + WAL-G
pgbelaycrew-agent enroll --token T --console U
pgbelaycrew-agent unenroll [--keep-logs]
pgbelaycrew-agent config check                 # validate config
pgbelaycrew-agent config print [--redact]
pgbelaycrew-agent diag                         # quick environment check
pgbelaycrew-agent doctor                       # propose fixes
pgbelaycrew-agent update check
pgbelaycrew-agent update apply
```

## See also

Operator-facing guides: [`docs/install.md`](../../docs/install.md) (agent install),
[`docs/configure.md`](../../docs/configure.md) (`agent.toml` reference),
[`docs/build.md`](../../docs/build.md) (building packages).
