# Scenario 16 — Observability (Prometheus only)

**Epics**: BE-12 · **Automation**: manual

## Goal
Prometheus scrapes every target successfully; a kill of an agent flips its
`up` series to `0` within one scrape interval.

## Pre-conditions
- Scenarios 01–02 pass.

## Steps
```bash
# 1. All scrape targets `up`.
curl -sf "http://localhost:9092/api/v1/query?query=up" \
    | jq '.data.result[] | {job: .metric.job, instance: .metric.instance, up: .value[1]}'

# 2. Sample business queries (BE-12-01).
curl -sf "http://localhost:9092/api/v1/query?query=pgbelaycrew_backup_runs_total"            | jq .data.result
curl -sf "http://localhost:9092/api/v1/query?query=pgbelaycrew_agent_heartbeat_seconds"      | jq .data.result
curl -sf "http://localhost:9092/api/v1/query?query=pgbelaycrew_restore_runs_total"           | jq .data.result

# 3. Kill an agent and watch `up` flip.
docker stop pgbc-agent-a-primary
sleep 15
curl -sf "http://localhost:9092/api/v1/query?query=up{instance=\"agent-a-primary:9234\"}" \
    | jq '.data.result[0].value[1]'   # → "0"

# Recover.
docker start pgbc-agent-a-primary
```

## Expected
- All targets show `up=1` initially.
- After `docker stop`, the affected target reports `up=0` within the
  scrape interval (10 s default).

## On failure
- If a target never appears, double-check `config/prometheus/prometheus.yml`
  hostnames match the compose service names.
