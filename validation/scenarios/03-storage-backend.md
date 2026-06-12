# Scenario 03 — Storage backend declare + probe + rotate

**Epics**: BE-04 · **Automation**: smoke

## Goal
The console can register a MinIO-backed S3 backend, encrypt and persist its
credential, run a probe (list/put/get/delete), and rotate the access key in
3 steps without losing access.

## Pre-conditions
- Scenarios 01–02 pass.
- Operator is logged in as `admin` (rotation requires admin).

## Steps (UI)
1. Storage → New backend.
2. Type `s3`. Endpoint `http://minio:9000`, region `us-east-1`,
   bucket `pgbc-backups-cluster-a`, access key `pgbcadmin`,
   secret `pgbcadmin12345`. Path-style: on. SSL: off.
3. Save → `Probe now`. Expect status `ok` with 4 sub-checks green.
4. Click `Rotate credentials` → enter new secret (e.g. add a `2`) → confirm.
   Expect 3 progress steps: `staged → activated → old-revoked`.

## Expected
- Console DB row in `storage_backends` with `last_probe_status='ok'`.
- The probe leaves no leftover object in the bucket (probe path uses a
  random key it deletes on success).
- Rotation completes without the cluster's backups failing.

## On failure
- Inspect MinIO console at <http://localhost:9001> with `pgbcadmin /
  pgbcadmin12345`. Confirm bucket exists and is writable.
- `docker logs pgbc-console | grep storage_backend`.
