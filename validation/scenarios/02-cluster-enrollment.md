# Scenario 02 — Cluster + agent enrollment

**Epics**: BE-02, BE-03, AG-01, AG-02 · **Automation**: smoke

## Goal
Both logical clusters exist in the console, all three agents complete the
mTLS handshake, and the console reports each agent as `connected` with a
recent heartbeat.

## Pre-conditions
- Scenario 01 passes.

## Steps
```bash
# Mint tokens + run `agent enroll` inside each container.
./scripts/enroll-agents.sh

# Restart agents so the heartbeat loop picks up the freshly minted certs.
docker compose restart agent-a-primary agent-b-primary agent-b-standby

# Confirm agents see their cert.
docker exec pgbc-agent-a-primary pgbelaycrew-agent diag
docker exec pgbc-agent-b-primary pgbelaycrew-agent diag
docker exec pgbc-agent-b-standby pgbelaycrew-agent diag

# Console-side check (UI: clusters → cluster-A and cluster-B → Agents tab).
# Each agent should be `connected`, last-heartbeat under 30 s.
```

## Expected
- `pgbelaycrew-agent diag` shows `✓ client certificate present`,
  `✓ wal-g binary present`, `✓ console reachable`.
- UI lists 1 agent under cluster-A and 2 agents under cluster-B.
- `last_heartbeat_at` updates while watching the page.

## On failure
- `docker logs pgbc-agent-a-primary` — look for `connect: connection refused`
  (PKI mismatch) or `unauthorized` (token reuse).
- `./scripts/enroll-agents.sh` is idempotent; rerun with `--force` if the
  container has a stale cert.
- If the gRPC handshake fails, check `console` logs for cert SAN mismatches —
  the SAN list passed to `grpcsrv.Listen(..., []string{"console","localhost"})`
  in `cmd/console/main.go` is what gets minted into the serving cert.
