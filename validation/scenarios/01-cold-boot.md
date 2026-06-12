# Scenario 01 — Cold boot

**Epics**: BE-01, BE-02 · **Automation**: smoke

## Goal
Every harness service starts cleanly and is reachable from the host. OIDC
discovery is up; OpenAPI contract is served; metrics endpoint responds.

## Pre-conditions
- `./scripts/bootstrap.sh` has been run.
- `docker compose up -d` is running (default profile only).
- `./scripts/seal-init.sh` has been run (master key initialised &
  unsealed). The seal manager comes up `uninitialized` on a fresh DB
  and `sealed` after a restart; both block encrypted-data routes until
  Init/Unseal completes.

## Steps
```bash
curl -sf http://localhost/api/v1/healthz
curl -sf http://localhost/api/v1/version
curl -sf http://localhost/api/v1/openapi.yaml | head
curl -sf http://localhost:9091/metrics              | grep -m1 process_start_time_seconds
curl -sf http://localhost:5556/.well-known/openid-configuration | jq .issuer
docker compose ps
```

## Expected
- All five `curl` commands exit `0`.
- `docker compose ps` shows every container `Up` or `Up (healthy)`.
- `dex` issuer reports `http://localhost:5556`.

## On failure
- `docker compose logs --tail=200 console console-pg dex minio`.
- If most routes return 503 with `X-Pgbc-Sealed: true`, the master
  key is not unsealed — run `./scripts/seal-init.sh`.
