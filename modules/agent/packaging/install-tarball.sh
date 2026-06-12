#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Generic-tarball installer. Bundled at the root of the .tar.gz alongside
# the binary, systemd unit, and packaged helpers. Run once as root after
# extracting:
#
#     tar xzf pgbelaycrew-agent_<ver>_linux_<arch>.tar.gz
#     cd pgbelaycrew-agent_<ver>_linux_<arch>
#     sudo ./install.sh
#
# Mirrors the .deb/.rpm/.apk/.archlinux post-install behavior: detects the
# `postgres` OS user, creates the legacy `pgbelaycrew` user as a fallback,
# stages files into FHS locations, and writes the systemd drop-in.
#
# Honors PREFIX (default /), useful for staged installs:
#     sudo PREFIX=/opt/staging ./install.sh

set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PREFIX="${PREFIX:-}"

if [ "$(id -u)" -ne 0 ]; then
    echo "error: install.sh must run as root (use sudo)" >&2
    exit 1
fi

# --- file staging ------------------------------------------------------------
install -d -m 0755 "${PREFIX}/usr/bin"
install -m 0755 "${SCRIPT_DIR}/pgbelaycrew-agent" "${PREFIX}/usr/bin/pgbelaycrew-agent"
if [ -f "${SCRIPT_DIR}/wal-g" ]; then
    install -d -m 0755 "${PREFIX}/usr/local/bin"
    install -m 0755 "${SCRIPT_DIR}/wal-g" "${PREFIX}/usr/local/bin/wal-g"
fi

install -d -m 0755 "${PREFIX}/lib/systemd/system"
install -m 0644 "${SCRIPT_DIR}/systemd/pgbelaycrew-agent.service" \
    "${PREFIX}/lib/systemd/system/pgbelaycrew-agent.service"

install -d -m 0755 "${PREFIX}/usr/share/pgbelaycrew"
install -m 0644 "${SCRIPT_DIR}/packaging/sql/observer-role.sql" \
    "${PREFIX}/usr/share/pgbelaycrew/observer-role.sql"
install -m 0644 "${SCRIPT_DIR}/packaging/sql/restore-point-wrapper.sql" \
    "${PREFIX}/usr/share/pgbelaycrew/restore-point-wrapper.sql"
install -m 0644 "${SCRIPT_DIR}/packaging/agent.toml.example" \
    "${PREFIX}/usr/share/pgbelaycrew/agent.toml.example"

# --- defer to packaged postinst for user/group/dirs/drop-in ------------------
# The bundled packaging/postinst.sh contains the canonical service-user
# detection + systemd drop-in logic. Reuse it so the tarball install
# matches .deb/.rpm/.apk/.archlinux behavior exactly. PREFIX is not
# threaded through (staged installs don't make sense for /etc and
# /var/lib paths the agent runtime needs).
if [ -n "$PREFIX" ]; then
    echo "==> PREFIX set; skipping post-install (user/group/dirs/drop-in)." >&2
    echo "    Run packaging/postinst.sh on the target host once files are in place." >&2
    exit 0
fi

exec /bin/sh "${SCRIPT_DIR}/packaging/postinst.sh"
