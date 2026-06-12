#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Drives the master-key seal flow against the validation console.
# Idempotent: detects the current state and runs the right action.
#
#   uninitialized → POST /api/v1/seal/init   (one-time, first boot)
#   sealed        → POST /api/v1/seal/unseal (after every restart)
#   unsealed      → no-op (already ready)
#
# Both endpoints require an authenticated admin session, so we drive
# the same OIDC login flow the rest of the harness uses (admin@…).
#
# The single password is read from $PGBC_SEAL_PASSWORD (default in
# .env.example: validation-dev-unseal-password). Resetting the
# validation env (./scripts/reset.sh) wipes the master_keys table, at
# which point this script will Init again with the same password —
# the password is stable across resets so subsequent runs find the
# system Sealed and unseal it.
#
# Usage:
#   ./scripts/seal-init.sh
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$HERE"

: "${CONSOLE:=http://localhost}"
: "${PGBC_SEAL_PASSWORD:=validation-dev-unseal-password}"

COOKIE_JAR="$(mktemp)"
trap 'rm -f "$COOKIE_JAR"' EXIT

# shellcheck source=lib/login.sh
. "$HERE/scripts/lib/login.sh"

wait_console_healthy() {
    for _ in $(seq 1 60); do
        if curl -sf "$CONSOLE/api/v1/healthz" >/dev/null; then return 0; fi
        sleep 1
    done
    echo "console not healthy at $CONSOLE after 60s" >&2
    return 1
}

current_state() {
    curl -sf "$CONSOLE/api/v1/seal/status" | jq -r '.state // "unknown"'
}

echo "==> waiting for console at $CONSOLE"
wait_console_healthy

state="$(current_state)"
echo "==> seal state: $state"

case "$state" in
    unsealed)
        echo "    already unsealed; nothing to do."
        exit 0
        ;;
    uninitialized|sealed)
        ;;
    *)
        echo "unexpected seal state: $state" >&2
        exit 1
        ;;
esac

echo "==> logging in via Dex (init/unseal require an authenticated admin)"
pgbc_login

if [ "$state" = "uninitialized" ]; then
    echo "==> initialising master key (one-time)"
    pgbc_api_post /api/v1/seal/init \
        "{\"password\":\"$PGBC_SEAL_PASSWORD\"}" >/dev/null
    echo "    init OK; system is now unsealed in memory"
else
    echo "==> unsealing master key"
    pgbc_api_post /api/v1/seal/unseal \
        "{\"password\":\"$PGBC_SEAL_PASSWORD\"}" >/dev/null
    echo "    unseal OK"
fi

# Confirm. The OnUnseal hook in main.go loads the CA and starts the
# agent gRPC plane in the same process — no console restart needed.
state="$(current_state)"
if [ "$state" != "unsealed" ]; then
    echo "post-action seal state is '$state' (expected 'unsealed')" >&2
    exit 1
fi
echo "==> done. seal state=unsealed"
