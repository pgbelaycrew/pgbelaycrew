# pgBelayCrew — Validation Harness

> Single-host Docker stack to exercise backend + agent + UI end-to-end against
> real PostgreSQL targets, real S3 (MinIO), and real OIDC (Dex). Design
> rationale and scope are in [`SPEC.md`](SPEC.md). Do not read this file as
> design — read it as the operator runbook for the harness defined there.

**WARNING — local-only.** This stack ships dev secrets in plain text, runs
HTTP without TLS, and binds Dex / MinIO consoles on loopback. **Never expose
any of these ports beyond `127.0.0.1`.**

---

## Quickstart

```bash
cd validation

# 1. One-shot prep: generate dev PKI, copy .env, sanity check.
./scripts/bootstrap.sh

# 2. Bring the stack up (default profile — destructive scenarios excluded).
docker compose up -d

# 3. Init (first run) or Unseal (subsequent runs) the master key.
./scripts/seal-init.sh

# 4. Mint enrollment tokens and enrol the three agents.
./scripts/enroll-agents.sh

# 5. Run the smoke scenarios.
./scripts/smoke.sh
```

Open the UI at <http://localhost> and sign in via Dex with
`admin` / `admin`.

To stop and wipe everything:

```bash
./scripts/reset.sh          # docker volumes + PKI; preserves .env
./scripts/reset.sh --all    # also removes .env (next bootstrap re-creates from .env.example)
```

Use `--all` when you need a totally clean slate — for example after
changing `PGBC_SEAL_PASSWORD` or any other operator-customised value
in `.env` and wanting the harness to fall back to defaults.

To run the destructive scenarios (real-restore, emergency takeover):

```bash
docker compose --profile destructive up -d
PGBC_VALIDATE_DESTRUCTIVE=1 ./scripts/smoke.sh 11
```

---

## Ports

| URL | Service |
|---|---|
| <http://localhost> | **UI + Console** behind HAProxy (single origin, same as prod). UI is the default backend; `/api/`, `/pki/`, `/api/v1/healthz` route to the console. |
| <http://localhost:9091/metrics> | Console Prometheus metrics (direct, ad-hoc) |
| <http://localhost:9092> | Prometheus (host port shifted from 9090 to dodge a local collision) |
| <http://localhost:5556> | Dex OIDC |
| <http://localhost:9001> | MinIO console |
| <http://localhost:8025> | MailHog (SMTP sink) |
| <http://localhost:8081> | Webhook sink |

Internal ports (not bound to host): UI Vite dev server `5173`, console
HTTP `8080` and gRPC `9090`, three agent metrics endpoints on `9234` each.
Reach them via `docker exec` or by curling through the haproxy frontend.

---

## Topology

- **cluster-A** — single-node target (`pg-a-primary` + `agent-a-primary`).
- **cluster-B** — replicated target (`pg-b-primary` → `pg-b-standby` +
  `agent-b-primary` + `agent-b-standby`).
- **console-pg** — backend's own state DB, separate from the targets.
- **minio** — backups land in `pgbc-backups-cluster-a` and
  `pgbc-backups-cluster-b`; audit exports land in `pgbc-audit-export` (WORM).

See [`SPEC.md`](SPEC.md) §3 for the full diagram.

---

## Default credentials

| User | Password | Roles |
|---|---|---|
| admin@pgbelaycrew.local | admin | admin |
| operator@pgbelaycrew.local | admin | operator |
| viewer@pgbelaycrew.local | admin | viewer |

| Service | Username | Password |
|---|---|---|
| MinIO console | pgbcadmin | pgbcadmin12345 |
| Console state DB | pgbc | pgbc |

---

## Scenarios

Runbooks live in [`scenarios/`](scenarios/). Numbering matches `SPEC.md` §7.

| # | Title | Automation |
|---|---|---|
| 01 | Cold boot | smoke |
| 02 | Cluster + agent enrollment | smoke |
| 03 | Storage backend declare + probe + rotate | smoke |
| 04 | Backup policy + manual run + SSE | smoke |
| 05 | Discovery + drift detection | manual |
| 06 | Config Advisor end-to-end | manual |
| 07 | Verification L1 + L2 (Docker) | smoke |
| 08 | Restore points (light / safe / paranoid) | smoke |
| 09 | Restore — sandbox + recover-data | smoke |
| 10 | Restore — drill (full cluster) | manual |
| 11 | Restore — emergency (destructive, gated) | manual, gated |
| 12 | Multi-approval cluster delete | manual |
| 13 | Audit log hash-chain + CSV export + WORM export | smoke |
| 14 | Compliance bundle (SOC2 + ISO27001) | smoke |
| 15 | SSE + webhooks + SMTP | smoke |
| 16 | Prometheus scrape health + sample queries | manual |
| 17 | Reset & idempotency | smoke |

---

## Master key (sealed)

The console no longer accepts a master key from env. On first boot the
seal manager reports `state=uninitialized`; on every subsequent boot it
reports `state=sealed` and refuses encrypted-data routes (`503 +
X-Pgbc-Sealed: true`) until the operator submits the unseal password.

For the validation harness, that's automated:

```bash
./scripts/bootstrap.sh         # one-time: docker check, .env, PKI
docker compose up -d
./scripts/seal-init.sh         # runs Init on first run, Unseal afterwards
./scripts/enroll-agents.sh
./scripts/seed-data.sh
./scripts/smoke.sh
```

`seal-init.sh` reads `PGBC_SEAL_PASSWORD` from `.env` (default
`validation-dev-unseal-password`) and is idempotent — re-running it
when the system is already unsealed is a no-op. The lazy CA wiring on
the backend means the agent gRPC plane comes up in the same process
as soon as Init/Unseal succeeds; **no console restart is required**.

## Managed-PG containers + agent enrollment

Each `pgbc-pg-*` container runs a supervisor that brings PG up, then
hands off PID 1 to the embedded agent. The agent fails fast on a
missing client certificate, so the supervisor **waits** for
`/var/lib/pgbelaycrew/cert/agent.crt` to appear before handing off —
PG keeps serving and the container stays healthy. `enroll-agents.sh`
docker-execs into each running container and runs
`pgbelaycrew-agent enroll`, which writes the cert. The supervisor
notices, the agent starts. **No restart needed after enrollment.**

If the supervisor never gets to hand off (cert never appears),
`docker compose logs <container>` will show the
`[supervisor] no agent cert at … yet — waiting for enrollment`
line and stay there.

## Troubleshooting

**`./scripts/seal-init.sh` reports state=`unknown`** — the console
isn't reachable yet. Wait for `docker compose ps` to show
`pgbc-console` healthy and re-run.

**`/api/v1/seal/unseal` returns `invalid unseal password`** — your
`.env` `PGBC_SEAL_PASSWORD` no longer matches the password the
console was initialised with. Either restore the original password,
run `./scripts/reset.sh` to wipe the master_keys table and start over
with the current `.env` value, or `./scripts/reset.sh --all` to also
drop `.env` back to `.env.example` defaults.

**Agent stays `unenrolled`** — check `./scripts/enroll-agents.sh` output. The
console must be `up`, `console-pg` migrated, and seal state must be
`unsealed` (run `./scripts/seal-init.sh` if not). Re-run; the script
is idempotent (uses `--force`).

**`pgbc-pg-*` container stuck `Up (healthy)` but agent never starts** —
the supervisor is parked on `[supervisor] no agent cert at … yet —
waiting for enrollment`. Run `./scripts/enroll-agents.sh`; the
supervisor will pick up the cert and exec the agent automatically.

**Image rebuild needed after editing the supervisor** — the
entrypoint script (`docker/scripts/pg-with-agent-entrypoint.sh`) is
baked into the managed-pg image. Rebuild with
`docker compose build pg-a-primary pg-b-primary pg-b-standby`
(or `docker compose up -d --build`) before bouncing.

**MinIO `pgbc-audit-export` bucket not WORM** — your MinIO image is older
than the pin in `docker-compose.yml`; do not downgrade.

**Mac M-series Docker exhausting RAM** — lower the managed-pg
`shared_buffers` in `config/managed-pg/postgresql.conf`. The harness assumes
≥ 6 GB available to Docker.

**Apple Silicon: WAL-G binary not arm64** — make sure `WALG_VERSION` in
`.env` resolves to a release with arm64 assets; the Dockerfile targets both
arches via buildx.
