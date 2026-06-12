# Scenario 09 — Restore: sandbox + recover-data

**Epics**: BE-08, AG-07 · **Automation**: smoke

## Goal
The two non-destructive restore intents work:
- `sandbox` — bring up a throwaway PG container and leave it running for
  inspection.
- `recover-data` — extract specific tables and ship them to a destination
  schema.

## Pre-conditions
- Scenarios 01–04 pass.

## Steps (UI)
1. Cluster A → Restores → `New restore`.
2. Intent `sandbox`. Source: latest backup. TTL: 30 min. Submit.
3. After it shows `succeeded`, click the sandbox link in the UI to get
   `host:port` and credentials. From the host:
   ```bash
   docker exec pgbc-console /usr/local/bin/console -- debug restore-sandbox-info <id>
   psql "host=… port=… user=… password=… dbname=workload" -c "SELECT count(*) FROM orders;"
   ```
4. New restore → intent `recover-data`. Pick `workload.orders`. Destination:
   create a new schema `restored_orders`. Submit.

## Expected
- Sandbox runs as `pgbc-sandbox-<id>` in the same docker network.
- Recover-data run completes; cluster-A primary now has
  `restored_orders.orders` populated with the rows from the chosen backup.

## On failure
- `docker logs pgbc-agent-a-primary | grep restore`.
- Sandbox restoration relies on the agent's Docker driver — confirm
  `/var/run/docker.sock` is reachable in the agent container if you enabled
  the host driver.
