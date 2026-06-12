#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Seed the validation environment with the data smoke + UI flows expect.
#
# What this script does (idempotent):
#   1. Logs in via OIDC (admin@pgbelaycrew.local).
#   2. For each managed cluster (cluster-a, cluster-b), creates an S3-typed
#      storage backend pointing at MinIO with the matching bucket — or
#      reuses one with the same name if it already exists. Triggers a
#      probe and reports the result.
#   3. Inserts extra workload rows into the `workload` database on each
#      managed-pg primary so backup/restore scenarios have visible data
#      drift to inspect.
#
# Pre-requisites:
#   * `docker compose up -d` is running.
#   * `./scripts/enroll-agents.sh` has already run (clusters must exist).
#
# Usage:
#   ./scripts/seed-data.sh
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

COOKIE_JAR="$(mktemp)"
trap 'rm -f "$COOKIE_JAR"' EXIT

# shellcheck source=lib/login.sh
. "$HERE/scripts/lib/login.sh"

MINIO_ROOT_USER="${MINIO_ROOT_USER:-pgbcadmin}"
MINIO_ROOT_PASSWORD="${MINIO_ROOT_PASSWORD:-pgbcadmin12345}"

echo "==> waiting for console at $CONSOLE"
for _ in $(seq 1 60); do
    if curl -sf "$CONSOLE/api/v1/healthz" >/dev/null; then break; fi
    sleep 1
done

echo "==> logging in via Dex as $DEX_USER"
pgbc_login
echo "    logged in: $(pgbc_api_get /api/v1/auth/me)"

# ---------------------------------------------------------------------------
# 1. Storage backends
# ---------------------------------------------------------------------------

ensure_storage_backend() {
    # Status messages go to stderr so they stay visible on the terminal;
    # the function's stdout is captured by the caller and must contain
    # only the backend id.
    local name="$1" bucket="$2"
    local existing
    existing="$(pgbc_api_get /api/v1/storage-backends \
        | jq -r --arg n "$name" '.data[]? | select(.name==$n) | .id' || true)"
    if [ -n "${existing:-}" ] && [ "$existing" != "null" ]; then
        echo "    storage backend '$name' already exists ($existing)" >&2
        printf '%s\n' "$existing"
        return 0
    fi
    local body
    body=$(cat <<EOF
{
  "name": "$name",
  "type": "s3",
  "provider": "minio",
  "endpoint": "http://minio:9000",
  "region": "us-east-1",
  "bucket": "$bucket",
  "accessKey": "$MINIO_ROOT_USER",
  "secretKey": "$MINIO_ROOT_PASSWORD"
}
EOF
)
    local response id
    response="$(pgbc_api_post /api/v1/storage-backends "$body")" || {
        echo "    FAILED to create storage backend '$name' — POST returned non-2xx" >&2
        printf '\n'
        return 1
    }
    id="$(printf '%s' "$response" | jq -r '.id // empty')"
    if [ -z "$id" ]; then
        echo "    FAILED to create storage backend '$name' — response had no id" >&2
        echo "    response: $response" >&2
        printf '\n'
        return 1
    fi
    echo "    created storage backend '$name' ($id) → s3://$bucket" >&2
    printf '%s\n' "$id"
}

probe_storage() {
    local id="$1"
    local status
    status="$(pgbc_api_post "/api/v1/storage-backends/$id/probe" \
        | jq -r '.status // .lastProbeStatus // "?"')"
    echo "    probe $id → $status"
}

echo "==> seeding storage backends"
SB_A="$(ensure_storage_backend pgbc-cluster-a pgbc-backups-cluster-a)"
SB_B="$(ensure_storage_backend pgbc-cluster-b pgbc-backups-cluster-b)"

if [ -n "$SB_A" ] && [ "$SB_A" != "null" ]; then probe_storage "$SB_A"; fi
if [ -n "$SB_B" ] && [ "$SB_B" != "null" ]; then probe_storage "$SB_B"; fi

# ---------------------------------------------------------------------------
# 1.b Attach each backend to its cluster (UI has no flow for this yet, and
#     `Apply profile` requires the cluster to already have a backend).
# ---------------------------------------------------------------------------

attach_backend() {
    local cluster_name="$1" backend_id="$2"
    if [ -z "${backend_id:-}" ] || [ "$backend_id" = "null" ]; then return 0; fi
    local cluster_id
    cluster_id="$(pgbc_api_get /api/v1/clusters \
        | jq -r --arg n "$cluster_name" '.data[]? | select(.name==$n) | .id')"
    if [ -z "${cluster_id:-}" ] || [ "$cluster_id" = "null" ]; then
        echo "    cluster '$cluster_name' not found — skipping backend attach"
        return 0
    fi
    # No PATCH path for storageBackendId today; bind via the SQL row directly.
    docker exec pgbc-console-pg psql -U pgbc -d pgbelaycrew -c \
        "UPDATE clusters SET storage_backend_id = '$backend_id' WHERE id = '$cluster_id'" >/dev/null
    echo "    attached backend $backend_id → cluster $cluster_name"
}

attach_backend cluster-a "$SB_A"
attach_backend cluster-b "$SB_B"

# ---------------------------------------------------------------------------
# 2. Workload data
# ---------------------------------------------------------------------------

seed_workload() {
    local container="$1"
    echo "==> seeding workload on $container"
    docker exec -u postgres "$container" psql -d workload -v ON_ERROR_STOP=1 <<'SQL'
-- Add a scratch table that scenarios can use for restore-point diffs.
CREATE TABLE IF NOT EXISTS audit_demo (
    id   SERIAL PRIMARY KEY,
    note TEXT NOT NULL,
    at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO audit_demo (note) VALUES
    ('seed: stack ready'),
    ('seed: storage backend declared'),
    ('seed: ready for backup/restore demos');

-- Some extra orders so backups capture more than the initial 4 rows.
INSERT INTO orders (customer_id, amount_cents)
SELECT (1 + floor(random()*3))::int, (100 + floor(random()*50000))::int
FROM generate_series(1, 50);

SELECT 'customers ' || count(*) AS report FROM customers
UNION ALL SELECT 'orders ' || count(*) FROM orders
UNION ALL SELECT 'audit_demo ' || count(*) FROM audit_demo;
SQL
}

seed_workload pgbc-pg-a-primary
seed_workload pgbc-pg-b-primary
# Standby is read-only — replication mirrors the primary's writes.

echo
echo "==> done."
echo "Useful next:"
echo "  - UI: http://localhost  (admin@pgbelaycrew.local / admin)"
echo "  - smoke: ./scripts/smoke.sh"
