# Scenario 07 — Verification L1 + L2

**Epics**: BE-07, AG-06 · **Automation**: smoke

## Goal
A backup proves recoverable end-to-end:
- L1 = WAL-G integrity check
- L2 = full restore into a sandbox container, smoke query, RTO measurement

## Pre-conditions
- Scenarios 01–04 pass.
- At least one successful backup exists for cluster-A.

## Steps (UI)
1. Cluster A → Verifications → New scenario.
2. Type L1 → schedule `manual`. Save → Run.
3. New scenario L2 → smoke assertions
   `SELECT count(*) FROM customers > 0`. Save → Run.

## Expected
- L1 completes in seconds with `status=passed` and a fingerprint of the
  WAL-G manifest.
- L2 spins up a Docker sandbox (`pgbc-verify-*`) on the agent host, restores
  the basebackup, replays WAL, runs the smoke query, and tears down. RTO is
  recorded in seconds.
- The `attestations` table in the console DB has an Ed25519-signed row.

```bash
docker exec pgbc-console-pg \
  psql -U pgbc -d pgbelaycrew \
  -c "select id, scenario_id, status, rto_ms, signed_at from attestations \
      order by signed_at desc limit 5;"
```

## On failure
- `docker logs pgbc-agent-a-primary | grep verify`.
- If the sandbox cannot start, the agent needs the docker socket — check the
  compose file mounts `/var/run/docker.sock` *if* you opted in. The default
  harness keeps the host driver disabled (per `cluster-a-primary.toml`); use
  the in-container Docker driver instead.
