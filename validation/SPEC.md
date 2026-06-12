# pgBelayCrew — Validation Environment Spec

> Design-only document. Describes a Docker-based validation stack to exercise
> as many of the 12 backend epics + 9 agent epics as feasible end-to-end on a
> single workstation. **No code is delivered by this spec** — it defines scope,
> topology, services, scenarios, and explicit non-goals so that implementation
> can be reviewed and approved before any compose / script lands.

- **Status**: draft v0.2 — open questions resolved (see §10)
- **Date**: 2026-05-03
- **Scope owner**: validation/ (this folder)
- **Sources**:
  - `specs/spec-pgbelaycrew-console.md`
  - `specs/spec-addendum-config-advisor.md`
  - `docs/IMPLEMENTATION-STATUS.md` (BE-01 → BE-12)
  - `docs/AGENT-IMPLEMENTATION-STATUS.md` (AG-01 → AG-09)
  - `modules/backend/docker-compose.dev.yml` (existing dev compose — superset here)
  - `modules/backend/scripts/dex-config.yaml` (reused)
  - `proto/agent.proto`

`modules/ui-mockup/` is **explicitly ignored** per the validation request.

---

## 1. Mission

Stand up a single-host Docker stack that runs the **real** backend, **real**
agent, **real** UI, against **real** PostgreSQL targets and a **real**
S3-compatible store, with a **real** OIDC IdP, so that every critical user
journey — from operator login through backup, verification, restore-point
creation and emergency restore — can be executed and observed without any
mocks.

This is a **functional validation harness**, not:

- a CI integration test runner (the backend already has testcontainers for
  per-package tests; this stack is operator-driven, not test-runner-driven),
- a load / soak rig (k6 scenarios live in `modules/backend/loadtest/`),
- a production-shaped deployment (no Helm, no Kubernetes, no real TLS, no
  KMS, no HA).

The harness is the place where a human can answer *"does feature X actually
work end-to-end against a non-mocked stack?"* in under 10 minutes from a clean
checkout.

---

## 2. What is covered

The harness covers each epic with one or more concrete, observable scenarios.
A green check below means *"this scenario can be exercised in the harness"*,
not *"this scenario is automated"*. Automation level for each scenario is
declared in §7.

### 2.1 Backend epics

| Epic | Title | Covered | Scenario(s) |
|---|---|---|---|
| BE-01 | Foundations, OpenAPI, CI/CD | ✓ | login → `/api/v1/healthz`, `/api/v1/version`, `/metrics` reachable; OpenAPI served; idempotency-key replay |
| BE-02 | Auth OIDC, RBAC, PKI mTLS, multi-approval | ✓ | Dex login as `admin` / `operator` / `viewer`, role-gated endpoints return 403, multi-approval on cluster delete |
| BE-03 | Clusters, agents, gRPC plane | ✓ | create cluster → mint enrollment token → agent enroll → mTLS handshake → heartbeat visible, agent revoke |
| BE-04 | Storage backends, encrypted creds | ✓ | declare MinIO backend, probe (list/put/get/delete), rotate credential 3-step |
| BE-05 | Backup orchestration | ✓ | create policy, trigger `POST /backups`, watch SSE progress, list backups, retention dry-run |
| BE-06 | Configuration Advisor | ✓ | receive snapshot, see findings, propose diff, dry-run, apply, drift detection (manual edit on managed PG), rollback |
| BE-07 | Verifications L1–L4 | partial | L1 + L2 with Docker driver; L3 + L4 best-effort; L4 Kubernetes driver **not covered** (BE-07-12) |
| BE-08 | Restore orchestration (4 intents) | partial | sandbox + recover-data + drill covered; `restore-cluster:real` and `emergency` covered with destructive-mode opt-in only |
| BE-09 | Restore points | ✓ | create RP (light, safe, paranoid), TTL expiry forced via clock-skew env, diff, revert |
| BE-10 | Compliance / audit | ✓ | hash-chain verify, export CSV, evaluate SOC2 / ISO27001 controls, generate signed bundle |
| BE-11 | Real-time, webhooks | ✓ | SSE stream attached during backup, webhook delivery to a local sink container, Slack adapter dry-run |
| BE-12 | Hardening, release | partial | Prometheus + Grafana dashboards loadable; OTLP optional; release pipeline / cosign **not covered** |

### 2.2 Agent epics

| Epic | Title | Covered | Scenario(s) |
|---|---|---|---|
| AG-01 | Foundations | ✓ | binary in container, config TOML mounted, `agent diag`, `agent doctor` |
| AG-02 | Enrollment, mTLS, gRPC | ✓ | one-shot token enroll, cert + key materialize, reconnect after console restart |
| AG-03 | Discovery + heartbeat | ✓ | observer role created, discovery report visible in UI within 5 min |
| AG-04 | WAL-G backups | ✓ | full backup, WAL streaming, progress events |
| AG-05 | Config apply, drift | ✓ | snapshot → propose → apply via console → drift after manual edit |
| AG-06 | Verification (L1, sandbox cooperation) | partial | L1 covered; sandbox cooperation tested via Docker driver on the agent host (not host-driver) |
| AG-07 | Restore | partial | sandbox + recover-data + drill covered |
| AG-08 | Restore points | ✓ | exec SQL, capture pre-state |
| AG-09 | Hardening (signed updates, packaging) | not covered | release / `.deb` / cosign not exercised in harness |

### 2.3 UI

The UI runs the **real** SvelteKit build (not the mockup) pointed at the
harness backend. The intent is to manually walk EPIC-UI-01 → EPIC-UI-12
flows. UI E2E tests (Playwright) are **not** invoked from this harness —
they remain in `modules/ui/tests/`.

### 2.4 Out of scope

- `modules/ui-mockup/` — ignored as requested.
- Kubernetes deployments (Helm, KIND, k3d).
- Real TLS chain or public CA. mTLS between agent and console **uses a
  harness-generated dev CA** — this is a deliberate compromise; the cert path
  in code is the same as production, only the trust root differs.
- Production OIDC provider (Okta, Auth0). Dex with static password DB is the
  validation IdP.
- KMS-backed unsealing of the master key. The harness drives `/api/v1/seal/init` and `/api/v1/seal/unseal` with a fixed dev password from `.env` (`scripts/seal-init.sh`); production deployments collect the password through the UI's SealOverlay and never expose it to env or k8s secrets.
- Multi-region / HA Postgres for the console state.
- Real Slack / SMTP. A local sink container (`webhook.site` clone) collects
  outbound notifications.
- Performance, soak, chaos. Use `modules/backend/loadtest/` instead.
- Mobile UI testing.
- Goreleaser, cosign, SBOM, agent `.deb` / `.rpm` packaging validation.

---

## 3. Topology

```
                 ┌──────────────────────────────────────────────────┐
                 │  Host: developer workstation (docker engine)     │
                 │                                                   │
  Browser ──────►│ :5173  ui (sveltekit dev) ───► :8080 console     │
                 │                                  │                │
                 │                                  │ REST/SSE       │
                 │                                  ▼                │
                 │                            :9090 console-grpc     │
                 │                                  ▲                │
                 │                                  │ mTLS            │
                 │   ┌──────────────────────────────┼──────────────┐ │
                 │   │ cluster-A (single-node)      │              │ │
                 │   │   agent-A-primary ───────────┤              │ │
                 │   │   pg-A-primary                              │ │
                 │   │                              │              │ │
                 │   │ cluster-B (replicated)       │              │ │
                 │   │   agent-B-primary  ──────────┤              │ │
                 │   │   pg-B-primary ──► pg-B-standby             │ │
                 │   │   agent-B-standby ───────────┘              │ │
                 │   │            │                                │ │
                 │   │            └──► WAL-G ──┐                   │ │
                 │   └──────────────────────────┼──────────────────┘ │
                 │                              ▼                    │
                 │                      :9000 minio (S3)             │
                 │                                                   │
  Browser ──────►│ :5556 dex (oidc, http, no tls)                    │
                 │ :5432 console-pg     :9091 console-metrics         │
                 │ :9001 minio-console  :9090 prometheus              │
                 │ :8025 mailhog (smtp) :8081 webhook-sink            │
                 └──────────────────────────────────────────────────┘
```

All services live on a single user-defined bridge network `pgbc-validation`
so DNS resolution between containers uses container names. The browser hits
mapped host ports.

---

## 4. Services

Each row lists a service the compose file will define. Image, version, and
purpose are fixed; full env / volume layout is implementation detail of the
follow-up work and not part of this spec.

| Container | Image | Purpose | Notes |
|---|---|---|---|
| `console-pg` | `postgres:16-alpine` | Console state DB (`pgbelaycrew`) | named volume, healthcheck |
| `pg-A-primary` | custom (`postgres:16` + `wal-g` + observer init) | **Cluster A** — single-node target | mounts `walg.json` for cluster-A; no replication |
| `pg-B-primary` | custom (`postgres:16` + `wal-g` + observer init) | **Cluster B** — primary | replication slot for `pg-B-standby`, separate `walg.json` |
| `pg-B-standby` | custom (`postgres:16` + `wal-g`) | **Cluster B** — streaming replica | streams from `pg-B-primary`; promoted in restore-drill scenarios |
| `agent-A-primary` | built from `modules/agent/packaging/Dockerfile` | Agent for cluster-A primary | enrolls at boot via one-shot token script |
| `agent-B-primary` | built from `modules/agent/packaging/Dockerfile` | Agent for cluster-B primary | independent enrollment + cert |
| `agent-B-standby` | built from `modules/agent/packaging/Dockerfile` | Agent for cluster-B standby | independent enrollment + cert |
| `minio` | `quay.io/minio/minio:RELEASE.2024-09-22T00-33-43Z` | S3-compatible object store | versioning enabled on backup buckets; **WORM enabled on `pgbc-audit-export`** |
| `minio-init` | `quay.io/minio/mc:latest` | One-shot bucket creation | creates `pgbc-backups-cluster-a`, `pgbc-backups-cluster-b`, `pgbc-audit-export` (object-lock + governance retention), `pgbc-restore-stage` |
| `dex` | `dexidp/dex:v2.41.1` | OIDC IdP, HTTP only, localhost | reuses `modules/backend/scripts/dex-config.yaml` |
| `console` | built locally on `up` from `modules/backend/deploy/Dockerfile` | The real backend under validation | runs migrations on boot, serves OpenAPI + REST + gRPC + metrics |
| `ui` | built from `modules/ui/` (Vite dev server) | Real UI pointed at console | source-mounted for hot reload; no static profile in v0.1 |
| `prometheus` | `prom/prometheus` | Scrapes console + agents | scrape config covers `console:9091`, three agent metrics endpoints; operator queries via `:9090` directly (no Grafana) |
| `mailhog` | `mailhog/mailhog` | SMTP sink for BE-11-09 | UI on `:8025` |
| `webhook-sink` | `tarampampam/webhook-tester` (or equivalent) | Captures outbound webhooks for BE-11-06/07 | UI on `:8081` |

The custom managed-pg image is the only image that does not already exist in
the repo — it bundles `postgres:16` + `wal-g` (latest stable) + the
observer-role SQL already shipped at `modules/agent/packaging/sql/`. Image
buildx targets: `linux/amd64` and `linux/arm64`.

---

## 5. Choice of OIDC provider

**Dex** (`dexidp/dex:v2.41.1`) is the right fit:

1. **Cleartext HTTP on localhost is supported** — `web.http: 0.0.0.0:5556`
   binds plain HTTP, no TLS material required. Keycloak refuses several
   flows on plain HTTP without manual proxy-header tuning.
2. **Already integrated**: `modules/backend/scripts/dex-config.yaml` defines
   the static client `pgbelaycrew-console` with redirect
   `http://localhost:8080/api/v1/auth/callback` and three seeded users
   (admin / operator / viewer) — exactly the RBAC matrix BE-02 expects.
3. **Memory storage** keeps reset behavior trivial: `docker compose down`
   clears all sessions.
4. **No callback-domain restriction**: localhost works as-is, no `/etc/hosts`
   patching, no fake DNS, no TLS termination proxy.

Alternatives considered and rejected:

- **Keycloak** — heavier (JVM, ~700 MB image), realm import scripting needed,
  HTTP-only mode requires `KC_HTTP_ENABLED=true` and `KC_HOSTNAME_STRICT=false`
  with cookie-secure quirks; viable but not worth the cost when Dex already
  works.
- **Hydra (ORY)** — split with a separate consent app; too many moving parts
  for a validation harness.
- **Authentik / Zitadel** — same heaviness argument as Keycloak.

**Decision**: keep Dex, extend the existing `dex-config.yaml` only if the
validation needs additional connectors (e.g. a mock LDAP) — none required for
v0.1.

---

## 6. PKI for mTLS

The console requires real mTLS between agent and gRPC plane (BE-02-05/06,
BE-03-04). All PKI material is produced **inside** the console — no
external openssl bootstrap, no host-mounted PEM files:

- The internal CA is created on the first call to `/api/v1/seal/init`
  (`pki.LoadOrCreate`, `internal/auth/pki/ca.go`). The private key is
  encrypted at rest under the seal master key.
- The gRPC serving cert (`console`, SANs `console`, `localhost`) is
  minted on demand from the internal CA and held behind an atomic
  pointer; the renewal loop (`grpcsrv/certstore.go`) re-mints at 2/3 of
  lifetime without dropping in-flight streams.
- Agent enrollment uses the **real** flow: the agent calls `Enroll`
  with a `pgbcv1.…` compound token (`internal/auth/pki/enrollment.go`)
  that carries the SHA-256 SPKI fingerprint of the console CA, and the
  agent pins that fingerprint at TLS-handshake time. The console mints
  the agent client cert as part of enrollment. We do **not** pre-bake
  agent certs — that would bypass BE-02-08 / AG-02.
- A clean reset comes for free: `docker compose down -v` wipes
  `console-pg`, dropping the `pki_ca` row alongside everything else.

This is a deliberate property: the trust root is a dev CA *generated by
production code* in production conditions, so the same path that ships
to operators is the one validated here.

---

## 7. Validation scenarios

Each scenario is a numbered, runbook-style markdown file under
`validation/scenarios/`. They are **operator-driven** by default; a subset is
shell-automated by `validation/scripts/smoke.sh`.

| # | Title | Epics exercised | Automation |
|---|---|---|---|
| 01 | Cold boot — every service healthy, OpenAPI reachable, Dex login as admin | BE-01, BE-02 | smoke |
| 02 | Cluster create + agent enrollment — token mint, mTLS handshake, heartbeat visible | BE-02, BE-03, AG-01, AG-02 | smoke |
| 03 | Storage backend declare + probe + rotate | BE-04 | smoke |
| 04 | Backup policy + manual run + SSE relay + retention | BE-05, AG-04, BE-11 | smoke |
| 05 | Discovery + drift detection (manual `ALTER SYSTEM` on managed PG) | BE-06, AG-03, AG-05 | manual |
| 06 | Config Advisor: snapshot → propose → dry-run → apply → 24h surveillance shortcut | BE-06, AG-05 | manual |
| 07 | Verification L1 + L2 (Docker driver) | BE-07, AG-06 | smoke |
| 08 | Restore point: light + safe + paranoid | BE-09, AG-08 | smoke |
| 09 | Restore — sandbox + recover-data | BE-08, AG-07 | smoke |
| 10 | Restore — drill (full cluster) | BE-08, AG-07 | manual |
| 11 | Restore — emergency (destructive, opt-in via `docker compose --profile destructive up`) | BE-08, AG-07 | manual, gated |
| 12 | Multi-approval: cluster delete needs 2 approvers | BE-02, BE-03 | manual |
| 13 | Audit log: hash-chain verify, CSV export, S3 object-lock export | BE-10 | smoke |
| 14 | Compliance: SOC2 + ISO27001 control eval, signed bundle generation, share token | BE-10 | smoke |
| 15 | Real-time: SSE during backup, webhook delivery to sink, SMTP delivery to MailHog | BE-11 | smoke |
| 16 | Observability: Prometheus scrape targets all `up`, sample queries (backup_runs, agent_heartbeat_seconds, restore_runs_total) return data; manual `kill` of an agent flips its `up` to 0 within scrape interval | BE-12 | manual |
| 17 | Reset & idempotency: `reset.sh` brings stack back to scenario 01 in < 60 s | meta | smoke |

Each scenario file follows the structure:

```
## Goal
## Pre-conditions
## Steps (with curl / docker compose / UI clicks)
## Expected
## On failure — what to capture (logs, db dump, audit chain)
```

---

## 8. Layout (planned)

```
validation/
├── SPEC.md                     # this document
├── README.md                   # quickstart, ports, troubleshooting
├── docker-compose.yml          # full stack
├── docker-compose.destructive.yml # opt-in via `--profile destructive` (real-restore + emergency-takeover variants)
├── .env.example
├── .gitignore                  # pki/, *.log, mc state
├── config/
│   ├── dex-config.yaml         # extended copy if needed, else symlink
│   ├── prometheus.yml          # scrapes console + 3 agent metrics endpoints
│   ├── managed-pg/
│   │   ├── postgresql.conf
│   │   └── pg_hba.conf
│   ├── walg/
│   │   ├── cluster-a.json      # bucket pgbc-backups-cluster-a
│   │   └── cluster-b.json      # bucket pgbc-backups-cluster-b
│   └── agent/
│       ├── cluster-a-primary.toml
│       ├── cluster-b-primary.toml
│       └── cluster-b-standby.toml
├── docker/
│   └── managed-pg.Dockerfile   # postgres:16 + wal-g + observer role
├── seeds/
│   ├── observer-role.sql       # symlink to modules/agent/packaging/sql/
│   └── workload.sql            # tiny dataset for backup / restore demos
├── scripts/
│   ├── bootstrap.sh            # one-shot: .env (PKI is created by the console on first unseal)
│   ├── enroll-agents.sh        # mints token via console API, writes to agent volumes
│   ├── reset.sh                # docker compose down -v
│   └── smoke.sh                # runs scenarios marked `smoke`
└── scenarios/
    ├── 01-cold-boot.md
    ├── 02-cluster-enrollment.md
    ├── …                       # one per row in §7
    └── 17-reset-idempotency.md
```

---

## 9. Operator UX

The harness has **two** primary entry points:

```bash
# from validation/
./scripts/bootstrap.sh && docker compose up -d
./scripts/smoke.sh                      # green/red per scenario
```

and

```bash
docker compose down -v && ./scripts/reset.sh
```

Logging out, reverting to a clean state, and reproducing a failure must each
be a single command. No manual `kubectl`, no manual cert handling, no
`/etc/hosts` edits.

URLs surfaced in `README.md` after `up`:

- Console UI: <http://localhost:5173>
- Console API: <http://localhost:8080>
- Console metrics: <http://localhost:9091/metrics>
- Prometheus: <http://localhost:9090>
- Dex: <http://localhost:5556>
- MinIO console: <http://localhost:9001>
- MailHog: <http://localhost:8025>
- Webhook sink: <http://localhost:8081>

Default credentials are documented inline; harness is not security-hardened
and **must not be exposed beyond loopback**. README states this in its first
paragraph.

---

## 10. Decisions (resolved 2026-05-03)

| # | Question | Decision | Consequence |
|---|---|---|---|
| 1 | Console image source | **Build locally on `up`** from `modules/backend/deploy/Dockerfile` | Compose has a `build:` block; ~30 s rebuild on cold cache; no registry dependency |
| 2 | UI delivery | **Vite dev server with hot reload** | UI source mounted into the container; no static / nginx profile in v0.1 |
| 3 | Managed PG topology | **Two logical clusters: cluster-A (single-node) + cluster-B (primary + standby)** | 3 PG instances, 3 agents; covers single-node and replicated paths in one stack |
| 4 | Destructive scenario gating | **Compose profile `--profile destructive`** | Real-restore + emergency-takeover variants live in `docker-compose.destructive.yml`; never start with the default `up` |
| 5 | WAL-G version pin | **Latest stable** at implementation time (e.g. v3.x) | Single `ARG WALG_VERSION` in `docker/managed-pg.Dockerfile`; bump in a focused PR |
| 6 | Image architectures | **`linux/amd64` + `linux/arm64`** | `docker buildx` with both platforms; Apple Silicon devs avoid QEMU |
| 7 | Grafana | **Not shipped** — Prometheus only | Operator queries `prometheus:9090` directly; scenario 16 reframed around scrape targets + sample PromQL; saves ~250 MB image + provisioning code |
| 8 | Audit-log object-lock | **WORM on dedicated `pgbc-audit-export` bucket** | `minio-init` enables object-lock with governance retention on that bucket only; backup buckets stay versioned-without-WORM |

These decisions are now reflected in §3 (topology), §4 (services), §7
(scenarios), §8 (layout) and §9 (URLs). Any change reopens this section
with a new row, never silently rewrites a prior decision.

---

## 11. Out-of-scope reminder

This document **delivers no implementation**. The next step is review of
this spec; once accepted, follow-up work delivers `docker-compose.yml`,
`docker/managed-pg.Dockerfile`, `scripts/bootstrap.sh`, the scenarios files,
and the supporting config.

Items the harness will never grow into:

- automated regression suite (lives in `modules/*/tests/`),
- production deployment artifact,
- substitute for the Helm chart in `modules/backend/deploy/helm/`,
- anything that requires real public DNS or real TLS.
