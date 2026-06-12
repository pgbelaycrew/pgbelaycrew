# Install guide

This guide is for **operators** standing up pgBelayCrew on real infrastructure. It is split per component because the install paths are different:

- **Console** — one deployment per organization. Container image (Docker, Kubernetes/Helm).
- **Agent** — one per PostgreSQL host. Native OS package (`.deb` / `.rpm` / `.apk` / `.pkg.tar.zst`) or container.
- **UI** — separate container, served behind the same origin as the console via your reverse proxy.

If you only want to evaluate the product, **start with the validation harness** below — it deploys all three components on one host with a single `docker compose up`. Once you have seen it work end-to-end, come back for the per-component install.

> The agent runs **on the PostgreSQL host**, not in your Kubernetes cluster. It needs filesystem reach to `PGDATA`, the WAL archive, and the Postgres Unix socket — that's a host concern, not a pod concern. The console and UI are happy in Kubernetes; the agent is not.

---

## 0. Quick start — validation harness

The fastest way to see pgBelayCrew running. It spins up two real PostgreSQL clusters (single-node and primary+standby), real MinIO for backup storage, real Dex for OIDC, and three real agents — same code paths as production.

**Requirements:** Docker ≥ 24, Docker Compose v2, ~6 GB RAM available to Docker.

```bash
cd validation
./scripts/bootstrap.sh        # generates dev PKI + .env
docker compose up -d          # PG + MinIO + Dex + console + UI + agents
./scripts/enroll-agents.sh    # mints enrollment tokens, attaches the 3 agents
./scripts/smoke.sh            # runs the smoke scenarios
```

Open <http://localhost> and sign in via Dex with `admin` / `admin`. To wipe everything: `./scripts/reset.sh`.

The harness ships **dev-only secrets in plain text** and binds Dex/MinIO consoles on loopback. It is safe on a workstation, not safe on a shared host. **Never expose any of its ports beyond `127.0.0.1`.**

Full operator guide for the harness, ports, default credentials, and the 17 end-to-end scenarios are in [`../validation/README.md`](../validation/README.md).

---

## 1. Console install

The console is the central control plane. One deployment serves all clusters and all human operators.

### What you need first

- A **PostgreSQL 14+ instance** for the console's own state DB (separate from the clusters you will manage). See [`production-readiness.md`](production-readiness.md#2-console-state-db-prerequisites) for locale, extension and pgBouncer requirements.
- An **OIDC provider** (Keycloak, Okta, Azure AD, Dex, …) — there is no local user DB. The console authenticates humans only via OIDC. Per-provider walkthroughs in [`production-readiness.md`](production-readiness.md#5-oidc-provider-setup).
- An **S3-compatible storage backend** for backups (AWS S3, Scaleway, OVHcloud, MinIO, R2…). This is configured **per cluster, in the UI**, not at install time.
- A **reverse proxy / ingress** that terminates TLS and routes the same origin to:
  - UI container (default backend, port 3000)
  - Console `/api/`, `/api/v1/healthz`, `/pki/` (port 8080)
- A **PKI** for the agent ↔ console mTLS plane. The console CA signs agent certs at enrollment time. The validation harness generates one with `bootstrap.sh`; in production you provide your own (corporate PKI, Vault, cert-manager, …).
- **NTP-synchronised clocks** on every host (console, console DB, agent hosts) to within ±5 minutes — mTLS and the audit hash chain are unforgiving here. `chrony` recommended. See [`production-readiness.md`](production-readiness.md#3-ntp--clock-sync--mandatory).
- A **secrets store** (Vault, AWS Secrets Manager, k8s Secrets, sealed-secrets, …) for `PGBC_SESSION_SECRET` and the OIDC client secret; the unseal password lives **outside** any of the above (corporate password manager / HSM). See [`production-readiness.md`](production-readiness.md#4-secrets-management).

### Option A — Container (single host, Docker Compose)

The minimal production-ish topology runs three containers (UI, console, console-state-Postgres) plus your reverse proxy.

A ready-to-adapt compose file ships at [`docker-compose.prod.yml`](docker-compose.prod.yml). It wires the five services together (UI, console, console-state-Postgres, one-shot schema migrator, HAProxy), pulls every image from `ghcr.io/pgbelaycrew/pgbc-*:stable`, terminates TLS at HAProxy with hardened cipher suites and HSTS, and routes `/api`, `/pki` to the console while everything else goes to the UI on the same origin. The agent gRPC plane is exposed as a TCP passthrough on `:9090`. Drop a `pgbelaycrew.env` and a TLS PEM next to it (both `0600`, **not** in version control) and:

```bash
# Fetch just what you need — no clone required.
mkdir -p pgbelaycrew/{certs,haproxy} && cd pgbelaycrew
curl -fsSLO https://raw.githubusercontent.com/<owner>/pgbelaycrew/<tag>/docs/docker-compose.prod.yml
curl -fsSL  https://raw.githubusercontent.com/<owner>/pgbelaycrew/<tag>/docs/haproxy/haproxy.cfg \
    -o haproxy/haproxy.cfg

# pgbelaycrew.env: mode 0600, see header of docker-compose.prod.yml
# certs/pgbelaycrew.pem: full chain + private key, mode 0600
docker compose -f docker-compose.prod.yml --env-file pgbelaycrew.env up -d
```

The rest of this section walks through the same shape by hand, in case you'd rather assemble your own compose / k8s manifests instead. Pull the images first:

```bash
# Pull the images.
docker pull ghcr.io/pgbelaycrew/console:<tag>
docker pull ghcr.io/pgbelaycrew/ui:<tag>
```

Compose up the console with the **mandatory production env vars** (see [`configure.md`](configure.md) for the full reference):

```yaml
services:
  console:
    image: ghcr.io/pgbelaycrew/console:<tag>
    environment:
      PGBC_ENV: production
      DATABASE_URL: postgres://pgbc:***@console-pg:5432/pgbelaycrew?sslmode=require
      PGBC_SESSION_SECRET: ${PGBC_SESSION_SECRET}     # ≥ 32 random bytes
      # No PGBC_MASTER_KEY. The master key is generated by the
      # console on first boot and wrapped under an operator-supplied
      # unseal password — see "First-boot Init / Unseal" further down.
      PGBC_OIDC_ISSUER:        https://idp.example.com
      PGBC_OIDC_CLIENT_ID:     pgbelaycrew-console
      PGBC_OIDC_CLIENT_SECRET: ${OIDC_CLIENT_SECRET}
      PGBC_OIDC_REDIRECT_URL:  https://pgbelaycrew.example.com/api/v1/auth/callback
      PGBC_UI_BASE_URL:        https://pgbelaycrew.example.com
      PGBC_BOOTSTRAP_ADMIN_EMAIL: ops-lead@example.com  # first verified login with this email becomes admin
      # No PGBC_TLS_* variables and no PKI volume mount — the console
      # generates its own gRPC serving cert and the agent-trust CA on
      # first unseal (see "First-boot Init / Unseal" further down).
    ports:
      - "127.0.0.1:8080:8080"   # HTTP (proxy-fronted)
      - "9090:9090"             # gRPC, exposed to agents over the network
      - "127.0.0.1:9091:9091"   # Prometheus metrics
```

Database migrations are applied automatically. The console embeds its schema (`goose`) and queue (`river`) migrations and runs them in-process at startup, before it serves any traffic — migrations are idempotent and serialized across replicas by a PostgreSQL advisory lock, so starting (or restarting) the console is all that's needed, both on first boot and on every release that ships new migrations. There is no separate migrate image or one-shot step to run.

To manage the schema out of band instead (e.g. in a regulated change window), set `PGBC_AUTO_MIGRATE=false` on the console and apply migrations yourself with `goose`/`river` against `console-pg` before starting it.

Verify the HTTP plane is up:

```bash
curl -s https://pgbelaycrew.example.com/api/v1/healthz       # {"status":"ok"}
curl -s https://pgbelaycrew.example.com/api/v1/version
curl -s https://pgbelaycrew.example.com/api/v1/seal/status   # {"state":"uninitialized",...}
```

### First-boot Init / Unseal

A fresh deployment starts with **no master key** in memory or on disk. Encrypted-data routes return `503 + X-Pgbc-Sealed: true` until an admin completes the seal flow through the UI:

1. Sign in via OIDC. **Set `PGBC_BOOTSTRAP_ADMIN_EMAIL` first** (see [`configure.md`](configure.md)): the first user to sign in becomes global admin only if their email matches it and the IdP marked the address verified — otherwise the first user lands as a `viewer` and nobody can complete the seal flow. There is no auto-promotion when the variable is unset (fail-closed).
2. The SealOverlay renders automatically. On the very first boot it shows **"Initialise master password"** — choose a password (twice) and submit. The console generates a 32-byte master key, wraps it under an Argon2id-derived KEK from the password, and stores the wrapped row as `master_keys` v1.
3. On every **subsequent restart** the overlay shows **"Console is sealed"** instead — type the same password to unseal.

In both cases the CA, signing key, and agent gRPC plane lazy-load in the same process the moment Init/Unseal succeeds — no console restart needed.

**Save the password in your corporate password manager.** There is no recovery: every wrapped blob (storage credentials, webhook HMACs, internal CA, signing keys) becomes unreadable if it is lost. See [`configure.md` §1.b](configure.md#1b-master-key-sealed) for the full lifecycle, including Rotate and Revoke.

### Option B — Kubernetes (Helm)

A starter chart ships at [`modules/backend/deploy/helm/console/`](../modules/backend/deploy/helm/console/). It is intentionally minimal — patch it for your platform (NetworkPolicy, ServiceMonitor, secret backend).

```bash
helm install pgbelaycrew ./modules/backend/deploy/helm/console \
  --namespace pgbelaycrew --create-namespace \
  --set image.tag=<version> \
  --set existingSecret=pgbelaycrew-console \
  --set oidc.issuer=https://idp.example.com \
  --set oidc.clientId=pgbelaycrew-console \
  --set oidc.redirectUrl=https://pgbelaycrew.example.com/api/v1/auth/callback
```

Create the referenced secret before installing — it must contain `DATABASE_URL`, `PGBC_SESSION_SECRET`, `PGBC_OIDC_CLIENT_SECRET`. The starter chart does not template `PGBC_BOOTSTRAP_ADMIN_EMAIL` — add it to your patched values/secret (it gates first-admin promotion; see [`configure.md`](configure.md) and the "First-boot Init / Unseal" subsection above). **Do not** include a `PGBC_MASTER_KEY` value — the console generates the master key itself on first boot and wraps it under the operator's unseal password (see the "First-boot Init / Unseal" subsection above and [`configure.md` §1.b](configure.md#1b-master-key-sealed)).

The console exposes three ports — `8080` (HTTP for UI/operators), `9090` (gRPC for agents — must be reachable from every PG host), `9091` (Prometheus). Configure your Ingress to terminate TLS and forward to UI + console `8080`. Expose `9090` via a separate `Service` (LoadBalancer or NodePort) — agents dial it directly with mTLS, the browser never hits it.

---

## 2. UI install

The UI is a SvelteKit application served as a Node container. It speaks to the console over HTTP at the **same origin**: production deployments put both behind one reverse proxy so cookies, CSRF, and CSP work without cross-origin gymnastics.

```yaml
services:
  ui:
    image: ghcr.io/pgbelaycrew/ui:<tag>
    environment:
      PORT: 3000
      HOST: 0.0.0.0
    ports:
      - "127.0.0.1:3000:3000"
```

Reverse-proxy rules (HAProxy / nginx / Traefik / Ingress) — UI is the default backend, console wins for these prefixes:

| Path prefix | Backend |
|---|---|
| `/api/`, `/api/v1/healthz`, `/pki/` | console:8080 |
| everything else | ui:3000 |

The validation harness ships a working HAProxy example at [`../validation/config/haproxy/`](../validation/config/haproxy/) — copy it as a starting point.

---

## 3. Agent install

One agent per PostgreSQL host. Distributed as a native OS package (preferred) or as a container. Native package is preferred because the agent needs:

- read access to `PGDATA` (filesystem)
- peer auth to PostgreSQL via the Unix socket (`pgbelaycrew_observer` role)
- ability to run `wal-g` against host paths
- `systemd` integration for restart-on-crash

…all of which are awkward inside a container.

### Option A — OS package (recommended)

Pick the format your distro speaks; all of them install the same binary, the same systemd unit, the same `agent.toml.example`.

| Format | Distros |
|---|---|
| `.deb` | Debian, Ubuntu |
| `.rpm` | RHEL, Fedora, CentOS Stream, Rocky, Alma, openSUSE |
| `.apk` | Alpine |
| `.pkg.tar.zst` | Arch |
| `.tar.gz` | anything else (manual install) |

Each format ships in **amd64** and **arm64**. See [`build.md`](build.md) if you build them yourself; otherwise download from your release artifacts.

```bash
# Debian / Ubuntu
sudo apt install ./pgbelaycrew-agent_<ver>_amd64.deb

# RHEL / Fedora / Rocky
sudo dnf install ./pgbelaycrew-agent-<ver>-1.x86_64.rpm

# Alpine
sudo apk add --allow-untrusted ./pgbelaycrew-agent_<ver>_amd64.apk

# Arch
sudo pacman -U ./pgbelaycrew-agent-<ver>-1-x86_64.pkg.tar.zst

# Generic tarball
sudo tar -C /usr/local/bin -xzf pgbelaycrew-agent_<ver>_linux_amd64.tar.gz
```

The package post-install creates the `pgbelaycrew` system user (member of `postgres`), provisions `/etc/pgbelaycrew`, `/var/lib/pgbelaycrew`, `/var/log/pgbelaycrew`, copies `agent.toml.example` to `agent.toml` if no config exists yet, and registers the systemd unit.

**Provision the observer role on every PostgreSQL instance the agent will manage:**

```bash
sudo -u postgres psql -f /usr/share/pgbelaycrew/observer-role.sql
```

This creates `pgbelaycrew_observer` — a least-privilege role used by the agent for discovery and health checks. Edit `/etc/pgbelaycrew/agent.toml` (see [`configure.md`](configure.md)), then enroll and start:

```bash
# Mint a one-shot enrollment token from the console UI
# (Settings → Agents → Enroll a new agent), then on the PG host:
sudo -u pgbelaycrew pgbelaycrew-agent enroll \
    --token <one-shot-token> \
    --console https://pgbelaycrew.example.com

sudo systemctl enable --now pgbelaycrew-agent
sudo systemctl status pgbelaycrew-agent
journalctl -u pgbelaycrew-agent -f
```

The enrollment token is **single-use**. It carries the console URL and a fingerprint of the console CA, so the agent can validate the certificate it gets back. After enrollment the agent stores the issued client cert under `/etc/pgbelaycrew/agent.crt` (key under `agent.key`) and reuses them for every subsequent connection.

### Option B — Container

Use this only if the agent's host requirements (PGDATA, sockets, `wal-g` binary) are already mounted into the container — typically only inside the validation harness, where everything is one Docker network.

```bash
docker run -d \
  --name pgbelaycrew-agent \
  --network=host \
  -v /var/lib/postgresql:/var/lib/postgresql:ro \
  -v /var/run/postgresql:/var/run/postgresql \
  -v /etc/pgbelaycrew:/etc/pgbelaycrew \
  -v /var/lib/pgbelaycrew:/var/lib/pgbelaycrew \
  ghcr.io/pgbelaycrew/agent:<tag>
```

Production deployments should prefer the OS package. The container exists primarily for the validation stack.

### Verify the agent reached the console

In the UI, **Settings → Agents** lists the agent as `online` within ~10 seconds of `systemctl start` (heartbeat interval default). If it stays `unenrolled` or `offline`, see [`troubleshooting.md`](troubleshooting.md) — the common causes are clock skew, CA mismatch, and firewalls blocking the gRPC port.

---

## 4. Post-install checklist

Once console + UI + at least one agent are running:

- [ ] You can sign into the UI via your real OIDC provider — not via Dex.
- [ ] **Settings → Agents** shows every enrolled agent as `online`.
- [ ] **Settings → Storage backends** has at least one S3 bucket declared and probed (Object Lock + versioning verified).
- [ ] Each managed cluster has its agent attached and discovery reports green health.
- [ ] `curl https://pgbelaycrew.example.com/api/v1/healthz` returns `200`.
- [ ] Prometheus is scraping `/metrics` on the console (`:9091`) and on every agent (`127.0.0.1:9234`, scraped via the agent's host).

When all of those are true, continue to [`configure.md`](configure.md) for OIDC role mapping, RBAC, retention policies, verification cadence — and to [`user-guide.md`](user-guide.md) for the operator workflow (clusters, backups, restore points, restore runs).
