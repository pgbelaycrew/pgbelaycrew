#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Portable pre-remove: stop the service. Local state under /var/lib/pgbelaycrew
# is preserved until purge. No-op on non-systemd systems.

set -e
if command -v systemctl >/dev/null 2>&1; then
    systemctl stop pgbelaycrew-agent 2>/dev/null || true
    systemctl disable pgbelaycrew-agent 2>/dev/null || true
fi
