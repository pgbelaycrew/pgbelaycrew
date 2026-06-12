# pgBelayCrew — Full UI E2E Suite (validation harness)

End-to-end Playwright tests that drive the **real** console UI behind HAProxy on
`http://localhost`, signing in through the real Dex OIDC flow and exercising real
PostgreSQL / MinIO / agents. This is distinct from `modules/ui`'s Playwright
config, which boots a Vite dev server with mock data on `:5173`.

One spec file per **use case**, mapped to the SPEC `§7` scenarios:

| Spec | Use case | SPEC scenario |
|---|---|---|
| `01-auth-session.spec.ts` | Dex SSO login, logout, RBAC (viewer/operator/admin) | 01 |
| `02-dashboard-nav.spec.ts` | Dashboard KPIs, attention panel, global navigation | 01 |
| `03-clusters.spec.ts` | Cluster list, detail, agents, create-cluster wizard | 02 |
| `04-storage-backends.spec.ts` | Storage registry, detail, probe, create form | 03 |
| `05-backups.spec.ts` | Backups list, trigger full/delta, retention policy | 04 |
| `06-restore-points.spec.ts` | Timeline + 4 creation modes, create a light point | 08 |
| `07-restores.spec.ts` | Restore wizard intents + drill/real safety gates | 09 / 10 / 11 |
| `08-verifications.spec.ts` | L1–L4 trigger, scenarios config | 07 |
| `09-configuration.spec.ts` | Config advisor tabs, WAL-G, danger zone | 05 / 06 / 12 |
| `10-compliance.spec.ts` | Controls, frameworks, gaps, audit bundle | 14 |
| `11-audit.spec.ts` | Hash-chained log, CSV export, entry detail | 13 |
| `12-team.spec.ts` | Members, invites, role/suspend/remove controls | 12 |
| `13-security.spec.ts` | Master-key seal state, internal CA | — |
| `14-realtime-sse.spec.ts` | Live event stream badge + live audit feed | 15 |
| `15-backups-table.spec.ts` | Backups run table (columns, type) + policy history | 04 |
| `16-detail-views.spec.ts` | Verification-run detail, restore-run detail, restore-point detail + actions | 07 / 08 / 09 |
| `17-compliance-config-deep.spec.ts` | Control drill-down, bundle preview, attestation download, gap waiver; config findings/profiles/drift | 06 / 14 |
| `18-audit-search.spec.ts` | Audit search/filter + per-entry hash-chain detail | 13 |
| `19-rbac-matrix.spec.ts` | Full RBAC matrix — every gated control × every role | 12 |
| `20-approvals.spec.ts` | Unified single second-person approval — every gated request surface (restore real/emergency, cluster delete, master-key & CA rotation) + admin-only decision queue | 11 / 12 |

Specs `15`–`19` deepen coverage of detail views, secondary operations, and RBAC.
Spec `20` covers the unified approval model (one approval, requester ≠ approver).

### Approvals (`20`)

After the "single second-person approval everywhere" change, every gated
operation opens exactly **one** approval request and the requester can never
approve their own. This spec asserts each request surface presents the unified
gate and copy, that the `/approvals` decision queue is admin-only, and that no
stale "dual approval / two admins / N=2" language survives — all
**non-destructively** (no request is confirmed, none is created). The full
two-person *grant* (request → a different admin approves → callback fires) needs
a second admin and would execute a destructive op, so it stays in the backend
engine tests (`approvals_test.go`) and manual scenarios 11/12.

### RBAC matrix (`19`)

A data-driven matrix asserting the console hides each gated control unless the
session's **effective** role permits it (read live from `/api/v1/auth/me`). Key
environment facts this spec encodes and verifies:

- Roles are **not** derived from the email local-part. The backend
  (`modules/backend/internal/auth/userstore.go`) bootstraps the first matching
  email as `admin` and defaults everyone else to `viewer`; higher roles are
  granted via the team UI. So `operator@` resolves to `viewer` out of the box.
- The last test **promotes `operator@` to the operator role** through the team
  page, signs in fresh to confirm operator-tier controls unlock, checks
  admin-only controls stay hidden, then **reverts to viewer** (the env is left
  as found).
- Two controls enforce stricter than the client `rbac.ts` matrix suggests and
  are classified by *observed* behaviour: `Apply` (config profiles) renders
  admin-only because the profile list is admin-scoped server-side, and audit
  `Export CSV` is available to all roles (server-enforced, not hidden).
Notes on this build's UI: the audit log exposes only CSV export (no JSON/NDJSON
buttons) and no dev tamper-simulation control; there is no standalone backup
detail view; and `restore-run detail` is `test.skip`ped because the suite never
executes a restore, so no runs exist to inspect.

## Safety: non-destructive by design

These tests run against a shared single-host stack. They **create** cheap,
reversible artifacts (a delta backup, an L1 verification, a *light* restore
point) but they deliberately **stop at the confirmation gate** for anything
destructive: real cluster restore / emergency takeover, cluster deletion, member
removal, credential rotation, CA revocation. Those flows are asserted (the gate
must exist) but never confirmed.

## Prerequisites

Bring up the validation harness first (from `validation/`):

```bash
cd ..
./scripts/bootstrap.sh
docker compose up -d
./scripts/seal-init.sh
./scripts/enroll-agents.sh
./scripts/seed-data.sh      # seeds cluster-a / cluster-b, storage, backups
```

Confirm it's live: `curl -s -o /dev/null -w '%{http_code}\n' http://localhost/api/v1/healthz` → `200`.

## Install & run

```bash
cd ui-tests
npm install
npx playwright install chromium   # first time only

npm test                 # headless, full suite
npm run test:headed      # watch it drive a real browser
npm run test:ui          # Playwright UI mode (pick/debug individual specs)
npm run report           # open the last HTML report
```

Run a single use case:

```bash
npx playwright test tests/05-backups.spec.ts
```

## How auth works

`tests/auth.setup.ts` signs in once per role (admin / operator / viewer) through
Dex and caches the session under `.auth/*.json`. Every functional spec reuses the
admin session by default; RBAC specs override `storageState` per `describe`. The
`.auth/` directory is git-ignored.

## Configuration

- `PGBC_BASE_URL` — override the frontend origin (default `http://localhost`).
- Credentials live in `helpers/users.ts` and match the harness Dex config
  (`../config/dex/config.yaml`): all three accounts share the password `admin`.
