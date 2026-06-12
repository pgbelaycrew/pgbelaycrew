#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Rebuild + apply local code changes without nuking the harness.
#
# What it does:
#   1. Rebuilds the images that bake in modules/backend (console) and
#      modules/agent (the merged managed-pg-with-agent image used by
#      every pg-* service).
#   2. Force-recreates the services whose binaries we just rebuilt so
#      they pick up the new image. The console applies any pending
#      migrations in-process at startup (goose + River, serialized by a
#      PG advisory lock), so there is no separate migrate step.
#
# What it deliberately does NOT touch:
#   * console-pg data — migrations are additive; existing rows are
#     preserved across redeploys.
#   * agent-*-state named volumes — agent certs, machine-id and the
#     local agent_state.db survive, so you do not need to re-run
#     enroll-agents.sh after a redeploy.
#   * MinIO buckets, PKI, dex state.
#
# Re-run this script any time you change code under modules/backend
# or modules/agent. For schema-breaking changes (rare) use reset.sh
# instead and start from scratch.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

echo "==> rebuild images"
# managed-pg-with-agent is shared by every pg-* service via the
# x-managed-pg-build YAML anchor; building one rebuilds all of them
# from the same image, but Compose still wants each service named to
# pick up the new tag without restarting the others.
docker compose build \
    console \
    pg-a-primary pg-b-primary pg-b-standby

echo "==> recreate services with new binaries"
# --no-deps avoids cascading recreations of console-pg/minio/dex
# (they kept their state and we don't want to bounce them).
# pg-* services restart in place; the postgres data lives on its own
# volume so the running cluster is reattached on boot.
# The console applies any pending migrations in-process on boot (a no-op
# when nothing is pending — safe on every redeploy).
docker compose up -d --no-deps --force-recreate \
    console \
    pg-a-primary pg-b-primary pg-b-standby

echo "==> bounce haproxy so it re-resolves backend IPs"
# When console is force-recreated, docker assigns it a new IP. The
# haproxy.cfg uses `resolvers docker` so re-resolution is automatic on
# the next health-check cycle, but hold timeouts and active-connection
# pinning can leave the old (dead) IP in service for tens of seconds —
# during which /api/* returns 503 and the UI looks "broken". A restart
# is instant, idempotent, and sidesteps the wait.
docker compose restart haproxy >/dev/null

echo "==> done. New code is live."
echo "    UI + API: http://localhost   (haproxy)"
echo "    Console:  http://localhost:8080   (direct, bypassing haproxy)"
echo "    Tail logs: docker compose logs -f console"
