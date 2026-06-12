#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Entrypoint for the destructive-runner container (compose profile
# `destructive`). Executed by smoke.sh scenario 11 only.
#
# Refuses to do anything unless PGBC_VALIDATE_DESTRUCTIVE=1 is set in the env.
set -eu

if [ "${PGBC_VALIDATE_DESTRUCTIVE:-0}" != "1" ]; then
    echo "destructive-runner: refusing to run without PGBC_VALIDATE_DESTRUCTIVE=1" >&2
    exit 64
fi

echo "destructive-runner: would now drive scenario 11 (emergency restore)."
echo "Implementation lives in scenarios/11-restore-emergency.md — wire the"
echo "actual REST calls here once that scenario is fully spec'd."
exit 0
