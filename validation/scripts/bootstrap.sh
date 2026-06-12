#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# One-shot prep for the validation harness:
#   * make sure docker is reachable
#   * copy .env.example to .env if absent
#
# The console mints its mTLS material from the internal CA on first
# unseal (see internal/auth/pki.LoadOrCreate), so no openssl bootstrap
# step is needed here.
#
# Safe to re-run.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

echo "==> checking docker"
if ! docker info >/dev/null 2>&1; then
    echo "docker engine is not reachable. Start Docker Desktop / dockerd and retry." >&2
    exit 1
fi

echo "==> .env"
if [[ ! -f .env ]]; then
    cp .env.example .env
    echo "    created .env from .env.example"
else
    echo "    .env already present, leaving it alone"
fi

echo "==> done. Next: docker compose up -d, then ./scripts/seal-init.sh"
echo "    (seal-init.sh runs the first-boot Init or post-restart Unseal"
echo "     against the running console — required before enroll/seed scripts)"
