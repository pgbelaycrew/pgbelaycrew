# Troubleshooting

Operator-facing failure modes you will see in production, and how to resolve them. Organized by *symptom* — start at the section that matches what you're seeing, not at the top.

If you are still bringing the system up, see [`install.md`](install.md) and [`configure.md`](configure.md) first; many "broken" symptoms here are really first-install mistakes.

---

## 1. Agent stays `unenrolled` or `offline`

The agent is installed and `pgbelaycrew-agent` is running, but the console UI never lists it as `online` (or it shows up `unenrolled` and never advances).

### Step 1 — confirm what the agent thinks

On the PG host:

```bash
sudo systemctl status pgbelaycrew-agent
sudo journalctl -u pgbelaycrew-agent -n 200 --no-pager
sudo -u pgbelaycrew pgbelaycrew-agent diag
sudo -u pgbelaycrew pgbelaycrew-agent config print --redact
```

`diag` does a quick environment check (config parse, paths exist, wal-g present, PG reachable, console TCP reachable). `doctor` proposes fixes for what it finds. Read the journal **before** restarting anything — restarts hide the original error.

### Step 2 — match the symptom

| Journal symptom | Cause | Fix |
|---|---|---|
| `enrollment token expired` or `token already used` | One-shot tokens. You ran `enroll` twice, or waited too long. | Mint a fresh token in the UI (Settings → Agents → Enroll), re-run `pgbelaycrew-agent enroll --token <…>`. |
| `x509: certificate signed by unknown authority` | The agent does not trust the console's server cert. | Re-fetch the console CA. Token-based enrollment carries the CA fingerprint; if you provisioned a manual `console-ca.pem`, replace it with what the console actually presents (`openssl s_client -connect <host>:9090`). |
| `x509: certificate has expired or is not yet valid` | Clock skew between agent host and console. | Fix NTP. mTLS is unforgiving here; ±5 minutes is the practical tolerance. |
| `connection refused` / `i/o timeout` to gRPC port | The console's gRPC port (`:9090` by default) is not reachable from this PG host. | Open the firewall. Don't put a layer-7 proxy in front; gRPC streams are long-lived and most L7 proxies break heartbeats. |
| `tls: handshake failure` after `enroll` succeeded | Cert exists but the wrong CA presented client-side, or the console rejects the cert (revoked / wrong subject). | `openssl x509 -in /etc/pgbelaycrew/agent.crt -noout -text` and check Subject + Issuer. If revoked, re-enroll. |
| `permission denied` reading `/etc/pgbelaycrew/agent.key` | The package post-install creates the file `0640 pgbelaycrew:pgbelaycrew`; something else changed it. | `chown pgbelaycrew:pgbelaycrew /etc/pgbelaycrew/agent.{crt,key}; chmod 0640 /etc/pgbelaycrew/agent.key`. |
| Heartbeats arrive but the agent shows `offline` after seconds | `[console].heartbeat_interval` larger than the console's `PGBC_HEARTBEAT_TTL`. | Tighten the agent or loosen the console. Default is 10 s vs 30 s — keep that ratio. |

### Step 3 — when nothing matches

Cleanly re-enroll. This is non-destructive — the agent's local state DB is preserved by default:

```bash
sudo systemctl stop pgbelaycrew-agent
sudo -u pgbelaycrew pgbelaycrew-agent unenroll --keep-logs
# Mint a new one-shot token in the UI.
sudo -u pgbelaycrew pgbelaycrew-agent enroll --token <new> --console https://pgbelaycrew.example.com
sudo systemctl start pgbelaycrew-agent
```

If even that fails, capture `journalctl -u pgbelaycrew-agent --since "30 minutes ago"` and the output of `pgbelaycrew-agent diag` and file an issue.

---

## 2. Agent cert revoked or expired

The console marks an agent as `revoked` (admin action), or you got an expiry alert.

### If revoked from the console

The agent's existing cert is on the revocation list and the console will refuse the next handshake. The agent will keep retrying with backoff. Procedure:

```bash
# On the agent host:
sudo systemctl stop pgbelaycrew-agent
sudo rm /etc/pgbelaycrew/agent.crt /etc/pgbelaycrew/agent.key
# Mint a fresh token in the UI for this agent.
sudo -u pgbelaycrew pgbelaycrew-agent enroll --token <new> --console https://pgbelaycrew.example.com
sudo systemctl start pgbelaycrew-agent
```

The cluster the agent was attached to **stays attached** through this — the cluster identity is server-side, not bound to the cert. The audit log will record "agent re-enrolled".

### If the cert is approaching expiry

Agent client certs are renewed automatically by the console when more than half the validity window has elapsed and the agent has heartbeat connectivity. If renewal failed (clock skew, console down during the renewal window), the procedure is the same: stop, delete the cert, re-enroll.

### Console server cert expired

If `:9090`'s TLS server cert expired, every agent will start failing handshakes. Symptoms: the journal on every agent starts logging `x509: certificate has expired` simultaneously. The console mints its own serving cert from the internal CA and re-mints it automatically at 2/3 of lifetime (`grpcsrv/certstore.go`), so this should not happen in practice — if it does, the renewal loop has likely been silenced by a recurring CA error in the logs (`server cert renewal failed; keeping current cert`). Resolve the underlying CA issue and the next tick will issue a new cert; agents reconnect on their backoff schedule with no agent-side change. As a forced workaround, restart the console process to mint a fresh cert at startup.

---

## 3. Backups failing or `partial`

A backup job ends in red on the cluster page.

### "succeeded but `partial`"

The wal-g run returned 0 but one of the post-conditions failed (manifest fetch, real-size accounting, or inline L1 verification). This counts as a failure for the SLO.

```bash
# On the agent host:
ls -la /var/log/pgbelaycrew/walg/
sudo -u pgbelaycrew tail -200 /var/log/pgbelaycrew/walg/<latest>.log
```

Look at the wal-g log for the failing step. Common causes:

- **Inline L1 checksum mismatch** — corruption in the freshly-uploaded basebackup. Re-run the backup; if it persists, suspect storage (network glitch on upload) or compute (RAM bit-flip — rare but real).
- **Manifest fetch failed** — the bucket allowed PUT but is denying GET on the just-written object. Check IAM policy.

### "failed: insufficient disk space"

`[storage].backup_space_multiplier` (default `4.0`) refused to start because `<DB size> × 4` is not free on `[storage].disk_temp_path`. The multiplier is a safety buffer for local working space (compression, staging). Either:

- free space on `disk_temp_path` (the right answer), or
- lower the multiplier in `agent.toml` (only if you know your wal-g compression actually achieves it — if it doesn't, the backup will fail mid-run instead of refusing to start).

### "archive_command failed"

PostgreSQL itself is failing to archive WAL. The cluster page will also show a critical advisor finding. Check:

```bash
sudo -u postgres psql -c "SELECT * FROM pg_stat_archiver;"
```

`failed_count > 0` and `last_failed_time` recent — investigate `archive_command`. Most common causes: bucket credentials rotated and the wal-g config not refreshed (re-declare the storage backend in the UI), or the `pgbelaycrew` user lost group access to PGDATA after a manual permission change.

### "RPO > target"

The cluster's measured RPO crossed the per-cluster target. RPO is wall-clock distance between *now* and the last archived WAL. Causes, in rough order:

1. archiver is stuck (see above).
2. Object storage is rate-limiting your PUTs (visible in S3 throttling metrics).
3. WAL volume spiked — increase `WALG_UPLOAD_CONCURRENCY` in `[walg.env]` if upload bandwidth, not network capacity, is the bottleneck.

---

## 4. Restore won't proceed

### "approval required, but I am the only operator"

Production `restore-cluster`, `emergency`, and cluster-delete each require one approval from a *second* person — the requester can never approve their own request. **There is no force flag.** Options:

1. Approve as a second user (the right answer for any path, including incidents).
2. The `emergency` intent still needs that one second-person approval, but skips the review window and **logs loudly** (audit log + webhooks + email to the org), so it's the fastest legitimate path during a true incident.

If you're routinely hitting this in non-emergency, your org has a process problem (single SRE on call), not a tool problem.

### "sandbox failed to start"

Two drivers, two failure modes:

- **Docker driver** (default) — `docker_socket` not accessible to the agent user. The package post-install adds `pgbelaycrew` to the `postgres` group, not `docker`. Either add it (`gpasswd -a pgbelaycrew docker`) or switch to the host driver.
- **Host driver** — needs a `postgres` binary on PATH and writable `[sandbox].work_dir`. `pgbelaycrew-agent diag` reports both.

### "sandbox reaped while I was using it"

`[sandbox].hard_ttl` (default 4 h) is a hard cap. If your investigation needs longer, raise it in `agent.toml` *before* you start the sandbox; reloading mid-sandbox doesn't extend the existing TTL.

---

## 5. Console DB is down

The console fails to start, or starts but every API call returns 500 with `database connection failed`.

### If the console is misconfigured

```bash
# Inside the console's environment:
echo "$DATABASE_URL"     # is it the right host? right sslmode?
psql "$DATABASE_URL" -c "select 1;"   # does it actually connect?
```

Most outages here are configuration: rotated DB password, expired DB cert in `sslmode=verify-full`, or a pgBouncer in the path that doesn't support the wire features the console uses. **Don't** point the console at a pgBouncer `transaction` mode pool — it uses `LISTEN/NOTIFY` and prepared statements that need a session pool at minimum.

### If the DB is genuinely down

Console can't function without its state DB — there's no degraded mode. While it's down:

- **Agents keep working.** They have local SQLite state and continue cron-driven backups. You lose live progress in the UI; the agent reports them when the console comes back.
- **In-flight restore jobs** (durable river jobs) resume when the console comes back. They don't need babysitting.
- **The audit chain is paused** — it doesn't fork or break, it just doesn't grow. Same for compliance evaluations.

When the DB is back, the console reconnects and replays what's pending. No manual intervention if the outage was clean (DB stopped, DB started). After ungraceful failures (corruption, partial recovery), run `console migrate status` and read the journal before serving traffic.

### If the DB host is permanently lost

You need a recent dump of the console's state DB. The state DB is *not* backed up by pgBelayCrew (it would be self-referential) — back it up with whatever you use for your other Postgres instances. Restore it, point `DATABASE_URL` at the new host, start the console. Agents reconnect, cluster identities are preserved, audit chain continues from the last persisted entry.

---

## 6. Master key — sealed lifecycle, rotation, revoke

The console's master key is **sealed**: a 32-byte AES-GCM key generated on first boot, wrapped under an Argon2id-derived KEK from an operator-supplied password, and stored in the `master_keys` table. There is no `PGBC_MASTER_KEY` env var. The plaintext key only exists in process memory after the operator submits the password through `/api/v1/seal/init` (first boot) or `/api/v1/seal/unseal` (every restart). See [`configure.md` §1.b](configure.md#1b-master-key-sealed) for the full lifecycle.

### Console boots stuck on `503 + X-Pgbc-Sealed: true`

The system is `sealed` — encrypted-data routes refuse to serve until an admin unseals. Sign in, the SealOverlay paints automatically, type the password. The CA + agent gRPC plane come up the moment unseal succeeds; **no console restart needed**.

If the SealOverlay never appears, check `/api/v1/seal/status` — if it reports `state=unknown`, the console is unreachable; if it reports `state=sealed` but you don't see the modal, hard-refresh the browser tab.

### Forgotten unseal password

**There is no recovery.** The Argon2id KEK is a one-way derivation; without the password, every wrapped blob (storage credentials, webhook HMACs, internal CA private key, attestation signing keys) is unreachable. Restoring the DB does not help — the password is what unwraps it.

If the password is genuinely lost:

1. Wipe the `master_keys` table (or restore an older DB dump from before encryption was used).
2. Re-init through the SealOverlay with a new password.
3. **Re-declare every storage backend** by hand (Settings → Storage backends → Add).
4. **Re-enroll every agent** (`pgbelaycrew-agent enroll --token=…`) — the internal CA private key was lost with the master key, so the new console rebuilds the CA from scratch and prior client certs are no longer trusted.

Save the password in your corporate password manager. **There is no escape hatch.**

### Suspected master-key password compromise (`Revoke`)

Use this when the password leaked **and** you also suspect the DB dump leaked — i.e. the wrapped material plus the password to unwrap it. Rotate first if only the password is at risk:

1. **Rotate every storage credential** at the storage provider (AWS, Scaleway, …) before anything else. The console-side wrapping is what's compromised; the actual cloud creds need new values.
2. Pull the new credentials into the console (Settings → Storage backends → Rotate).
3. **Settings → Security → Revoke**. Type a reason. A second admin must approve through `/team`. After approval, click **Execute**, supply the **new** master password.
4. The background job re-encrypts every wrapped blob under a fresh master key, then forensically purges the old version (`wrapped_key` overwritten with empty bytes, status `purged`). Progress is shown in the UI.
5. The audit log records every step (`master_key.revoke.begin`, `.executing`, `.completed`).

### Routine rotation (no compromise suspected)

**Settings → Security → Rotate**. Same flow as Revoke, lower urgency: the previous version becomes `retired` rather than `compromised`/`purged`, and stays decryptable in memory until every blob has been re-wrapped under the new key.

Cadence: quarterly is reasonable. The migration is online — no read interruption.

### What you cannot do

- **There is still no path that decrypts existing rows without the password** (or a still-loaded retired key in process memory). If you lose the password without re-encrypting first, the encrypted blobs are unrecoverable — back up the password, not just the DB.
- KMS-backed unsealing is **not** wired in this release. The unseal password lives only in operator memory + the running backend process.

---

## 7. wal-g version mismatch

Symptom: agent diag warns `wal-g version not in supported matrix`, or backups fail with messages about new flags wal-g doesn't recognize, or restore from old archives can't read the archive format.

The agent does not bundle wal-g — your distribution does. The supported version range is published per agent release. Practical guidance:

- **wal-g older than the matrix lower bound** — backups from this host may not be restorable by a current agent, and missing CLI flags will break new features. Upgrade.
- **wal-g newer than the matrix upper bound** — usually fine for backup, but new archive formats may not be readable by downstream consumers. Check release notes.

To upgrade wal-g safely:

```bash
# Stop scheduled backups for this cluster (UI: pause schedule), or wait for an idle window.
sudo systemctl stop pgbelaycrew-agent
# Install the new wal-g binary at the path in [walg].binary_path (default /usr/local/bin/wal-g).
sudo systemctl start pgbelaycrew-agent
sudo -u pgbelaycrew pgbelaycrew-agent diag    # confirm matrix-OK
```

A failed in-place upgrade does not corrupt existing archives — the archive format is wal-g's, not the agent's. The agent only orchestrates.

---

## 8. Compliance / audit log shows `chain broken`

Every `n` minutes, the console runs a verification pass over the hash-chained audit log. If it reports `chain broken`, treat it as a security event, not a bug.

```bash
# Force a fresh verification:
curl -s -X POST https://pgbelaycrew.example.com/api/v1/audit/verify | jq
```

Response includes the **first bad row** by ID. From there:

1. Check who/what last wrote near that row (legit operator action, or an unexpected actor?).
2. Check the database for direct writes to the `audit_log` table outside the console's API. The only legitimate writer is the console process itself; anything else (DBA running an `UPDATE` for "cleanup") will break the chain.
3. The chain cannot be "repaired" — that's the entire point. You can record an addendum (a new audit entry with a `chain_repaired_after` reference and an explanation), but the original break remains visible.

If the break has no explanation, escalate per your incident process. Bring the audit signed-bundle export from before the break with you.

---

## 9. Common UI symptoms

| Symptom | Likely cause |
|---|---|
| Login redirect loop | OIDC `redirect_url` mismatch between console env and IdP client. The two must match exactly, including trailing slashes and scheme. |
| "OIDC discovery failed" | `PGBC_OIDC_ISSUER` URL not reachable from the console pod / container. Network policy, or your IdP runs on a different network. |
| Settings → Agents page is empty after enrollment succeeded | Cookies on the wrong domain. The UI and console must share an origin (see [`install.md`](install.md) — same origin is mandatory for cookies / CSRF). |
| Real-time progress doesn't stream during a backup | SSE connection blocked. Check that your reverse proxy passes `Cache-Control: no-cache`, doesn't buffer responses, and has a long enough idle timeout (≥ 5 min recommended). |
| Some endpoints return 501 | Expected — endpoints declared in `openapi/v1.yaml` but not yet implemented return `501 Not Implemented` with an RFC 7807 body. Check the cluster's epic status. |

---

## When in doubt — what we want in a bug report

If none of the above matches, file an issue with:

```
pgbelaycrew-agent version
docker exec <console> /usr/local/bin/console version

# Agent side:
sudo -u pgbelaycrew pgbelaycrew-agent diag
sudo journalctl -u pgbelaycrew-agent --since "30 minutes ago" --no-pager

# Console side:
docker logs <console> --since 30m
curl -s https://pgbelaycrew.example.com/api/v1/healthz
```

…plus the symptom you saw, what you were doing when it happened, and whether you can reproduce it. The version + commit values from `pgbelaycrew-agent version` and `console version` are the build identity — without them, triage is guesswork.
