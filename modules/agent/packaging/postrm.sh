#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Portable post-remove. Cleans the auto-generated systemd drop-in only on
# a full purge / uninstall — never on upgrade.
#
# nfpm renames this script per-format:
#   deb       → postrm   ($1 = "purge" on full purge, "remove" on remove,
#                         "upgrade" on upgrade)
#   rpm       → postuninstall ($1 = 0 on uninstall, $1 >= 1 on upgrade)
#   apk       → post-deinstall (no upgrade signal)
#   archlinux → post_remove (only runs on uninstall)
#
# So we treat: deb "purge"/"remove" as uninstall, rpm $1=0 as uninstall,
# and apk/arch always as uninstall.

set -e

DROPIN_DIR=/etc/systemd/system/pgbelaycrew-agent.service.d
DROPIN_FILE="${DROPIN_DIR}/10-service-user.conf"

is_uninstall=0
case "${1:-}" in
    purge|remove|"") is_uninstall=1 ;;
    0)               is_uninstall=1 ;;
    upgrade|1|2)     is_uninstall=0 ;;
    *)               is_uninstall=1 ;;
esac

if [ "$is_uninstall" -eq 0 ]; then
    exit 0
fi

rm -f "$DROPIN_FILE"
# Remove the drop-in dir only if it's empty (operator may have added their
# own 20-*.conf overrides we shouldn't touch).
rmdir "$DROPIN_DIR" 2>/dev/null || true

if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload || true
fi
