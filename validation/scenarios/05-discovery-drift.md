# Scenario 05 — Discovery + drift detection

**Epics**: BE-06, AG-03, AG-05 · **Automation**: manual

## Goal
The agent reports its observed PG configuration; making a runtime change on
the managed PG (`ALTER SYSTEM`) flips the cluster's drift status from
`in-sync` to `drift` within one discovery cycle.

## Pre-conditions
- Scenarios 01–04 pass.

## Steps
```bash
# 1. Confirm the current snapshot is `in-sync` in the UI (Configuration tab).

# 2. Mutate a tracked GUC live on cluster-B primary.
docker exec -u postgres pgbc-pg-b-primary psql -c "
  ALTER SYSTEM SET work_mem = '32MB';
  SELECT pg_reload_conf();
"

# 3. Force a discovery pass (agent honours SIGUSR1, or wait 5 min).
docker exec pgbc-agent-b-primary kill -USR1 1 || true
```

## Expected
- Within ~30 s the UI shows cluster-B as `drift`.
- The drift card lists the changed GUC `work_mem: 8MB → 32MB`.
- Drift mode `report-only` (per `cluster-b-primary.toml`) means the agent
  reports but does not auto-revert.

## Reset
```bash
docker exec -u postgres pgbc-pg-b-primary psql -c "
  ALTER SYSTEM RESET work_mem;
  SELECT pg_reload_conf();
"
```

## On failure
- If discovery never updates, check `docker logs pgbc-agent-b-primary | grep
  discovery`. The observer role must be present (seed `00-observer-role.sql`).
