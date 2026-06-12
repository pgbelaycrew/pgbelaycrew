# Scenario 08 — Restore points (light / safe / paranoid)

**Epics**: BE-09, AG-08 · **Automation**: smoke

## Goal
Three restore-point flavors persist correctly, the diff endpoint computes a
delta against current state, and the TTL worker expires aged points.

## Pre-conditions
- Scenarios 01–04 pass.

## Steps (UI)
1. Cluster B → Restore points → New.
2. Strategy `light`, name `before-migration-X`. Save.
3. New again, strategy `safe`, name `before-load`. (Triggers a backup-push.)
4. New again, strategy `paranoid`, name `before-major-upgrade`. (Triggers
   safe + L2 verification.)

## Expected
- Three rows in the table with the correct strategy badge.
- `before-load` and `before-major-upgrade` show `wal_lsn` and a related
  backup ID. `before-major-upgrade` also has a verification attestation.
- Diff endpoint returns a row count delta if you insert into `workload.orders`
  between creation and now:
  ```bash
  docker exec -u postgres pgbc-pg-b-primary \
    psql workload -c "INSERT INTO orders (customer_id, amount_cents) VALUES (2, 999);"
  ```

## TTL test
Set the TTL to a short window in the UI (e.g. 1 min) on `before-migration-X`,
wait, then trigger the daily worker:

```bash
docker exec pgbc-console /usr/local/bin/console -- debug restore-points expire
```

`before-migration-X` should transition to `expired`.

## On failure
- The `safe` and `paranoid` strategies depend on scenario 04 wiring — if
  backups don't run, restore points get stuck `pending`.
