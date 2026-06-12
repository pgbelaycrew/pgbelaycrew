# Scenario 06 — Config Advisor end-to-end

**Epics**: BE-06, AG-05 · **Automation**: manual

## Goal
Walk a config change through the full advisor pipeline:
**snapshot → propose → diff → dry-run → apply → 24h-surveillance → rollback**.

## Pre-conditions
- Scenarios 01–05 pass.
- Cluster-B reports findings (UI: Configuration → Findings tab).

## Steps (UI)
1. Cluster B → Configuration → Profiles → choose `oltp-balanced`.
2. `Propose changes` → review the diff (work_mem, effective_cache_size,
   autovacuum tuning).
3. `Dry-run`. Expect a green report with `0 errors, N warnings`.
4. `Apply`. The UI shows three stages: `pre-checks → applied → post-validation`.
5. The post-apply backup runs automatically (BE-06-10) — wait for it.
6. To force the 24-hour surveillance loop without waiting, hit:
   ```bash
   docker exec pgbc-console /usr/local/bin/console -- debug surveillance trigger cluster-b
   ```
   *(if the debug command isn't shipped in your build, simply wait the full
   period or set `PGBC_SURVEILLANCE_INTERVAL=1m` on the console env and
   restart `console`.)*
7. `Rollback`. Confirm. The cluster returns to the previous config.

## Expected
- Audit log shows entries `config.proposed`, `config.dry-run`,
  `config.applied`, `config.surveillance.passed`, `config.rolled-back`.
- After step 7, `pg_settings.work_mem` matches the original value.

## On failure
- `docker logs pgbc-console | grep config_advisor`.
- The agent's `apply` runs `ALTER SYSTEM` + `pg_reload_conf()`; verify the
  agent has not been demoted to `degraded`.
