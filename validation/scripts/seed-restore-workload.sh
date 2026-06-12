#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Add 5000 fresh rows to the existing workload tables on every managed PG.
# Designed to be re-run any number of times without conflict: each run
# stamps a unique "batch" prefix into the inserted data so the unique
# constraints on customers.email never collide.
#
# Tables touched (must already exist; created by the harness's first-init
# seeds at validation/docker/seeds/01-workload.sql):
#   customers (id PK, name, email UNIQUE, created_at)
#   orders    (id PK, customer_id FK, amount_cents, placed_at)
#
# Per run, on each cluster, this inserts:
#   * 5000 customers with name="seed-<batch>-<i>", email="seed-<batch>-<i>@ex.local"
#   * 5000 orders pointing at random rows in customers (existing or just-added)
#
# Usage:
#   ./scripts/seed-restore-workload.sh                  # both clusters
#   ./scripts/seed-restore-workload.sh cluster-a        # one cluster
#   PGBC_ROWS=10000 ./scripts/seed-restore-workload.sh  # different batch size
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

CLUSTERS=("$@")
if [ "${#CLUSTERS[@]}" -eq 0 ]; then
    CLUSTERS=(cluster-a cluster-b)
fi

# Number of rows to insert into each table per run.
ROWS="${PGBC_ROWS:-5000}"

# Batch tag — unique per run so re-running never collides on customers.email.
# Date-based with a random suffix; short enough to keep names readable.
BATCH="$(date -u +%Y%m%dT%H%M%S)-$RANDOM"

green() { printf '\033[32m%s\033[0m\n' "$*"; }
yellow() { printf '\033[33m%s\033[0m\n' "$*"; }

# psql_exec runs SQL against a cluster's primary `workload` DB.
# Container naming: pgbc-pg-<short>-primary where short = cluster minus "cluster-".
psql_exec() {
    local cluster="$1" sql="$2"
    docker exec -e PGPASSWORD=postgres "pgbc-pg-${cluster#cluster-}-primary" \
        psql -U postgres -h 127.0.0.1 -d workload -v ON_ERROR_STOP=1 -tAc "$sql"
}

seed_cluster() {
    local cluster="$1"
    yellow "==> $cluster: inserting $ROWS customers + $ROWS orders (batch=$BATCH)"

    psql_exec "$cluster" "
WITH new_customers AS (
    INSERT INTO customers (name, email)
    SELECT 'seed-${BATCH}-' || g,
           'seed-${BATCH}-' || g || '@ex.local'
      FROM generate_series(1, $ROWS) g
    RETURNING id
),
all_customers AS (
    SELECT id FROM new_customers
    UNION ALL
    SELECT id FROM customers WHERE email NOT LIKE 'seed-${BATCH}-%'
),
sampled AS (
    -- 5000 random customer ids (with replacement) so orders fan out
    -- across the existing population, not just the freshly inserted batch.
    SELECT id FROM all_customers ORDER BY random() LIMIT $ROWS
)
INSERT INTO orders (customer_id, amount_cents, placed_at)
SELECT s.id,
       100 + ((row_number() OVER ()) * 31 % 19999)::int,
       now() - (random() * interval '14 days')
  FROM sampled s
" >/dev/null

    # Refresh planner stats so dashboard / restore-point pre-state picks
    # up the new rows without waiting for autovacuum.
    psql_exec "$cluster" "ANALYZE customers, orders" >/dev/null

    green "==> $cluster: done"
    psql_exec "$cluster" "
SELECT 'customers', COUNT(*) FROM customers
UNION ALL SELECT 'orders', COUNT(*) FROM orders
"
}

echo "==> seeding clusters: ${CLUSTERS[*]}"
echo "==> rows per table per run: $ROWS"
for c in "${CLUSTERS[@]}"; do
    seed_cluster "$c"
done
green "==> all clusters seeded"
