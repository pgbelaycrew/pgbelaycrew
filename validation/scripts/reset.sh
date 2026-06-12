#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Tear the harness down so the next bootstrap is clean.
#
# By default the operator-authored .env is preserved (MinIO creds, OIDC
# settings, PGBC_SEAL_PASSWORD). Pass --all to also remove .env — the
# next bootstrap.sh will recreate it from .env.example.
#
# The internal CA is wiped together with the console-pg volume by
# `docker compose down -v` (it lives in the pki_ca table), so no
# separate PKI cleanup step is required.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

PURGE_ENV=0
for a in "$@"; do
    case "$a" in
        --all|--purge) PURGE_ENV=1 ;;
        --help|-h)
            sed -n '2,12p' "$0" >&2
            exit 0
            ;;
        *) echo "unknown flag: $a" >&2; exit 2 ;;
    esac
done

echo "==> docker compose down -v (default + destructive overlay)"
docker compose \
    -f docker-compose.yml \
    -f docker-compose.destructive.yml \
    --profile destructive \
    down -v --remove-orphans || true

# Drop any stale on-disk artifacts from the legacy openssl bootstrap.
# Harmless if absent — the directory has been gitignored historically.
if [ -d pki ]; then
    rm -rf pki
fi

if [ "$PURGE_ENV" -eq 1 ] && [ -f .env ]; then
    echo "==> removing .env (--all)"
    rm -f .env
fi

echo "==> done. Re-run ./scripts/bootstrap.sh && docker compose up -d to start fresh."
