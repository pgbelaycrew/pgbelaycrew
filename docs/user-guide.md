# User guide

For **DevOps / SRE operators** running a fleet of PostgreSQL clusters with pgBelayCrew. This guide walks through the operator's day, organized around the four primitives the UI is built on, and the surrounding facilities (verifications, the configuration advisor, audit, compliance).

If you have not yet brought up a console + an agent, see [`install.md`](install.md). For env vars, agent TOML, and storage credentials, see [`configure.md`](configure.md).

---

## How the UI is organized

Five top-level areas, each backed by a real concept:

| Area | What you do here |
|---|---|
| **Clusters** | The map of every PostgreSQL deployment under management. Health, advisor findings, RPO/RTO, recent activity. |
| **Backups** | Schedules, on-demand runs, live progress, retention. |
| **Restore points & runs** | Anchored states + the four restore intents (sandbox / recover-data / restore-cluster / emergency). |
| **Verifications** | L1 → L4 pipelines, evidence, attestations. |
| **Compliance & audit** | 33 controls × 5 frameworks, signed audit log, on-demand bundles. |

Roles map to permissions:

- **viewer** — read everything, change nothing.
- **operator** — declare clusters, run backups, take restore points, kick off sandbox / recover-data / drill restores.
- **admin** — manage agents, storage backends, OIDC mapping, retention, RBAC. Approves destructive restores.
- **auditor** — like viewer, plus exports compliance bundles and the signed audit log.

Destructive actions (real takeover, emergency, cluster delete, backup delete, PKI/master-key rotation) all follow one path: **a single second-person approval**. The requester opens the request; one other admin/operator approves it. The requester can never approve their own request, so a granted approval always represents two distinct humans. A human-readable reason lands in the audit log. There is no "force" flag.

---

## 1. Cluster — registering and watching a PG deployment

A **cluster** in pgBelayCrew is a PostgreSQL deployment (single node, or primary + standbys) discovered via an enrolled agent.

### Enroll the agent first, then declare the cluster

The console-side flow:

1. **Settings → Agents → Enroll a new agent.** Generates a single-use enrollment token. Copy it — it is shown once.
2. On the PG host, `pgbelaycrew-agent enroll --token <…>` (see [`install.md`](install.md)).
3. Refresh **Settings → Agents**. The agent shows up as `online`. The console now knows what PG it is in front of (version, datadir, config snapshot).
4. **Clusters → Declare cluster.** Pick the agent, give the cluster a name + a tag set, attach a storage backend.

Tag clusters with what matters operationally — environment (`prod`, `staging`), criticality (`tier-1`), data class (`pii`, `phi`). Schedules and verifications can target by tag, so the tags you pick now drive the policies later.

### What the cluster page tells you

- **Health** — is the agent talking? Is PG up? Is the WAL archive flowing?
- **Advisor findings** — 15 rules sourced from the PostgreSQL continuous-archiving docs and the wal-g PostgreSQL guide. Each finding has a severity, an impact statement, and the exact `ALTER SYSTEM` to fix it. The most common ones you'll see early:
  - `archive_mode=off` — backups don't work, full stop.
  - `full_page_writes=off` — recovery is corrupt-prone after a crash.
  - missing `%p` in `archive_command` — silent data loss.
  - `data_checksums=off` — no end-to-end integrity (set at `initdb`; cannot fix without rebuild).
  - recent archiver failures — operator inattention.
- **RPO / RTO** — measured numbers, not configured ones. RPO is the wall-clock distance between *now* and the last archived WAL; RTO is the time of the most recent successful restore drill.
- **Recent activity** — backups, verifications, restore points, restore runs.

### What you should fix before scheduling backups

Walk every advisor finding the page surfaces. Fix or **waiver**. A waiver is an explicit, signed acknowledgment that you accept the risk; it shows up in the audit log and on the compliance page until removed. **Do not** ship a waiver without writing the *why* — your future self and your auditor both need it.

---

## 2. Backup — scheduling and running

A **backup** is a wal-g full or delta run against a cluster. The agent does the I/O; the console schedules and tracks.

### Set the schedule

**Cluster → Backups → Schedule.** Pick:

- **Cadence** — typically a daily full + 15-minute deltas. Cron syntax.
- **Retention** — how many fulls to keep (and the deltas they anchor). Enforced server-side; the console deletes expired archives via the agent.
- **Window** — optional time-of-day fence, useful when peak load is intolerant.

Retention is **append-mostly**: the policy decides what's deletable, but everything until then is immutable. If your storage backend has Object Lock enabled (recommended), even the console can't undo retention before its expiry.

### On-demand backup

**Cluster → Backups → Run now.** Live progress streams over Server-Sent Events — bytes uploaded, files archived, ETA. If the console crashes mid-run, the job resumes when it comes back: backups are durable [`river`](https://github.com/riverqueue/river) jobs, not detached goroutines.

### What "succeeded" actually means

- The wal-g run returned 0.
- The console fetched the manifest and recorded real archive sizes (not what wal-g announced).

If either is missing, the backup is `partial` and counts as a failure for the SLO. Surface in **Cluster → Health**. A full backup additionally **auto-enqueues an L2 verification** when the cluster marks L2 as auto-after-full (see §5) — that verification is tracked separately and does not retroactively flip the backup's own status.

---

## 3. Restore point — naming a moment you can restore to

A **restore point** is a named anchor: an `INSERT INTO pg_create_restore_point(name)` recorded as a row, optionally accompanied by a fresh full backup and a verification run. It is what you take **before** a risky deploy, a schema migration, a contentious data fix.

Four modes — pick by how confident you are that you'll need to roll back:

| Mode | What it does | When to use |
|---|---|---|
| `light` | Marker only | The deploy is reversible by code; you just want a clean PITR target. |
| `enough` | Marker + delta backup | The deploy touches data; a delta is cheap insurance. |
| `safe` | Marker + full backup | Schema migration, ETL run, anything where "delta + WAL replay" is not a path you want under pressure. |
| `paranoid` | Marker + full backup + L2 verification | Pre-production cutover, irreversible migration. The verification proves the freshly-anchored backup actually restores. |

Take it from **Cluster → Restore points → New**. Reason is mandatory and goes in the audit log.

### Why this exists at all

PostgreSQL gives you `pg_create_restore_point(...)`. pgBelayCrew adds the operational shell around it: the marker is recorded server-side, surfaced in the UI, attached to the backup that anchors it, and (in `paranoid` mode) tested before you walk away. That is the difference between *"I named a point in WAL"* and *"I have a tested anchor I can restore to."*

---

## 4. Restore — the four intents

Restoring is the stressful path. The wizard collapses every option into one of four intents, named for what the operator actually wants:

| Intent | Outcome | Approval |
|---|---|---|
| **`sandbox`** | Stand up a side cluster (Docker or host driver), restore into it, leave it browsable. Source cluster untouched. | None — read-only side effect. |
| **`recover-data`** | Selective copy-back of specific tables/schemas from a sandbox into the source. | None — reversible copy-back. |
| **`restore-cluster`** | Drill (against a non-prod target) **or** real takeover (production). | Single second-person approval for prod (real); none for drill. |
| **`emergency`** | Fast takeover for true incidents. | Single second-person approval. **Logged loudly.** |

### Sandbox — the answer 90% of the time

Your default for "I need to look at the data as of yesterday at 14:00":

1. **Cluster → Restore → Sandbox.** Pick the target time (or a named restore point). The wizard shows you the source backups it will use and the WAL range it will replay.
2. **Dry-run.** The wizard prints the command sequence and the disk reservation. No commit yet.
3. **Confirm.** A sandbox container (or host process) comes up, restored, ready. The UI gives you a connection string scoped to that sandbox.
4. Browse, query, run consistency checks. When done, **Reap** — the sandbox is destroyed; the only artifact is the run record.

Sandboxes have a `hard_ttl` (default 4h, see `[sandbox]` in `agent.toml`). They are reaped automatically.

#### Upgrade test — restore into a newer major version

A `sandbox` restore with a **target PG version** set becomes an *upgrade test*: the wizard restores the backup, then loads it into a newer PostgreSQL major version and checks extension parity. Pick the method:

- **`dump-restore`** (default) — `pg_dumpall` from the restored sandbox → load into a target-version instance.
- **`pg_upgrade`** — in-place binary upgrade of the restored datadir.

A successful upgrade test in the last 365 days is what satisfies the two new compliance controls (SOC 2 CC8.1, ISO A.12.3.1 — see §8). On the agent, map each major version's `bin` directory under `[restore.upgrade.bin_dirs]` in `agent.toml` so the matching `pg_dumpall` / `psql` / `pg_upgrade` binaries are found (see [`configure.md`](configure.md)).

### Recover-data — copy a few tables back

Use when a process dropped/corrupted specific rows and you don't want to roll back the whole cluster.

1. Take a sandbox to the moment-before. Confirm the data you want.
2. **Restore → Recover data.** Pick tables / schemas. The wizard runs `pg_dump` from sandbox → `pg_restore` into source under a transaction.
3. One operator approves. Audit log records exactly which rows came from where.

This is conservative: it is a copy, not a rewrite. Conflicts (PK collisions) are reported, not silently overwritten.

### Restore-cluster — drill or real takeover

Two flavors of the same intent — what differs is the target.

- **Drill** (target = non-prod cluster) — runs end-to-end, measures real RTO, records the result in the cluster's drill history. Run this on a schedule. **The first time someone restores should not be during the incident.**
- **Real takeover** (target = the production cluster itself) — promotes a restored sandbox into the production data path. Requires a single second-person approval. The console refuses if anyone is mid-write to the source unless you explicitly fence first.

### Emergency — the expedited path

Reserved for true incidents. Like every other destructive action it needs **one** approval from a second person — separation of duty is never bypassed — but it skips the review window and other ceremony so the second approver can sign off with a single click. The audit log records *who*, *when*, *what was bypassed*, and *what reason was given*, and the whole org is notified by webhook + email. If you find yourself using this more than once in a quarter, the policy needs revisiting.

---

## 5. Verifications — proving backups actually restore

Backups that are never restored are a liability. The verification ladder runs on a schedule (or auto-triggered after every full), produces a signed attestation, and emits the result.

> **Release status.** The real verification pipeline is available:
>
> - **L1** dispatches `wal-g wal-verify integrity` to the cluster's primary agent — works on every deployment with an enrolled agent.
> - **L2/L3** run **console-driven**: a real `wal-g backup-fetch` of the pinned backup from the cluster's storage backend into a fresh docker sandbox, boot, smoke checks, and (L3) the operator assertions executed read-only. They require the console docker socket — always present in the validation harness, **opt-in in production** via the `docker-compose.sandbox-restore.yml` overlay (the same one that enables sandbox restores). The L2/L3 sandbox boots at the **basebackup checkpoint** (`pg_resetwal`, no WAL replay yet): the attestation covers *basebackup restorability*, not WAL-archive continuity, and the run's log says so.
> - **L4** fails honestly until PITR replay lands — a PITR verification that replays nothing must never read green.
>
> Without docker (and for any level the deployment can't actually run), a run ends in the honest `simulated` terminal state — never a fabricated pass, never an attestation. The dev-only simulator behind `PGBC_SIMULATE_VERIFY` fabricates the full flow for UI validation; keep it **off** in production (see [`configure.md`](configure.md#behavior-knobs-defaults-are-usually-fine)).

| Level | What it does | Cost | Frequency |
|---|---|---|---|
| **L1** | wal-g integrity check on the agent host | seconds | Every backup, inline |
| **L2** | full sandbox restore + smoke checks | minutes | Daily / per-full |
| **L3** | L2 + operator assertion suite against the restored sandbox | minutes–hours | Weekly |
| **L4** | PITR replay to a target time *(not yet implemented — fails honestly)* | hours | Monthly / quarterly |

Configure **per cluster, per level** in **Cluster → Verifications**. Two modes, mutually exclusive:

- **Cron** — fixed cadence. Predictable, decoupled from backup timing.
- **Auto-after-full** — runs immediately after every scheduled full backup. Higher signal: the backup that just finished is the backup you just verified. Costs more compute.

### Reading the result

Each verification run produces:

- **Pass / fail** with an evidence pointer (which backup, which WAL range, which assertion failed).
- A **signed attestation** (cosign signature over the run record). Auditors trust the chain, not the operator.
- An entry in the audit log.

A failed verification **does not** automatically pause backups — it raises an alert. Combine it with `[drift].mode = pause-on-drift` on the agent if you want autonomous safety.

---

## 6. Configuration advisor — fix what wal-g can't

The advisor evaluates 15 rules against the live PG configuration. Each finding includes:

- **Severity** — `critical` / `warning` / `info`.
- **Impact** — what happens if you don't fix it.
- **Fix** — the exact `ALTER SYSTEM` (or `initdb` flag, or restart-required note) to resolve it.
- **Citation** — which paragraph of the PostgreSQL or wal-g docs it comes from.

You can **apply** a fix in two clicks (advisor runs the SQL via the agent, dual-approves if `superuser` is implied), **dry-run** it (shows the SQL without executing), or **waiver** it (records an explicit acknowledgment with a reason — visible to auditors).

Drift detection re-runs the advisor every few minutes. If a value changes outside the advisor's flow, the cluster shows a `drift` badge until you re-apply, accept, or waiver. Behavior is governed by `[drift].mode` in `agent.toml` (see [`configure.md`](configure.md)).

---

## 7. Audit log

Every action — login, backup trigger, restore approval, configuration change, waiver, agent enrollment, role change — appends to a hash-chained log. Each entry contains the previous entry's hash; tampering with any row breaks the chain and the next verification fails.

You can:

- **Browse and filter** — by user, action, cluster, time range.
- **Verify the chain** on demand — produces a pass/fail with the bad row, if any.
- **Export a signed bundle** — the audit chain + attestations + storage probes + control evaluations. This is what auditors download.

There is **no DELETE** on the audit log. State changes; rows don't disappear. Same applies to attestations, configuration history, restore runs, and verifications. If you ever need to "purge" something for legal reasons, that's a topic for the on-call legal contact, not a button in the UI.

---

## 8. Compliance — controls evaluated by real queries

33 controls across SOC 2, ISO/IEC 27001, HIPAA, GDPR, PCI DSS. Every one of them is a real SQL query against state pgBelayCrew owns:

- *"Backups exist and are recent"* → backups table, last_success per cluster.
- *"Restores have been tested"* → drill history, last_drill per cluster within the policy window.
- *"Storage is immutable"* → Object Lock probe result on the bucket registry.
- *"Audit log is intact"* → live hash-chain verification.
- *"Privileged actions require approval"* → restore_runs joined with approvals.
- *"Backups load into a newer PG major version"* → the two upgrade-rehearsal controls (SOC 2 CC8.1, ISO A.12.3.1) pass when a successful upgrade-test restore ran in the last 365 days (see §4).

No mocked statuses. Status is at most one DB query stale.

The compliance page is a **per-cluster matrix** — a control passes for cluster A but fails for cluster B is a normal state and the matrix shows it. Filter by framework, by cluster tag, by status.

For findings you can't fix immediately, the **gap register** lets you record a waiver with an owner and a deadline. Waivers expire and re-open as findings — you cannot accumulate forgotten waivers.

The **90-day trend** is the chart auditors actually look at: are findings closing, or accumulating? Pass rates per framework over time.

### Producing a bundle for an auditor

**Compliance → Export bundle.** Pick the frameworks, the clusters, the time range. The console produces a signed `.zip` containing:

- The control matrix at the time of export.
- The evidence rows behind each control (backup IDs, verification IDs, audit log slice).
- The signed audit log slice for the same period.
- A signature over the whole bundle.

Send the link or the file. Auditors verify the signature; the bundle stands on its own.

---

## 9. Day-to-day rhythm

A reasonable weekly operator cadence, once the fleet is set up:

| Cadence | Action |
|---|---|
| Daily | Skim **Clusters** dashboard, triage any red. Check backup success for the prior 24h. |
| Weekly | Walk advisor findings — clear or waiver each. Review the verification results. |
| Weekly | Run a sandbox restore on one randomly-picked cluster. Real RTO; real confidence. |
| Monthly | Drill a full `restore-cluster` on staging. Note the RTO; chart it. |
| Quarterly | Export a compliance bundle, even if no audit is pending. Forces you to look at gaps. |

What you should *not* be doing weekly:

- Restarting agents (they hot-reload).
- Hand-editing `agent.toml` on each host (declare it once, hot-reload after change, push via your config management).
- Computing RPO/RTO manually for the audit (the console computes them; the export contains them).

---

## Where to go next

- Something is broken in production? → [`troubleshooting.md`](troubleshooting.md) (agent enrollment, certs, console DB, sealed master key — init / unseal / rotate / revoke, common runtime symptoms).
- All scenarios end-to-end? → [`../validation/scenarios/`](../validation/scenarios/) (17 numbered runbooks).
