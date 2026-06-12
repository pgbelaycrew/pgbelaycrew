#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Mint enrollment tokens via the console API and enroll each agent.
#
# Authentication: drives the real OIDC handshake against Dex with the
# static-password DB seeded in `config/dex/config.yaml` (shared lib/login.sh).
#
# Per agent:
#   1. POST /api/v1/clusters with the required schema fields (idempotent;
#      re-uses an existing cluster of the same name).
#   2. POST /api/v1/clusters/{id}/enroll-token  →  one-shot token.
#   3. docker exec into the agent and run `pgbelaycrew-agent enroll`.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

COOKIE_JAR="$(mktemp)"
trap 'rm -f "$COOKIE_JAR"' EXIT

# shellcheck source=lib/login.sh
. "$HERE/scripts/lib/login.sh"

echo "==> waiting for console at $CONSOLE"
for _ in $(seq 1 60); do
    if curl -sf "$CONSOLE/api/v1/healthz" >/dev/null; then break; fi
    sleep 1
done

echo "==> logging in via Dex as $DEX_USER"
pgbc_login
me="$(pgbc_api_get /api/v1/auth/me)"
echo "    logged in: $me"

mint_token_for() {
    local name="$1"
    local cluster_id
    cluster_id="$(pgbc_api_get /api/v1/clusters \
        | jq -r --arg n "$name" '.data[]? | select(.name==$n) | .id' || true)"
    if [ -z "${cluster_id:-}" ] || [ "$cluster_id" = "null" ]; then
        cluster_id="$(pgbc_api_post /api/v1/clusters "$(cat <<EOF
{
  "name": "$name",
  "description": "validation harness",
  "criticality": "medium",
  "rtoTargetSeconds": 3600,
  "rpoTargetSeconds": 300
}
EOF
)" | jq -r '.id')"
        echo "    created cluster $name ($cluster_id)" >&2
    else
        echo "    cluster $name already exists ($cluster_id)" >&2
    fi
    # Prefer the self-describing compound token: it bundles the URL and
    # CA fingerprint so the enroll command needs nothing else. Fall back
    # to the legacy raw secret only if the backend hasn't been
    # configured with PGBC_AGENT_ENROLL_URL (older builds, etc.).
    pgbc_api_post "/api/v1/clusters/$cluster_id/enroll-token" \
        | jq -r '.compoundToken // .token'
}

enrol_agent() {
    local container="$1" cluster="$2"
    echo "==> minting token for $cluster"
    local token
    token="$(mint_token_for "$cluster")"
    echo "==> enrolling $container against $cluster"
    # Run enroll as postgres so the cert files land owned by the user
    # that the long-lived agent runs as (the embedded image's
    # supervisor execs the agent under gosu postgres). Without this
    # the agent hits permission denied loading agent.crt at boot.
    docker exec -u postgres "$container" \
        pgbelaycrew-agent enroll \
            --token "$token" \
            --force
}

enrol_agent pgbc-pg-a-primary cluster-a
enrol_agent pgbc-pg-b-primary cluster-b
enrol_agent pgbc-pg-b-standby cluster-b

echo "==> done. The supervisor in each PG container is waiting for the cert"
echo "    to land and will hand off to the agent automatically — no restart"
echo "    needed. Watch the handoff with:"
echo "    docker compose logs -f pg-a-primary pg-b-primary pg-b-standby"
