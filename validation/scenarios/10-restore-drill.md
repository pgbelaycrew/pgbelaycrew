# Scenario 10 — Restore drill (full cluster)

**Epics**: BE-08, AG-07 · **Automation**: manual

## Goal
Restore an entire cluster's data into a fresh datadir without disturbing
production. End state: a parallel running PG with cluster-B's data, distinct
from the live `pg-b-primary` and `pg-b-standby`.

## Pre-conditions
- Scenarios 01–04 pass.
- `docker compose --profile destructive up -d pg-restore-target` is running.

## Steps (UI)
1. Cluster B → Restores → New.
2. Intent `restore-cluster:drill`. Source: latest backup.
3. Target: `pg-restore-target`. Submit and follow the multi-stage progress.

## Expected
- The restore drives `wal-g backup-fetch` into the target's datadir, then
  starts PG and replays WAL up to a chosen LSN.
- The original `pg-b-primary` and `pg-b-standby` remain untouched.
- A diff query shows the same workload rows as the source backup point:
  ```bash
  docker exec -u postgres pgbc-pg-restore-target \
    psql workload -c "SELECT count(*) FROM customers, orders;"
  ```

## On failure
- `docker logs pgbc-pg-restore-target` for PG-side recovery errors.
- `docker logs pgbc-agent-b-primary | grep restore` for orchestration errors
  (the agent driving the restore is the one bound to the **source** cluster).
