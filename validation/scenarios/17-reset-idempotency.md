# Scenario 17 — Reset & idempotency

**Epics**: meta · **Automation**: smoke

## Goal
`reset.sh` brings the harness back to a state that scenario 01 passes
against, in under 60 seconds on a warm Docker engine.

## Steps
```bash
time ./scripts/reset.sh
time ./scripts/bootstrap.sh
time docker compose up -d
./scripts/smoke.sh 01
```

## Expected
- `reset.sh` completes in well under 60 s (no image rebuild needed).
- `bootstrap.sh` completes in seconds (PKI is regenerated, but openssl is
  cheap).
- `docker compose up -d` re-uses cached images and is up in ~30 s.
- Scenario 01 passes again.

## On failure
- If reset blocks on a destructive container, ensure
  `--profile destructive` is included in the `docker compose down` invocation
  (it already is in `reset.sh`).
- If the next `up` rebuilds an image, you've changed the build context —
  expected. Subsequent runs should hit the cache.
