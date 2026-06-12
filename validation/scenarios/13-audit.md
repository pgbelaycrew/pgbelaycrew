# Scenario 13 — Audit log hash-chain + CSV export + WORM export

**Epics**: BE-10 · **Automation**: smoke

## Goal
The audit log is hash-chained and tamper-evident; CSV streaming export
works; the daily S3 export lands in the WORM bucket and cannot be deleted.

## Pre-conditions
- Several scenarios above have been run, populating the audit log.

## Steps
```bash
# 1. Hash-chain verify.
curl -sf -b ./cookie http://localhost/api/v1/audit-log/verify | jq .

# 2. CSV export (streamed).
curl -sf -b ./cookie -H "accept: text/csv" \
    http://localhost/api/v1/audit-log?from=2026-01-01 | head

# 3. Daily S3 export — kick the worker manually.
docker exec pgbc-console /usr/local/bin/console -- debug audit-export run

# 4. Try to delete the export object — must fail.
docker exec pgbc-minio mc rm local/pgbc-audit-export/$(docker exec pgbc-minio mc ls local/pgbc-audit-export | head -1 | awk '{print $NF}')
```

## Expected
- Verify endpoint returns `{ "verified": true, "head": "...", "rows": N }`.
- CSV stream begins with the expected column header line.
- `mc rm` step exits non-zero with an `Object is locked` (or governance-mode)
  error. WORM is the goal.

## Tamper test
```bash
# Forge a row (don't do this in prod 🙂).
docker exec pgbc-console-pg \
    psql -U pgbc -d pgbelaycrew \
    -c "UPDATE audit_log SET payload = jsonb_set(payload, '{tampered}', 'true') WHERE id = (SELECT id FROM audit_log ORDER BY seq DESC LIMIT 1);"

# Re-run verify — must fail.
curl -sf -b ./cookie http://localhost/api/v1/audit-log/verify | jq .verified
```

`verified` should now be `false` with the offending row identified.

## On failure
- If the WORM check passes (delete succeeds), your MinIO image is older than
  the pinned `RELEASE.2024-09-22T00-33-43Z` — do not downgrade.
