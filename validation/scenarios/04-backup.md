# Scenario 04 — Backup policy + manual run + SSE relay + retention

**Epics**: BE-05, AG-04, BE-11 · **Automation**: smoke

## Goal
A backup policy attached to cluster-A produces a successful WAL-G basebackup
in MinIO, the UI streams progress events live, and retention drops obsolete
backups according to the configured rule.

## Pre-conditions
- Scenarios 01–03 pass.
- A storage backend `pgbc-cluster-a` exists and probes `ok` (seeded by
  `scripts/seed-data.sh`).

> **wal-g config is backend-managed.** There is no `walg.json` mounted into
> the managed-pg containers. The cluster defaults to
> `walg_managed_by="console"`, so creating the policy below is what makes
> the console render `walg.json` (from the storage backend + credentials +
> policy) and dispatch it to the agent over gRPC (`policy.apply`); the agent
> writes it to `/etc/pgbelaycrew/walg.json` (0600). Until then the file is
> absent and `archive_command` no-ops — this mirrors a fresh prod install.
> The backup itself connects to the local Postgres as the `postgres`
> superuser over the Unix socket (peer auth); the rendered config carries
> only storage creds, never PG creds.

## Steps (UI)
1. Cluster A → Backups → New policy.
2. Name `daily-full`, schedule `@daily`, full-only, retention `keep last 3`.
3. Save → `Run now`.
4. Watch the SSE stream attach automatically. Stages progress: `pg_start_backup
   → uploading → pg_stop_backup → finalizing → completed`.

> On the first `Save` the console dispatches `policy.apply`; confirm the
> agent materialised the config with
> `docker exec pgbc-pg-a-primary cat /etc/pgbelaycrew/walg.json`
> (it should now exist and contain `WALG_S3_PREFIX` + `AWS_*`, no PG creds).

## Expected
- A new entry appears under Backups with status `succeeded`.
- MinIO bucket `pgbc-backups-cluster-a` contains a `basebackups_005/` prefix
  with `base_*` blobs and `_backup_stop_sentinel.json`.
- Disk usage panel updates within ~30 s.

```bash
docker exec pgbc-minio mc ls --recursive local/pgbc-backups-cluster-a | head
```

## Retention check
1. Force three more runs (UI: `Run now` × 3).
2. Trigger the retention worker once (Settings → Maintenance → Run retention
   pass).
3. Bucket holds **exactly 3** basebackup directories.

## On failure
- The agent is embedded in the managed-pg container; check its wal-g output
  with `docker logs pgbc-pg-a-primary | grep -i wal-g` (or inspect
  `/var/log/pgbelaycrew/walg/` inside the container).
- `/etc/pgbelaycrew/walg.json` missing → no policy was applied yet, or the
  cluster has no storage backend attached. Re-run `scripts/seed-data.sh` and
  re-save the policy.
- `no pg_hba.conf entry` / `pg_backup_start` permission errors → the backup
  identity isn't the `postgres` superuser. Confirm `[walg.env]` in the
  agent toml pins `PGHOST=/var/run/postgresql` and `PGUSER=postgres`.
- WAL-G cannot reach `minio:9000` → DNS / network issue; verify
  `pgbc-pg-a-primary` is on the `pgbc` network.
