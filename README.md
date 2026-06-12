# pgBelayCrew

A control plane for PostgreSQL backups that makes restores **measurable, repeatable, and auditable**.

Most teams running self-hosted PostgreSQL have a backup pipeline (typically [wal-g](https://github.com/wal-g/wal-g)) and a folder of restore runbooks nobody has tested. The first time someone needs to restore is during the incident, with commands they don't remember, against a clock that won't stop. pgBelayCrew is the operational layer on top of wal-g that fixes the four problems that make this hard:

- **Restoring is stressful.** Few-step wizards with explicit dry-runs, sandboxed restores you can browse before promoting, second-person approval for anything that touches production.
- **Backups are never tested.** Verifications run on a schedule (or after every full backup) — the system spins up a disposable instance, restores into it, runs assertions, and emits a signed attestation.
- **Compliance is opaque.** A live dashboard mapped to SOC 2, ISO/IEC 27001, HIPAA, GDPR, and PCI DSS, plus on-demand audit bundles. Auditors get evidence in five minutes, not five days.
- **RTO/RPO are theoretical.** Real numbers, measured on real data, recorded per restore drill, charted over 90 days.

## Try it in 5 minutes

The repo ships a self-contained Docker stack — real PostgreSQL clusters, real MinIO, real OIDC, real agents — that exercises every code path end-to-end:

```bash
cd validation
./scripts/bootstrap.sh        # generate dev PKI + .env
docker compose up -d          # PG + MinIO + Dex + console + agents
./scripts/enroll-agents.sh    # mint enrollment tokens, attach the 3 agents
./scripts/smoke.sh            # run the smoke scenarios
```

Open <http://localhost> and sign in via Dex with `admin` / `admin`. To wipe everything: `./scripts/reset.sh`. Full operator guide and the 17 end-to-end scenarios are in [`validation/README.md`](validation/README.md).

## Who this is for

DevOps / SRE teams running between 1 and ~50 self-hosted PostgreSQL clusters, often with compliance pressure (SOC 2, ISO, HDS, PCI). It's **not** for managed PostgreSQL (RDS, Cloud SQL, Azure Database) — those vendors own the backup pipeline.

## What it does

The control plane organizes the operator's day around four primitives. Each maps to a top-level area in the UI.

| Primitive | What the operator gets |
|---|---|
| **Cluster** | One PostgreSQL deployment (single node or primary + standby), discovered via an enrolled agent. The dashboard surfaces health, configuration findings, RPO/RTO, and recent activity. |
| **Backup** | Scheduled or on-demand full / delta backups via wal-g. Live progress, real archive sizes, retention policy enforced server-side. |
| **Restore point** | A named anchor (`pg_create_restore_point` + optional companion full + optional verification). Four modes: `light` (marker only) · `enough` (delta + marker) · `safe` (full + marker) · `paranoid` (full + marker + L2 verification). |
| **Restore run** | Four intents the wizard exposes — `sandbox` (read-only side-cluster), `recover-data` (selective table copy-back), `restore-cluster` (drill or real takeover), `emergency` (fast takeover for true incidents). A single second-person approval gates the destructive paths. |

Surrounding those four:

- **Verifications** — L1 (basebackup checksum) → L2 (full sandbox restore + assertions) → L3 (regression suite) → L4 (multi-cluster). Configurable per-level cron OR auto-trigger after every scheduled full backup, mutually exclusive.
- **Configuration advisor** — 15 rules sourced from the [PostgreSQL continuous-archiving docs](https://www.postgresql.org/docs/current/continuous-archiving.html) and the [wal-g PostgreSQL guide](https://github.com/wal-g/wal-g/blob/master/docs/PostgreSQL.md). Flags real misconfiguration (`archive_mode=off`, `full_page_writes=off`, missing `%p` in `archive_command`, `data_checksums=off`, recent archiver failures, …) with severity, impact, and the exact `ALTER SYSTEM` to fix it.
- **Storage backends** — S3-compatible bucket registry (AWS, Scaleway, OVHcloud, MinIO, R2, …) with credential rotation, versioning + Object Lock probes, and a read-only bucket explorer.
- **Audit log** — every action (login, backup trigger, restore approval, configuration change, waiver, …) appended to a hash-chained log. Verifiable on demand, exportable as a signed bundle.
- **Compliance** — 31 controls across 5 frameworks, all evaluated by real DB queries (no mocked status), per-cluster matrix, gap register with waiver workflow, 90-day trend.

## What it explicitly does NOT do

- **It is not a backup tool.** wal-g does the I/O. We orchestrate it.
- **It is not a high-availability tool.** Failover, replication topology, and quorum stay with Patroni / repmgr / pg_auto_failover.
- **It is not a monitoring tool.** Prometheus + Grafana own infrastructure metrics; we expose `/metrics` for them but don't replace them.
- **It is not multi-database.** PostgreSQL only. No MySQL, no MongoDB.
- **It is not multi-tenant in V1.** One organization per deployment.
- **It does not integrate with GRC tools** (Vanta, Drata, Tugboat). It exports — auditors download bundles, GRC ingests them.
- **No managed PostgreSQL** (RDS, Cloud SQL). Those vendors own the backup pipeline.
- **No Windows agent.** Linux only in V1.

## How it fits together

Three components, deployed independently:

```
┌────────────────────────────────┐
│   Console  (Go + Svelte UI)    │   ← operators, auditors hit this
│   REST + SSE for humans        │
│   gRPC mTLS for agents         │
└──────┬─────────────────────────┘
       │
       │ gRPC (agent dials in)
       │
┌──────┴───────┐  ┌──────────────┐
│   Agent      │  │   Agent      │   ← one per PG host
│   (Go +      │  │   (Go +      │     wraps wal-g, runs SQL,
│    wal-g)    │  │    wal-g)    │     reports back
└──────┬───────┘  └──────┬───────┘
       │                 │
       ▼                 ▼
   PostgreSQL        PostgreSQL
       │                 │
       └────────┬────────┘
                ▼
           S3 / MinIO         ← backup destination
           (versioning +
            Object Lock)
```

The **agent** is small on purpose: it's a daemon that wraps wal-g, exposes a gRPC stream the console pulls work from, and emits real-time progress. It never holds long-lived state — restartable from the console's job queue.

The **console** is the source of truth for everything *operational*: policies, audit log, schedules, RBAC. PostgreSQL clusters themselves remain the source of truth for *data*.

## Trade-offs you'll see if you read the code

These are decisions worth knowing about — they shaped the system and they're not visible from the surface:

- **REST for humans, gRPC for agents.** No gRPC exposed to the browser. The contract for the UI is OpenAPI 3.1; the contract for agents is `.proto` files in [`proto/`](proto/). Drift between the two is blocked at CI.
- **Append-only as the default.** Audit, attestations, configuration history, restore runs, verifications — none of them have DELETE endpoints. State changes; rows don't disappear.
- **Stateless workers, durable jobs.** Long operations (backup, verification, restore) are [`river`](https://github.com/riverqueue/river) jobs, not detached goroutines. Console crashes mid-restore? The job resumes when it comes back.
- **Compliance status comes from real evaluators.** Every control is a real SQL query against state we own (verification runs, backup runs, audit chain, storage probes). No mocked statuses. The next audit is at most one DB query stale.
- **The console is the safety story.** mTLS pins agent identity. OIDC + RBAC pins human identity. Storage credentials are encrypted at rest with a wrapped DEK. Destructive actions need a single approval from a second person (the requester can never approve their own request), with a human-readable reason that lands in the audit log.
- **Validation harness is real, not synthetic.** [`validation/`](validation/) is a Docker compose stack of real PostgreSQL, real MinIO, real Dex (OIDC), real agents. The 17 scenarios in `validation/scenarios/` describe what passes end-to-end.

## Repository map

```
docs/                   Operator-facing guides: install, configure, user, build.
proto/                  Console ↔ agent gRPC contracts.

modules/
├── backend/            Go console: REST + gRPC + workers + scheduler.
│   ├── openapi/v1.yaml   ← contract source of truth
│   └── migrations/       ← goose schema (currently 17 migrations)
├── agent/              Go agent: wal-g wrapper, gRPC client.
└── ui/                 SvelteKit 2 console UI.
    └── BACKEND-INTEGRATION.md   ← how the mock client became the real one

validation/             Docker-compose stack + 17 end-to-end scenarios.
```

## Where to go next

| You are… | Read this |
|---|---|
| Operator installing pgBelayCrew | [`docs/install.md`](docs/install.md) — split per component, validation harness as quick-start |
| Operator configuring an existing install | [`docs/configure.md`](docs/configure.md) — console env vars + agent `agent.toml` |
| Operator running the day-to-day | [`docs/user-guide.md`](docs/user-guide.md) — clusters, backups, restore points, restore runs, verifications, audit, compliance |
| Operator with a broken thing | [`docs/troubleshooting.md`](docs/troubleshooting.md) — agent enrollment, certs, backups, restores, console DB, sealed master key (init / unseal / rotate / revoke) |
| Operator running pgBelayCrew in production | [`docs/production-readiness.md`](docs/production-readiness.md) — compatibility matrix, NTP, secrets management, OIDC walkthroughs (Auth0 / Okta / Entra / Keycloak), DR, capacity, observability, air-gapped, upgrade/rollback, network reference, supply chain |
| Release engineer building artifacts | [`docs/build.md`](docs/build.md) — `make packages` + `make images` + multi-arch with buildx |
| Auditor / compliance | Sign in, hit `/clusters/<id>/compliance` — every control links to its evidence |
| Engineer making a change | [`modules/backend/openapi/v1.yaml`](modules/backend/openapi/v1.yaml) (contract) and the per-module READMEs under [`modules/`](modules/) |

## License

AGPL v3
