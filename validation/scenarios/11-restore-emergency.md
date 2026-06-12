# Scenario 11 — Restore emergency (DESTRUCTIVE, gated)

**Epics**: BE-08, AG-07 · **Automation**: manual, gated by
`docker compose --profile destructive up` AND env `PGBC_VALIDATE_DESTRUCTIVE=1`

## Goal
The "production is down, restore over the primary right now" path. After
this scenario, `pg-restore-target` has been wiped and reseeded from a backup.

## Why it's gated
This scenario writes over a real datadir. It is only permitted when **both**
gates are open:
- the compose profile `destructive` is active (the target container exists),
- the env var `PGBC_VALIDATE_DESTRUCTIVE=1` is set (scripts/UI refuse without it).

## Pre-conditions
- Scenarios 01–04 + 10 pass.
- `pg-restore-target` is up.

## Steps
```bash
# Open both gates explicitly.
docker compose -f docker-compose.yml -f docker-compose.destructive.yml \
    --profile destructive up -d
PGBC_VALIDATE_DESTRUCTIVE=1 ./scripts/smoke.sh 11
```

In the UI:
1. Cluster B → Restores → New.
2. Intent `emergency`. Confirm by typing the cluster name verbatim — the UI
   refuses anything else.
3. Approval: a second admin (`operator@pgbelaycrew.local`) must approve
   from another browser/incognito window before the run starts. The requester
   cannot approve their own request.

## Expected
- Console writes a verbose audit trail (every stage = one row).
- `pg-restore-target` is stopped, datadir wiped, restored from the backup,
  and started back up.
- The cluster lock prevents any concurrent restore on the same target.

## On failure
- The destructive flow has cooperative abort: hit `Abort` in the UI; the
  console asks the agent to stop, perform cleanup, and unlock the cluster.
- `docker logs pgbc-pg-restore-target` for PG errors mid-restore.

## Recovery from a failed run
```bash
docker compose -f docker-compose.yml -f docker-compose.destructive.yml \
    --profile destructive rm -fsv pg-restore-target
docker volume rm pgbc-validation_destructive-restore-target-data
docker compose -f docker-compose.yml -f docker-compose.destructive.yml \
    --profile destructive up -d pg-restore-target
```
