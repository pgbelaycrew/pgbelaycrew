# Production readiness — what to nail before the first install

`install.md` walks you through provisioning the three components.
This doc covers the operational topics that bite **after** you've
got a green health check: what to monitor, how to recover when
things go wrong, what to plan for capacity, and how to fold
pgBelayCrew into your secrets / log / metrics pipelines.

If something here contradicts `install.md` or `configure.md`,
treat *those* as authoritative for the bare-minimum install — and
file a doc bug. This file is the depth pass.

---

## 1. Compatibility matrix

| Component             | Minimum   | Tested | Notes                                                                |
| --------------------- | --------- | ------ | -------------------------------------------------------------------- |
| Console state DB      | PG 14     | PG 16  | `pgcrypto` extension; `C` or `C.UTF-8` locale recommended.           |
| Managed clusters      | PG 13     | PG 16  | `wal-g` ≥ 3.0.0; agent enforces `archive_command` + `archive_mode`.  |
| `wal-g`               | 3.0.0     | 3.0.8  | Newer minor versions safe; cross-major requires re-test (3 → 4).     |
| Linux kernel (agent)  | 5.10      | 6.x    | systemd ≥ 247; older kernels break the systemd hardening directives. |
| Container runtime     | Docker 24 | 24, 27 | OCI-compliant; podman works.                                         |
| Kubernetes (console)  | 1.27      | 1.30   | The Helm chart is intentionally minimal; see §6.                     |

**Out of scope today:** Windows agents, managed PostgreSQL (RDS,
Cloud SQL, Azure Database) — see the README's "what it explicitly
does NOT do".

---

## 2. Console state DB prerequisites

The console's own DB is *not* one of the clusters you manage. It
holds the audit chain, the seal envelope, the encrypted storage
credentials, and every operational table.

- **Version**: PostgreSQL 14 minimum, 16 recommended. PG 17 builds
  green in CI but isn't yet pinned.
- **Locale / encoding**: `initdb --locale=C --encoding=UTF8` (or
  `C.UTF-8`). The audit chain canonicalises JSON before hashing;
  any locale-dependent collation in JSONB sort order would break
  chain replay across re-encoding.
- **Extensions**: `pgcrypto` (used for `gen_random_uuid()`). The
  migration fails fast if it's missing.
- **WAL configuration**: standard. The console DB is a regular
  Postgres workload — back it up like any other production DB
  (point-in-time, retain ≥ 30 days, **test the restore**).
- **pgBouncer**: `session` mode only. `transaction` mode breaks
  the advisory locks the restore worker uses to serialise
  per-cluster sandbox provisioning.
- **Connection limit**: console pool defaults to 50 (set via
  `PGBC_DB_MAX_CONNS`). Add headroom for concurrent psql sessions
  the operator opens against the same DB → `max_connections ≥
  pool + 20`.

---

## 3. NTP / clock sync — mandatory

mTLS, the audit hash chain, and the cert-rotation trust window
all depend on agreeing on the wall clock. **Every host** —
console, console DB, every agent host — must be NTP-synchronised
to within ±5 minutes.

- Use `chrony` (faster convergence) or `systemd-timesyncd`.
- Verify with `timedatectl status`; "System clock synchronized:
  yes" is the required state.
- Symptoms of skew: agent enrollment fails with "certificate not
  yet valid" or "certificate expired"; the audit chain verify
  endpoint reports a mismatch on rows whose timestamp is in the
  future relative to the verifier; the seal manager refuses to
  unseal when the master_keys row's `created_at` looks future-
  dated.

If you're running in air-gapped infrastructure (§9), pin a local
NTP source (a GPS appliance or a stratum-2 internal server). PTP
is overkill — millisecond accuracy is unnecessary.

---

## 4. Secrets management

There are four secret families. Each lands in a different place;
mixing them is a frequent failure mode.

| Secret                     | Where it lives                                                  | Rotation                                |
| -------------------------- | ---------------------------------------------------------------- | --------------------------------------- |
| `PGBC_SESSION_SECRET`      | k8s Secret / Vault / AWS Secrets Manager / `.env` permission 0600 | Rotation invalidates all sessions.      |
| `PGBC_OIDC_CLIENT_SECRET`  | Same as above                                                    | Driven by your IdP; rotate jointly.     |
| Storage-backend creds      | Encrypted under master key in the DB, declared in the UI         | UI workflow (`/credentials/rotate`).    |
| Unseal password            | **Corporate password manager / HSM / hardware token**            | `/master-keys/rotate` (one second-person approval). |

**Do not put the unseal password in env, files, or k8s Secrets.**
The whole point of the seal envelope is that an attacker who
exfiltrates the DB still doesn't get the master key — putting the
password next to the DB defeats this.

For Helm:

```yaml
existingSecret: pgbelaycrew-console
# Secret keys consumed:
#   DATABASE_URL
#   PGBC_SESSION_SECRET
#   PGBC_OIDC_CLIENT_SECRET
oidc:
  issuer: https://idp.example.com
  clientId: pgbelaycrew-console
  redirectUrl: https://pgbelaycrew.example.com/api/v1/auth/callback
```

The console refuses to start in `production` mode if any of those
three Secret values are missing or still set to the dev defaults
(`pgbelaycrew-dev-secret`, `pgbc:pgbc@…`, `localhost:5556`).

---

## 5. OIDC provider setup

pgBelayCrew authenticates humans *only* through OIDC; there is no
local user DB. The flow is standard Authorization Code + PKCE
with state. We require:

| Required | Notes                                                                |
| -------- | -------------------------------------------------------------------- |
| Scopes   | `openid profile email`                                               |
| Claims   | `sub` (stable user id), `email`, optional `name`                     |
| AMR      | Production refuses logins without an MFA-asserted AMR                |
| Redirect | `https://<console>/api/v1/auth/callback`                             |
| Logout   | Optional `end_session_endpoint`; if absent we clear the cookie only  |

### Per-provider notes

**Auth0** — create a Regular Web Application; under Connections
disable Database to force MFA-capable identity providers. Set
`OIDC_REDIRECT_URL` to the callback above. Rotate the client
secret yearly; pgBelayCrew has no built-in rotation reminder.

**Okta** — create an OIDC web app. Under Sign On → MFA add a
policy that requires factor enrollment for the pgBelayCrew app.
Map a custom claim if you want to pass group → role at login
(roadmap: not yet wired in V1).

**Microsoft Entra ID (Azure AD)** — Single-tenant app,
"Web" redirect URI, **ID tokens** enabled (we don't use the
access token). Conditional Access can enforce MFA without any
pgBelayCrew config; the AMR claim flows through.

**Keycloak** — built-in OIDC. Enable PKCE on the client (S256).
Configure the realm's Authentication flow to require OTP.
`profile` and `email` are default scopes; no extra mapping.

**Dex** — only used by the validation harness. Not for production.

If your IdP can't emit an MFA-asserted AMR, set
`PGBC_OIDC_MFA_REQUIRED=false` to bypass the claim assertion (use
only when MFA is enforced upstream and the IdP doesn't surface the
claim — otherwise you're disabling a real check). The legacy
behavior of bypassing via `PGBC_ENV=development` still works for
dev environments.

---

## 6. Disaster recovery for the console

Three failure modes to plan for. The agent fleet keeps cron
backups running independently of the console — if the console
dies, your data keeps flowing to S3.

### 6.1 Console DB lost

1. Restore the DB from your own backup (you do back this up,
   right? — see §2).
2. The seal manager comes up `sealed`; an admin runs Unseal with
   the *original* password.
3. Storage credentials and webhook secrets decrypt; agents
   re-connect on their next dial.
4. If the audit chain is intact, evidence resumes; if it's been
   tampered with, the verify endpoint reports the broken row id.

### 6.2 Master key password lost

There is no recovery path. The master key was wrapped under
that password and there is no escrow. Action:

1. Wipe the `master_keys` table.
2. Run Init with a new password.
3. Re-declare every storage backend (the DB still has wrapped
   credential blobs but no key to unwrap them).
4. Re-enroll every agent (the internal CA private key is wrapped
   under the master key; the new key won't unwrap the old CA).
5. The audit chain survives — `entry_hash` and `previous_hash`
   are not encrypted.

### 6.3 Console DB *and* master key both lost

Agents continue cron backups (their wal-g config is local, their
S3 creds are in their own JSON file). When you rebuild the
console:

1. Init the new console (new master key).
2. Re-declare storage backends.
3. Re-create clusters by re-enrolling agents (the agent's local
   state survives; only the central side is rebuilt).
4. Existing wal-g backups in S3 keep working — wal-g doesn't
   talk to the console.

**Do not** restore the old DB from a partial backup if you've
already created a new master key. The mismatch between the new
key and the old wrapped DEKs would surface as "unable to
decrypt" 503s on every encrypted-data endpoint.

---

## 7. Capacity planning

Targets at the documented "≤ 50 clusters" scale:

| Resource       | 10 clusters     | 50 clusters     | Scale knob                          |
| -------------- | --------------- | --------------- | ----------------------------------- |
| Console CPU    | 100 m           | 500 m           | River queue concurrency.            |
| Console RAM    | 256 MiB         | 768 MiB         | Mostly DB pool buffers + SSE fan.   |
| Console DB CPU | 100 m           | 500 m           | Audit + restore log writes.         |
| Console DB     | 1 GiB           | 10 GiB / year   | Audit log dominates. Bump retention only after sizing. |
| Network        | 5 Mbps egress   | 25 Mbps egress  | Long-lived gRPC streams + SSE.      |
| Long-lived TCP | 30 (3 / cluster) | 150 (3 / cluster) | Each agent dials once; SSE per UI tab. |

If you run tighter than the 50-cluster target you can drop
`PGBC_DB_MAX_CONNS` from 50 → 25 and the river queue concurrency
proportionally. Above 50 clusters, raise `PGBC_DB_MAX_CONNS` and
watch `pgxpool_acquire_wait_seconds` p99.

The agent's footprint is dominated by wal-g during a backup
(typically 200–500 MiB peak). Idle agents sit at ~30 MiB.

---

## 8. Observability

### 8.1 Logs

Both components emit structured JSON to stdout/journald:

- Console: `journalctl -u pgbelaycrew-console` or `docker logs`.
- Agent: `journalctl -u pgbelaycrew-agent`. Wal-g stderr is
  scrubbed in-process before logging — secrets shouldn't reach
  your aggregator, but treat the stream as sensitive anyway.

Recommended retention: 90 days hot, 1 year cold (matches the
default audit retention in the DB so an incident in month 11 can
still be cross-referenced).

Fields you'll grep on:
`level`, `component`, `cluster_id`, `agent_id`, `actor`,
`action`, `run_id`.

### 8.2 Metrics

`/metrics` on the console (default `:9091`) and the agent
(default `127.0.0.1:9234`). Both are unauthenticated — bind
metrics to a private interface or scrape with mTLS via a
sidecar. The agent is bound to loopback by default for exactly
this reason.

Useful queries:

- `pgbelaycrew_seal_state{state="sealed"}` — alert on > 0 for
  more than 5 minutes (excluding planned init).
- `pgbelaycrew_river_jobs{queue="backup",state="pending"}` —
  alert when this stays > 0 for 30 minutes.
- `histogram_quantile(0.99, sum by (le) (rate(pgxpool_acquire_wait_seconds_bucket[5m])))` —
  warn at 100 ms, page at 500 ms.
- `pgbelaycrew_agent_console_connected` — page on 0 for any
  cluster's primary agent for > 5 minutes.

### 8.3 Audit log

Hash-chained, append-only, retention 365 days by default
(`PGBC_AUDIT_RETENTION_DAYS`). Verify the chain monthly:

```bash
curl -fsSL https://<console>/api/v1/audit-log/verify \
     -H "Cookie: pgbc_session=…" | jq .
```

A non-`ok: true` response means tampering or a corrupt restore;
`brokenAtId` is the first divergent row.

---

## 9. Air-gapped deployment

Three changes from a connected install:

1. **Image mirroring.** Pull `ghcr.io/pgbelaycrew/console`,
   `ui`, `agent` to a connected jump-host, then push to your
   internal registry. Same for `postgres`, `dexidp/dex`, `minio`
   (if you use the harness pattern internally).

2. **Agent updates.** The auto-updater needs a signed manifest
   on an HTTPS endpoint your agents can reach. Stage the manifest
   on an internal mirror; the agent caches the cosign public key
   at startup so the air-gapped path is identical to the
   connected one.

3. **OIDC.** Run Keycloak (or another self-hosted OIDC) inside
   the gap. Dex is dev-only.

The console doesn't phone home. The only outbound traffic from a
default install is:
- agent → console (mTLS gRPC),
- console → IdP (OIDC + JWKS),
- console → S3 (via the storage backends you declare).

---

## 10. Upgrade and rollback

### 10.1 Upgrade

Order: agents → console → UI. Agents are forward-compatible with
a newer console for the duration of the support window
(see compat matrix); a newer agent against an older console may
hit `Unimplemented` on RPCs that don't yet exist server-side and
will degrade gracefully.

```bash
# Agent (per host)
apt update && apt install pgbelaycrew-agent
systemctl restart pgbelaycrew-agent
pgbelaycrew-agent diag    # confirms compat against the console

# Console (image-driven)
docker pull ghcr.io/pgbelaycrew/console:<new-tag>
# In Helm: bump the chart appVersion + imageTag in your values.
# Migrations run automatically on first start (goose up).

# UI (image-driven)
docker pull ghcr.io/pgbelaycrew/ui:<new-tag>
```

Pre-upgrade checklist:
- Take a fresh `pg_dump` of the console DB.
- Confirm seal state is `unsealed` (a sealed system can't run
  the OnUnseal hook).
- Drain in-flight restores (the worker doesn't survive a hard
  process kill mid-restore — ack the row first).

### 10.2 Rollback

- **Agent**: revert the package, `systemctl restart`. Agents
  keep their cert if the CA didn't roll, otherwise re-enroll.
- **Console**: revert the image. **Migration rollback is not
  supported** — restore the pre-upgrade `pg_dump` if the schema
  evolved. Plan upgrades with this constraint in mind.
- **UI**: revert the image; stateless.

---

## 11. Network reference

| From   | To       | Port  | Protocol        | Purpose                            |
| ------ | -------- | ----- | --------------- | ---------------------------------- |
| Agent  | Console  | 9090  | gRPC mTLS       | Control plane stream + RPCs.       |
| Browser| UI       | 443   | HTTPS           | UI assets.                         |
| Browser| Console  | 443   | HTTPS (REST/SSE)| API + event stream.                |
| Console| State DB | 5432  | TCP             | psql (TLS recommended).            |
| Console| IdP      | 443   | HTTPS           | OIDC discovery + token exchange.   |
| Agent  | S3       | 443   | HTTPS           | wal-g uploads / fetches.           |
| Console| S3       | 443   | HTTPS           | Probe + read-only object listing.  |
| Prom.  | Console  | 9091  | HTTP            | `/metrics` scrape (private net).   |
| Prom.  | Agent    | 9234  | HTTP            | `/metrics` scrape (loopback only). |

The console and UI both terminate at the same hostname behind
your reverse proxy (path-based routing in §6 of `install.md`).

---

## 12. Supply chain

- Container images are signed with **cosign** (key
  `cosign.pgbelaycrew.dev`). Verify with
  `cosign verify --key cosign.pub ghcr.io/pgbelaycrew/console:<tag>`.
- The agent's auto-updater pins the cosign binary path at
  startup. Set `PGBC_COSIGN_BIN=/usr/local/bin/cosign` to use a
  vendored copy; otherwise the first `PATH` resolution wins.
- SBOM and SLSA provenance are roadmap; not yet shipped.
- Reproducible builds are not guaranteed — open a feature
  request if your compliance scope requires it.
