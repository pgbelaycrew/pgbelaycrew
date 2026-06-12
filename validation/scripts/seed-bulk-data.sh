#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Grow a managed cluster's `workload` database to a target size by inserting
# incompressible random payloads into a dedicated filler table.
#
# Default target is 5 GiB on cluster-a. Useful for exercising backup/restore
# durations, storage-backend throughput, and dashboard size reporting against
# something more representative than the demo seed (a few KiB).
#
# What it does (idempotent — safe to re-run; resumes from current size):
#   1. CREATE EXTENSION pgcrypto + bulk_filler table (if missing).
#   2. Forces STORAGE EXTERNAL on the payload column so TOAST does not
#      compress it away — we want bytes on disk, not a clever encoding.
#   3. Loops INSERT batches of `BATCH_ROWS` rows of `PAYLOAD_BYTES` random
#      bytes each until pg_database_size('workload') >= target.
#   4. ANALYZEs the table at the end.
#
# Pre-requisites:
#   * `docker compose up -d` is running.
#   * `./scripts/enroll-agents.sh` has already created cluster-a (only the
#     postgres container is strictly needed, but you almost certainly want
#     the rest of the stack up too).
#
# Usage:
#   ./scripts/seed-bulk-data.sh                          # cluster-a, 5 GiB
#   ./scripts/seed-bulk-data.sh cluster-b                # different cluster
#   PGBC_TARGET=10GB ./scripts/seed-bulk-data.sh         # bigger target
#   PGBC_TARGET=512MB ./scripts/seed-bulk-data.sh        # smaller, for tests
#   PGBC_BATCH_ROWS=10000 PGBC_PAYLOAD_BYTES=4096 ./scripts/seed-bulk-data.sh
#
# Env vars:
#   PGBC_TARGET         target DB size; suffixes KB/MB/GB (powers of 1024).
#                       Default: 5GB.
#   PGBC_BATCH_ROWS     rows per INSERT batch. Default: 50000.
#   PGBC_PAYLOAD_BYTES  payload size per row. Default: 8192.
#   PGBC_DB             target database. Default: workload.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

CLUSTER="${1:-cluster-a}"
TARGET="${PGBC_TARGET:-5GB}"
BATCH_ROWS="${PGBC_BATCH_ROWS:-50000}"
PAYLOAD_BYTES="${PGBC_PAYLOAD_BYTES:-8192}"
DB="${PGBC_DB:-workload}"

# pgcrypto's gen_random_bytes() is capped at 1024 bytes per call; we build
# the payload by concatenating CHUNKS × 1 KiB random blobs per row.
CHUNK_BYTES=1024
if (( PAYLOAD_BYTES % CHUNK_BYTES != 0 )); then
    PAYLOAD_BYTES=$(( (PAYLOAD_BYTES / CHUNK_BYTES) * CHUNK_BYTES ))
fi
if (( PAYLOAD_BYTES < CHUNK_BYTES )); then
    PAYLOAD_BYTES=$CHUNK_BYTES
fi
CHUNKS_PER_ROW=$(( PAYLOAD_BYTES / CHUNK_BYTES ))

CONTAINER="pgbc-pg-${CLUSTER#cluster-}-primary"

green()  { printf '\033[32m%s\033[0m\n' "$*"; }
yellow() { printf '\033[33m%s\033[0m\n' "$*"; }
red()    { printf '\033[31m%s\033[0m\n' "$*" >&2; }

# Parse human-readable size to bytes (powers of 1024).
to_bytes() {
    local s
    s="$(printf '%s' "$1" | tr '[:lower:]' '[:upper:]')"
    case "$s" in
        *KB) echo $(( ${s%KB} * 1024 ));;
        *MB) echo $(( ${s%MB} * 1024 * 1024 ));;
        *GB) echo $(( ${s%GB} * 1024 * 1024 * 1024 ));;
        *TB) echo $(( ${s%TB} * 1024 * 1024 * 1024 * 1024 ));;
        *B)  echo $(( ${s%B} ));;
        *)   echo "$s";;  # assume raw bytes
    esac
}

TARGET_BYTES="$(to_bytes "$TARGET")"

psql_exec() {
    local sql="$1"
    docker exec -e PGPASSWORD=postgres "$CONTAINER" \
        psql -U postgres -h 127.0.0.1 -d "$DB" -v ON_ERROR_STOP=1 -tAc "$sql"
}

if ! docker ps --format '{{.Names}}' | grep -qx "$CONTAINER"; then
    red "container '$CONTAINER' is not running — is the stack up?"
    exit 1
fi

yellow "==> $CLUSTER ($CONTAINER) → growing '$DB' to $TARGET ($TARGET_BYTES bytes)"
yellow "    batch=$BATCH_ROWS rows × $PAYLOAD_BYTES bytes payload"

psql_exec "
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE IF NOT EXISTS bulk_filler (
    id         BIGSERIAL PRIMARY KEY,
    payload    BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE bulk_filler ALTER COLUMN payload SET STORAGE EXTERNAL;
" >/dev/null

current_size() {
    psql_exec "SELECT pg_database_size('$DB')"
}

human() {
    psql_exec "SELECT pg_size_pretty(pg_database_size('$DB'))"
}

start_bytes="$(current_size)"
yellow "==> starting size: $(human) ($start_bytes bytes)"

if [ "$start_bytes" -ge "$TARGET_BYTES" ]; then
    green "==> already at or above target — nothing to do"
    exit 0
fi

batch_n=0
while :; do
    size="$(current_size)"
    if [ "$size" -ge "$TARGET_BYTES" ]; then break; fi
    batch_n=$((batch_n + 1))
    printf '    batch %d: db=%s — inserting %d rows...\n' \
        "$batch_n" "$(human)" "$BATCH_ROWS"
    psql_exec "
INSERT INTO bulk_filler (payload)
SELECT string_agg(gen_random_bytes($CHUNK_BYTES), ''::bytea)
  FROM generate_series(1, $BATCH_ROWS) AS r(i),
       generate_series(1, $CHUNKS_PER_ROW) AS c(j)
 GROUP BY r.i
" >/dev/null
done

psql_exec "ANALYZE bulk_filler" >/dev/null

green "==> done. final size: $(human)"
psql_exec "
SELECT 'bulk_filler rows', COUNT(*)::text FROM bulk_filler
UNION ALL SELECT 'bulk_filler size', pg_size_pretty(pg_total_relation_size('bulk_filler'))
UNION ALL SELECT 'database size',    pg_size_pretty(pg_database_size('$DB'))
"
