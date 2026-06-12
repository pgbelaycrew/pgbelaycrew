#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Validation harness smoke runner.
#
# Drives the real OIDC login (no backend dev shortcuts) and walks the smoke
# subset of SPEC.md §7 with concrete API calls.
#
# Modes:
#   ./scripts/smoke.sh                 read-only (default), idempotent
#   ./scripts/smoke.sh --write         opt-in: triggers a real backup full +
#                                       delta and creates a real restore
#                                       point on every cluster, then verifies
#                                       the side-effects (rows, MinIO, audit).
#                                       Same effect: PGBC_SMOKE_WRITE=1
#   ./scripts/smoke.sh 01 02 03        run a subset of read-only scenarios
#
# Compatible with bash 3 (macOS default) — no associative arrays.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

PROM="${PROMETHEUS_URL:-http://localhost:9092}"

WRITE_MODE=0
SCENARIO_ARGS=()
for a in "$@"; do
    case "$a" in
        --write) WRITE_MODE=1 ;;
        --help|-h)
            sed -n '2,17p' "$0" >&2
            exit 0
            ;;
        *) SCENARIO_ARGS+=("$a") ;;
    esac
done
if [ "${PGBC_SMOKE_WRITE:-0}" = "1" ]; then WRITE_MODE=1; fi

COOKIE_JAR="$(mktemp)"
trap 'rm -f "$COOKIE_JAR"' EXIT

# shellcheck source=lib/login.sh
. "$HERE/scripts/lib/login.sh"

PASS=0; FAIL=0; SKIP=0
red()   { printf '\033[31m%s\033[0m\n' "$*"; }
green() { printf '\033[32m%s\033[0m\n' "$*"; }
gray()  { printf '\033[90m%s\033[0m\n' "$*"; }
ok()    { green "  PASS — $1"; PASS=$((PASS+1)); }
fail()  { red   "  FAIL — $1"; FAIL=$((FAIL+1)); }
skip()  { gray  "  SKIP — $1"; SKIP=$((SKIP+1)); }
section() { printf '\n[%s] %s\n' "$1" "$2"; }
is_num()  { [[ "$1" =~ ^[0-9]+$ ]]; }

LOGGED_IN=0
ensure_login() {
    if [ "$LOGGED_IN" -eq 1 ]; then return 0; fi
    if pgbc_login; then LOGGED_IN=1; return 0; fi
    return 1
}

# Wait for `psql -tA -c "<query>"` to return one of the expected values.
# Returns the actual value on stdout once matched; empty + non-zero on timeout.
#
# Args:  <max-seconds> <query> <space-separated expected values>
psql_wait() {
    local timeout="$1"; local query="$2"; local expected="$3"
    local actual
    for _ in $(seq 1 "$timeout"); do
        actual="$(docker exec pgbc-console-pg psql -U pgbc -d pgbelaycrew -tA -c "$query" 2>/dev/null | tr -d '[:space:]' || true)"
        for e in $expected; do
            if [ "$actual" = "$e" ]; then printf '%s' "$actual"; return 0; fi
        done
        sleep 1
    done
    printf '%s' "$actual"
    return 1
}

# Fetch the cluster ID for a given name.
cluster_id_by_name() {
    pgbc_api_get /api/v1/clusters \
        | jq -r --arg n "$1" '.data[]? | select(.name==$n) | .id' \
        | head -1
}

# MinIO mc helper. The minio-init container ran once, so we set up the alias
# inside pgbc-minio every time (idempotent) and run mc as needed.
mc() {
    docker exec pgbc-minio sh -c \
        "mc alias set m http://minio:9000 pgbcadmin pgbcadmin12345 >/dev/null 2>&1 && mc $*"
}

#--- 01: cold boot -----------------------------------------------------------
s01() {
    section 01 "cold boot"
    curl -sf "$CONSOLE/api/v1/healthz"  >/dev/null && ok "console healthz"  || fail "console healthz"
    curl -sf "$CONSOLE/api/v1/version"  >/dev/null && ok "console version"  || fail "console version"
    curl -sf "http://localhost:9091/metrics"                          >/dev/null && ok "console metrics"  || fail "console metrics"
    curl -sf "http://localhost:5556/.well-known/openid-configuration" >/dev/null && ok "dex discovery"    || fail "dex discovery"
    curl -sf "$CONSOLE/"                >/dev/null && ok "ui served via haproxy"   || fail "ui served via haproxy"
    # Seal manager must be unsealed for the rest of smoke to do anything
    # meaningful — encrypted-data routes 503 when sealed/uninitialized.
    local seal_state
    seal_state="$(curl -sf "$CONSOLE/api/v1/seal/status" | jq -r '.state' 2>/dev/null || echo unknown)"
    if [ "$seal_state" = "unsealed" ]; then
        ok "seal state=unsealed"
    else
        fail "seal state=$seal_state — run ./scripts/seal-init.sh"
    fi
}

#--- 02: agent enrollment status --------------------------------------------
s02() {
    section 02 "cluster + agent enrollment"
    # The agent runs as a supervised process inside each managed-pg
    # container (managed-pg-with-agent.Dockerfile); there are no
    # standalone pgbc-agent-* containers. Check the process is alive in
    # each PG container — its presence implies enrollment landed and the
    # supervisor handed off from the cert-wait loop.
    local pg_containers="pgbc-pg-a-primary pgbc-pg-b-primary pgbc-pg-b-standby"
    for c in $pg_containers; do
        if ! docker ps --format '{{.Names}}' | grep -qx "$c"; then
            fail "$c container not running (agent host)"
            continue
        fi
        if docker exec "$c" pgrep -f 'pgbelaycrew-agent run' >/dev/null 2>&1; then
            ok "agent process running in $c"
        else
            fail "agent process not running in $c — run ./scripts/enroll-agents.sh"
        fi
    done
    if ! ensure_login; then fail "OIDC login"; return; fi
    local clusters cluster_id total=0 count
    clusters="$(pgbc_api_get /api/v1/clusters | jq -r '.data[].id' 2>/dev/null || true)"
    if [ -z "$clusters" ]; then fail "console: list clusters"; return; fi
    for cluster_id in $clusters; do
        count="$(pgbc_api_get "/api/v1/clusters/$cluster_id/agents" \
                | jq 'length' 2>/dev/null || echo NaN)"
        if is_num "$count"; then
            total=$((total + count))
            ok "cluster $cluster_id has $count enrolled agent(s)"
        else
            fail "agents list for $cluster_id"
        fi
    done
    if [ "$total" -ge 3 ]; then ok "all 3 agents enrolled"
    else skip "$total/3 agents enrolled — run ./scripts/enroll-agents.sh"
    fi
}

#--- 03: storage backend list -----------------------------------------------
s03() {
    section 03 "storage backend"
    if ! ensure_login; then fail "login"; return; fi
    local count
    count="$(pgbc_api_get /api/v1/storage-backends | jq '.data | length' 2>/dev/null || echo NaN)"
    if ! is_num "$count"; then fail "list storage backends"
    elif [ "$count" -eq 0 ]; then skip "no storage backend yet — run ./scripts/seed-data.sh"
    else ok "console reports $count storage backend(s)"
    fi
}

#--- 04: backup full + delta + MinIO verify ---------------------------------
s04() {
    section 04 "backup"
    if ! ensure_login; then fail "login"; return; fi
    local clusters cluster_id name
    clusters="$(pgbc_api_get /api/v1/clusters | jq -r '.data[].id' 2>/dev/null || true)"
    if [ -z "$clusters" ]; then skip "no cluster yet"; return; fi

    # Read-only step: every cluster has its backups list endpoint reachable.
    for cluster_id in $clusters; do
        local count
        count="$(pgbc_api_get "/api/v1/clusters/$cluster_id/backups" \
                | jq '.data | length' 2>/dev/null || echo NaN)"
        if is_num "$count"; then ok "cluster $cluster_id list reachable ($count entries)"
        else fail "backups list for $cluster_id"
        fi
    done
    if [ "$WRITE_MODE" -ne 1 ]; then
        skip "write tests gated — pass --write to run real backup full+delta + MinIO check"
        return
    fi

    # Write tests: run on cluster-a + cluster-b in turn. Both have a storage
    # backend attached by seed-data.sh; we use the per-cluster bucket.
    local cl
    for cl in cluster-a cluster-b; do
        cluster_id="$(cluster_id_by_name "$cl")"
        [ -n "$cluster_id" ] || { fail "$cl: not found"; continue; }
        local bucket="pgbc-backups-$cl"

        # Full ----------------------------------------------------------------
        local run_id final_status
        run_id="$(pgbc_api_post "/api/v1/clusters/$cluster_id/backups" \
                  '{"type":"full","reason":"smoke"}' | jq -r '.id')"
        if [ -z "$run_id" ] || [ "$run_id" = "null" ]; then
            fail "$cl: full trigger"; continue
        fi
        final_status="$(psql_wait 60 \
            "SELECT status FROM backup_runs WHERE id='$run_id'" \
            "success failed" || true)"
        if [ "$final_status" = "success" ]; then ok "$cl: full → success ($run_id)"
        else fail "$cl: full ended in '$final_status'"; continue
        fi

        # Find the latest base_* in MinIO and confirm its sentinel exists.
        local latest_full
        latest_full="$(mc ls "m/$bucket/basebackups_005/" 2>/dev/null \
                      | awk '{print $NF}' | sed 's:/$::' \
                      | grep -E '^base_[0-9A-F]+$' \
                      | sort | tail -1)"
        if [ -n "$latest_full" ]; then
            ok "$cl: MinIO holds $latest_full"
        else
            fail "$cl: no base_* object in MinIO bucket $bucket"
        fi

        # Delta ---------------------------------------------------------------
        run_id="$(pgbc_api_post "/api/v1/clusters/$cluster_id/backups" \
                  '{"type":"delta","reason":"smoke"}' | jq -r '.id')"
        if [ -z "$run_id" ] || [ "$run_id" = "null" ]; then
            fail "$cl: delta trigger"; continue
        fi
        final_status="$(psql_wait 60 \
            "SELECT status FROM backup_runs WHERE id='$run_id'" \
            "success failed" || true)"
        if [ "$final_status" = "success" ]; then ok "$cl: delta → success ($run_id)"
        else fail "$cl: delta ended in '$final_status'"; continue
        fi

        # Delta object name carries the parent's name after _D_. Filter
        # to directories (lines ending with `/`) so we don't match the
        # `*_backup_stop_sentinel.json` file that lives next to them.
        local latest_delta
        latest_delta="$(mc ls "m/$bucket/basebackups_005/" 2>/dev/null \
                       | awk '$NF ~ /\/$/ {print $NF}' | sed 's:/$::' \
                       | grep '_D_' | sort | tail -1)"
        if [ -n "$latest_delta" ]; then
            ok "$cl: MinIO holds delta $latest_delta"
        else
            fail "$cl: no *_D_* object in $bucket — delta produced a full"
        fi

        # Final shape check: row has populated metadata, not all zeros.
        local size
        size="$(docker exec pgbc-console-pg psql -U pgbc -d pgbelaycrew -tA -c \
                "SELECT size_bytes FROM backup_runs WHERE id='$run_id'" 2>/dev/null \
                | tr -d '[:space:]')"
        if is_num "$size" && [ "$size" -gt 0 ]; then
            ok "$cl: row size_bytes=$size"
        else
            fail "$cl: row size_bytes empty/zero"
        fi
    done
}

#--- 07: verifications -------------------------------------------------------
s07() {
    section 07 "verification"
    if ! ensure_login; then fail "login"; return; fi
    local clusters cluster_id count
    clusters="$(pgbc_api_get /api/v1/clusters | jq -r '.data[].id' 2>/dev/null || true)"
    if [ -z "$clusters" ]; then skip "no cluster yet"; return; fi

    # Read-only: list endpoint reachable on every cluster.
    for cluster_id in $clusters; do
        count="$(pgbc_api_get "/api/v1/clusters/$cluster_id/verifications" \
                | jq '.data | length' 2>/dev/null || echo NaN)"
        if is_num "$count"; then ok "cluster $cluster_id list reachable ($count entries)"
        else fail "verifications list for $cluster_id"
        fi
    done
    if [ "$WRITE_MODE" -ne 1 ]; then
        skip "write tests gated — pass --write to trigger a verification"
        return
    fi

    # Write: trigger an L2 verification on cluster-a, wait for terminal
    # state. L2 needs a successful full backup — assume scenario 04 --write
    # ran (or skip cleanly if not).
    local cluster_id_a
    cluster_id_a="$(cluster_id_by_name cluster-a)"
    [ -n "$cluster_id_a" ] || { fail "cluster-a: not found"; return; }

    local has_full
    has_full="$(pgbc_api_get "/api/v1/clusters/$cluster_id_a/backups" \
               | jq '[.data[] | select(.type=="full" and .status=="success")] | length')"
    if ! is_num "$has_full" || [ "$has_full" -eq 0 ]; then
        skip "no successful full backup yet — run scenario 04 --write first"
        return
    fi

    local v_id
    v_id="$(pgbc_api_post "/api/v1/clusters/$cluster_id_a/verifications" \
            '{"level":"L2","backupId":null}' | jq -r '.id')"
    if [ -z "$v_id" ] || [ "$v_id" = "null" ]; then
        fail "cluster-a: trigger verification"; return
    fi
    local final_status
    final_status="$(psql_wait 15 \
        "SELECT status FROM verification_runs WHERE id='$v_id'" \
        "success failed" || true)"
    if [ "$final_status" = "success" ]; then
        ok "cluster-a: verification L2 → success ($v_id)"
    else
        fail "cluster-a: verification ended in '$final_status'"; return
    fi

    local rto driver
    rto="$(docker exec pgbc-console-pg psql -U pgbc -d pgbelaycrew -tA -c \
           "SELECT COALESCE(rto_measured_seconds,0) FROM verification_runs WHERE id='$v_id'" 2>/dev/null \
           | tr -d '[:space:]')"
    driver="$(docker exec pgbc-console-pg psql -U pgbc -d pgbelaycrew -tA -c \
              "SELECT sandbox_driver::text FROM verification_runs WHERE id='$v_id'" 2>/dev/null \
              | tr -d '[:space:]')"
    is_num "$rto" && [ "$rto" -gt 0 ] && ok "cluster-a: rto_measured_seconds=$rto" || fail "cluster-a: rto_measured_seconds zero"
    [ "$driver" = "docker" ] && ok "cluster-a: sandbox_driver=docker" || fail "cluster-a: sandbox_driver=$driver"
}

#--- 08: restore points (light) ---------------------------------------------
s08() {
    section 08 "restore points"
    if ! ensure_login; then fail "login"; return; fi
    local clusters cluster_id count
    clusters="$(pgbc_api_get /api/v1/clusters | jq -r '.data[].id' 2>/dev/null || true)"
    if [ -z "$clusters" ]; then skip "no cluster yet"; return; fi

    # Read-only: list reachable on every cluster.
    for cluster_id in $clusters; do
        count="$(pgbc_api_get "/api/v1/clusters/$cluster_id/restore-points" \
                | jq '.data | length' 2>/dev/null || echo NaN)"
        if is_num "$count"; then ok "cluster $cluster_id list reachable ($count entries)"
        else fail "restore points list for $cluster_id"
        fi
    done
    if [ "$WRITE_MODE" -ne 1 ]; then
        skip "write tests gated — pass --write to create a real light restore point"
        return
    fi

    # Write: create a `light` restore point on each cluster, wait for valid,
    # validate the captured pre-state.
    local cl
    for cl in cluster-a cluster-b; do
        cluster_id="$(cluster_id_by_name "$cl")"
        [ -n "$cluster_id" ] || { fail "$cl: not found"; continue; }
        local rp_name="rp-smoke-$(date +%s%N | tail -c 8)"
        local rp_id
        rp_id="$(pgbc_api_post "/api/v1/clusters/$cluster_id/restore-points" \
                "{\"name\":\"$rp_name\",\"displayName\":\"smoke $rp_name\",\"mode\":\"light\",\"ttlDays\":7}" \
                | jq -r '.id')"
        if [ -z "$rp_id" ] || [ "$rp_id" = "null" ]; then
            fail "$cl: rp create"; continue
        fi
        local status
        status="$(psql_wait 15 \
            "SELECT status FROM restore_points WHERE id='$rp_id'" \
            "valid incomplete" || true)"
        if [ "$status" = "valid" ]; then ok "$cl: rp $rp_name → valid"
        else fail "$cl: rp $rp_name → '$status'"; continue
        fi

        # Pre-state assertions.
        local row
        row="$(docker exec pgbc-console-pg psql -U pgbc -d pgbelaycrew -tA -c \
              "SELECT lsn || '|' || size_bytes || '|' || table_count || '|' || COALESCE(schema_hash,'') FROM restore_points WHERE id='$rp_id'" 2>/dev/null \
              | tr -d '[:space:]')"
        IFS='|' read -r lsn size tcnt hash <<<"$row"
        [ -n "$lsn" ]            && ok "$cl: lsn=$lsn"                || fail "$cl: lsn empty"
        is_num "$size" && [ "$size" -gt 0 ] && ok "$cl: size=$size"   || fail "$cl: size_bytes empty/zero"
        is_num "$tcnt" && [ "$tcnt" -gt 0 ] && ok "$cl: tables=$tcnt" || fail "$cl: table_count zero"
        [ -n "$hash" ] && [ "${#hash}" -ge 16 ] && ok "$cl: schema_hash=${hash:0:12}…" || fail "$cl: schema_hash empty/short"
    done
}

#--- 09: restores list ------------------------------------------------------
s09() {
    section 09 "restores"
    if ! ensure_login; then fail "login"; return; fi
    local clusters cluster_id count
    clusters="$(pgbc_api_get /api/v1/clusters | jq -r '.data[].id' 2>/dev/null || true)"
    if [ -z "$clusters" ]; then skip "no cluster yet"; return; fi
    for cluster_id in $clusters; do
        count="$(pgbc_api_get "/api/v1/clusters/$cluster_id/restores" \
                | jq '.data | length' 2>/dev/null || echo NaN)"
        if ! is_num "$count"; then fail "restores list for $cluster_id"
        else ok "cluster $cluster_id has $count restore(s)"
        fi
    done
}

#--- 10: sandbox restore (real) ---------------------------------------------
# Requires --write because it provisions a real wal-g fetch + sidecar PG.
# Walks the row from `pending` → `success` and asserts:
#   - sandbox_endpoint is set (sandbox container reachable on pgbc network)
#   - the sandbox PG actually accepts connections
#   - all stages are 'done'
s10() {
    section 10 "restore — sandbox (real)"
    if [ "$WRITE_MODE" -ne 1 ]; then
        skip "write tests gated — pass --write to run a real sandbox restore"
        return
    fi
    if ! ensure_login; then fail "login"; return; fi
    local cluster_id run_id
    cluster_id="$(cluster_id_by_name cluster-a)"
    [ -z "$cluster_id" ] && { fail "cluster-a not found"; return; }

    run_id="$(pgbc_api_post "/api/v1/clusters/$cluster_id/restores" \
              '{"intent":"sandbox","targetType":"latest","reason":"smoke"}' \
              | jq -r '.id // empty')"
    [ -z "$run_id" ] && { fail "create sandbox restore"; return; }
    ok "queued sandbox restore $run_id"

    # Poll up to 4 minutes — wal-g backup-fetch + PG init takes a while.
    local i=0 status
    while [ $i -lt 80 ]; do
        status="$(pgbc_api_get "/api/v1/restores/$run_id" | jq -r '.status // empty')"
        case "$status" in
            success|failed|aborted) break ;;
        esac
        sleep 3; i=$((i+1))
    done
    [ "$status" = "success" ] && ok "sandbox restore reached success" \
                              || { fail "sandbox restore terminal status=$status"; return; }

    local endpoint
    endpoint="$(pgbc_api_get "/api/v1/restores/$run_id" | jq -r '.sandboxEndpoint // empty')"
    [ -n "$endpoint" ] && ok "sandbox endpoint=$endpoint" \
                       || fail "sandbox endpoint unset"

    # Confirm the sandbox actually accepts connections via a one-shot psql
    # exec on the pgbc network (the sandbox is in-network only).
    if docker run --rm --network pgbc-validation -e PGPASSWORD=postgres \
            postgres:16-alpine psql "host=$(echo "$endpoint" | cut -d: -f1) port=5432 user=postgres dbname=postgres sslmode=disable" \
            -c "SELECT 1" >/dev/null 2>&1; then
        ok "sandbox PG accepts connections"
    else
        fail "sandbox PG unreachable at $endpoint"
    fi

    # All four stages should be 'done'.
    local done_stages
    done_stages="$(pgbc_api_get "/api/v1/restores/$run_id" \
                  | jq '[.stages[] | select(.status == "done")] | length' 2>/dev/null || echo 0)"
    [ "$done_stages" -ge 4 ] && ok "$done_stages/4 stages done" \
                             || fail "stages done=$done_stages (expected 4)"
}

#--- 11: emergency restore (gated) ------------------------------------------
s11() {
    section 11 "restore — emergency (DESTRUCTIVE)"
    if [ "${PGBC_VALIDATE_DESTRUCTIVE:-0}" != "1" ]; then
        skip "PGBC_VALIDATE_DESTRUCTIVE=1 not set — skipped"; return
    fi
    skip "destructive runner wiring — see scenarios/11-restore-emergency.md"
}

#--- 13: audit log ----------------------------------------------------------
s13() {
    section 13 "audit log"
    if ! ensure_login; then fail "login"; return; fi
    local before count
    before="$(pgbc_api_get '/api/v1/audit-log?limit=1' \
             | jq '.data[0].id // 0' 2>/dev/null || echo NaN)"
    if ! is_num "$before"; then fail "audit log read"; return; fi
    ok "audit log head seq=$before"

    if [ "$WRITE_MODE" -eq 1 ]; then
        # Trigger one cheap audited action and assert the head moved.
        local cluster_id
        cluster_id="$(cluster_id_by_name cluster-a)"
        if [ -n "$cluster_id" ]; then
            local rp_name="rp-audit-$(date +%s%N | tail -c 8)"
            pgbc_api_post "/api/v1/clusters/$cluster_id/restore-points" \
                "{\"name\":\"$rp_name\",\"displayName\":\"audit\",\"mode\":\"light\",\"ttlDays\":7}" >/dev/null || true
            sleep 2
            local after
            after="$(pgbc_api_get '/api/v1/audit-log?limit=1' \
                    | jq '.data[0].id // 0' 2>/dev/null || echo NaN)"
            if is_num "$after" && [ "$after" -gt "$before" ]; then
                ok "audit log advanced ${before}→${after}"
            else
                fail "audit log did not advance after RP create"
            fi
        fi
    fi
}

#--- 14: compliance ---------------------------------------------------------
s14() {
    section 14 "compliance"
    if ! ensure_login; then fail "login"; return; fi
    local frameworks
    frameworks="$(pgbc_api_get /api/v1/compliance/frameworks \
                | jq 'if type=="array" then length else (.data | length) end' \
                2>/dev/null || echo NaN)"
    if ! is_num "$frameworks"; then fail "compliance frameworks list"
    elif [ "$frameworks" -eq 0 ]; then skip "no frameworks seeded yet"
    else ok "console reports $frameworks framework(s)"
    fi
}

#--- 15: realtime + sinks ---------------------------------------------------
s15() {
    section 15 "realtime"
    curl -sf http://localhost:8025         >/dev/null && ok "mailhog reachable"     || fail "mailhog reachable"
    curl -sf http://localhost:8081         >/dev/null && ok "webhook-sink reachable" || fail "webhook-sink reachable"
    if ! ensure_login; then fail "login"; return; fi
    local code
    code="$(pgbc_curl -o /dev/null -w '%{http_code}' --silent \
            -m 2 -H 'accept: text/event-stream' "$CONSOLE/api/v1/events" 2>/dev/null || true)"
    case "$code" in
        200|000) ok "SSE /events responded" ;;
        *)       fail "SSE /events returned $code" ;;
    esac

    if [ "$WRITE_MODE" -eq 1 ]; then
        # Verify the bus actually fans out: subscribe, trigger, parse.
        local cluster_id sse_out
        cluster_id="$(cluster_id_by_name cluster-a)"
        sse_out="$(mktemp)"
        ( pgbc_curl -N --silent -m 4 -H 'accept: text/event-stream' \
            "$CONSOLE/api/v1/events" >"$sse_out" 2>/dev/null & )
        sleep 0.5
        if [ -n "$cluster_id" ]; then
            pgbc_api_post "/api/v1/clusters/$cluster_id/backups" \
                '{"type":"delta","reason":"sse-smoke"}' >/dev/null || true
        fi
        sleep 4
        if grep -qE '^event: (backup\.completed|backup\.progress|cluster\.created)' "$sse_out"; then
            ok "SSE delivered backup/cluster events"
        else
            fail "SSE produced no recognised events in 4s"
        fi
        rm -f "$sse_out"
    fi
}

#--- 16: prometheus ---------------------------------------------------------
s16() {
    section 16 "observability (prometheus)"
    local up_total up_ones
    up_total="$(curl -sf "$PROM/api/v1/query?query=up" \
                | jq -r '.data.result | length' 2>/dev/null || echo 0)"
    up_ones="$(curl -sf "$PROM/api/v1/query?query=up==1" \
              | jq -r '.data.result | length' 2>/dev/null || echo 0)"
    [ "$up_total" -ge 4 ] && ok "prometheus has $up_total scrape targets" \
                          || fail "prometheus targets: $up_total"
    [ "$up_ones" -ge 1 ]  && ok "$up_ones targets healthy (up=1)" \
                          || fail "no targets up"
}

#--- 17: container roster ---------------------------------------------------
s17() {
    section 17 "reset & idempotency"
    # Agent runs inside the managed-pg containers — no standalone
    # pgbc-agent-* containers are expected.
    local expected=(pgbc-haproxy pgbc-console pgbc-console-pg pgbc-dex pgbc-minio
                    pgbc-pg-a-primary pgbc-pg-b-primary pgbc-pg-b-standby
                    pgbc-prometheus pgbc-mailhog pgbc-webhook-sink pgbc-ui)
    for c in "${expected[@]}"; do
        if docker ps --format '{{.Names}}' | grep -qx "$c"; then ok "$c running"
        else fail "$c not running"
        fi
    done
    # Embedded agents: process check inside each PG host container.
    for c in pgbc-pg-a-primary pgbc-pg-b-primary pgbc-pg-b-standby; do
        if docker exec "$c" pgrep -f 'pgbelaycrew-agent run' >/dev/null 2>&1; then
            ok "agent embedded in $c"
        else
            fail "agent not running in $c"
        fi
    done
}

# Bash-3 friendly dispatch (no associative arrays).
run_scenario() {
    case "$1" in
        01) s01 ;;
        02) s02 ;;
        03) s03 ;;
        04) s04 ;;
        07) s07 ;;
        08) s08 ;;
        09) s09 ;;
        10) s10 ;;
        11) s11 ;;
        13) s13 ;;
        14) s14 ;;
        15) s15 ;;
        16) s16 ;;
        17) s17 ;;
        *)  red "unknown scenario: $1" ;;
    esac
}

if [ "${#SCENARIO_ARGS[@]}" -eq 0 ]; then
    SCENARIO_ARGS=(01 02 03 04 07 08 09 10 11 13 14 15 16 17)
fi
[ "$WRITE_MODE" -eq 1 ] && echo "*** WRITE MODE ON — backups + restore points will be created ***"
for k in "${SCENARIO_ARGS[@]}"; do
    run_scenario "$k"
done

echo
echo "summary: $PASS passed, $FAIL failed, $SKIP skipped"
[ "$FAIL" -eq 0 ]
