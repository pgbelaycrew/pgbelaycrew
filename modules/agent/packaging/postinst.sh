#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Portable post-install for pgbelaycrew-agent. Runs on Debian/Ubuntu (deb),
# RHEL/Fedora/SUSE (rpm), Alpine (apk), and Arch (pkg.tar.zst) — i.e. on any
# distro the .deb/.rpm/.apk/.archlinux nfpm builds target.
#
# Service user policy:
#   - If the host already has a `postgres` OS user (PostgreSQL is installed),
#     the agent runs as postgres. pg_ctl, wal-g restores, and PGDATA writes
#     work natively without sudo shims.
#   - Otherwise, a dedicated `pgbelaycrew` system user is created and added
#     to the `postgres` group as a fallback.
#   - The choice is persisted in /etc/default/pgbelaycrew-agent and honored
#     on subsequent upgrades, so installing PG after the agent does not
#     silently flip the service user.
#
# When the service user is postgres, this script writes a systemd drop-in
# at /etc/systemd/system/pgbelaycrew-agent.service.d/10-service-user.conf
# overriding User=/Group= for the shipped unit.

set -e

LEGACY_USER=pgbelaycrew
POSTGRES_USER=postgres
DEFAULTS_FILE=/etc/default/pgbelaycrew-agent
DROPIN_DIR=/etc/systemd/system/pgbelaycrew-agent.service.d
DROPIN_FILE="${DROPIN_DIR}/10-service-user.conf"

# --- service-user resolution -------------------------------------------------
#
# Persistence rule: if the operator (or a previous postinst) already pinned
# PGBC_SERVICE_USER in /etc/default/pgbelaycrew-agent, honor it. This keeps
# upgrades stable when PG is installed *after* the agent.
read_persisted_user() {
    [ -f "$DEFAULTS_FILE" ] || return 0
    sed -n 's/^[[:space:]]*PGBC_SERVICE_USER[[:space:]]*=[[:space:]]*//p' "$DEFAULTS_FILE" \
        | head -n1 \
        | sed -e 's/^"//' -e 's/"$//' -e "s/^'//" -e "s/'$//"
}

SERVICE_USER="$(read_persisted_user)"
if [ -n "$SERVICE_USER" ] && ! getent passwd "$SERVICE_USER" >/dev/null 2>&1; then
    # Persisted choice points to a user that no longer exists — discard it.
    SERVICE_USER=""
fi
if [ -z "$SERVICE_USER" ]; then
    if getent passwd "$POSTGRES_USER" >/dev/null 2>&1; then
        SERVICE_USER="$POSTGRES_USER"
    else
        SERVICE_USER="$LEGACY_USER"
    fi
fi

# Group: postgres if running as postgres; otherwise pgbelaycrew (with postgres
# as a secondary group so the agent can read PGDATA).
if [ "$SERVICE_USER" = "$POSTGRES_USER" ]; then
    SERVICE_GROUP="$POSTGRES_USER"
else
    SERVICE_GROUP="$LEGACY_USER"
fi

# --- user creation (only when running as the legacy fallback) ---------------
create_legacy_user() {
    if getent passwd "$LEGACY_USER" >/dev/null 2>&1; then
        return 0
    fi

    if command -v useradd >/dev/null 2>&1 && command -v groupadd >/dev/null 2>&1; then
        # shadow-utils: RHEL/Fedora/CentOS/SUSE/Arch
        getent group "$LEGACY_USER" >/dev/null 2>&1 || groupadd --system "$LEGACY_USER"
        useradd --system --no-create-home --gid "$LEGACY_USER" --shell /sbin/nologin "$LEGACY_USER"
    elif command -v adduser >/dev/null 2>&1 && adduser --help 2>&1 | grep -q -- '--system'; then
        # Debian/Ubuntu adduser
        getent group "$LEGACY_USER" >/dev/null 2>&1 || addgroup --system "$LEGACY_USER"
        adduser --system --no-create-home --ingroup "$LEGACY_USER" --shell /usr/sbin/nologin "$LEGACY_USER"
    elif command -v adduser >/dev/null 2>&1; then
        # BusyBox adduser (Alpine)
        getent group "$LEGACY_USER" >/dev/null 2>&1 || addgroup -S "$LEGACY_USER"
        adduser -S -D -H -s /sbin/nologin -G "$LEGACY_USER" "$LEGACY_USER"
    else
        echo "warning: no useradd/adduser found - skipping user creation" >&2
    fi
}

add_legacy_to_postgres_group() {
    if ! getent group "$POSTGRES_USER" >/dev/null 2>&1; then
        return 0
    fi
    if command -v gpasswd >/dev/null 2>&1; then
        gpasswd -a "$LEGACY_USER" "$POSTGRES_USER" >/dev/null 2>&1 || true
    elif command -v usermod >/dev/null 2>&1; then
        usermod -a -G "$POSTGRES_USER" "$LEGACY_USER" 2>/dev/null || true
    elif command -v adduser >/dev/null 2>&1; then
        adduser "$LEGACY_USER" "$POSTGRES_USER" 2>/dev/null || true
    fi
}

if [ "$SERVICE_USER" = "$LEGACY_USER" ]; then
    create_legacy_user
    add_legacy_to_postgres_group
fi

# --- directories -------------------------------------------------------------
for d in /etc/pgbelaycrew /var/lib/pgbelaycrew /var/log/pgbelaycrew /var/lib/pgbelaycrew/walg /var/lib/pgbelaycrew/sandbox /var/lib/pgbelaycrew/tmp; do
    install -d -o "$SERVICE_USER" -g "$SERVICE_GROUP" -m 0750 "$d"
done

if [ ! -f /etc/pgbelaycrew/agent.toml ] && [ -f /usr/share/pgbelaycrew/agent.toml.example ]; then
    cp /usr/share/pgbelaycrew/agent.toml.example /etc/pgbelaycrew/agent.toml
    chown "$SERVICE_USER":"$SERVICE_GROUP" /etc/pgbelaycrew/agent.toml
    chmod 0640 /etc/pgbelaycrew/agent.toml
fi

# --- persist the choice ------------------------------------------------------
# Operator may already have edited /etc/default/pgbelaycrew-agent (the unit
# loads it via EnvironmentFile=). Rewrite the PGBC_SERVICE_USER line in place
# instead of clobbering the file.
persist_service_user() {
    install -d -m 0755 "$(dirname "$DEFAULTS_FILE")"
    if [ ! -f "$DEFAULTS_FILE" ]; then
        : > "$DEFAULTS_FILE"
        chmod 0644 "$DEFAULTS_FILE"
    fi
    if grep -q '^[[:space:]]*PGBC_SERVICE_USER[[:space:]]*=' "$DEFAULTS_FILE"; then
        tmp="$(mktemp "${DEFAULTS_FILE}.XXXXXX")"
        sed "s|^[[:space:]]*PGBC_SERVICE_USER[[:space:]]*=.*|PGBC_SERVICE_USER=${SERVICE_USER}|" \
            "$DEFAULTS_FILE" > "$tmp"
        mv "$tmp" "$DEFAULTS_FILE"
        chmod 0644 "$DEFAULTS_FILE"
    else
        printf '\n# Service runtime user resolved by post-install.\nPGBC_SERVICE_USER=%s\n' \
            "$SERVICE_USER" >> "$DEFAULTS_FILE"
    fi
}

persist_service_user

# --- systemd drop-in ---------------------------------------------------------
# Only when the runtime user differs from what the shipped unit declares
# (User=pgbelaycrew, Group=postgres). Otherwise leave the drop-in absent so
# operator-supplied overrides under 20-*.conf aren't shadowed.
if [ "$SERVICE_USER" != "$LEGACY_USER" ]; then
    install -d -m 0755 "$DROPIN_DIR"
    cat > "$DROPIN_FILE" <<EOF
# Auto-generated by pgbelaycrew-agent post-install. Do not edit by hand —
# this file is rewritten on every install/upgrade. Put operator overrides
# in ${DROPIN_DIR}/20-local.conf instead.
[Service]
User=${SERVICE_USER}
Group=${SERVICE_GROUP}
EOF
    chmod 0644 "$DROPIN_FILE"
else
    # Running as the legacy user — drop any stale auto-drop-in from a prior
    # install on a host where postgres has since been removed.
    rm -f "$DROPIN_FILE"
fi

# --- legacy AppArmor profile removal -----------------------------------------
# Packages up to 26.05 shipped /etc/apparmor.d/pgbelaycrew-agent. The profile
# is no longer distributed: its path-based mediation broke the agent in
# production (fcntl locks on the SQLite store, flock on the PID file, socket
# connect() inside the systemd mount namespace) while denials stayed
# invisible on hosts without auditd. dpkg leaves the obsolete conffile on
# disk, so unload it from the kernel and remove it explicitly. Best-effort:
# a failure here must not abort the upgrade.
LEGACY_APPARMOR_PROFILE=/etc/apparmor.d/pgbelaycrew-agent
if [ -f "$LEGACY_APPARMOR_PROFILE" ]; then
    if command -v apparmor_parser >/dev/null 2>&1; then
        apparmor_parser -R "$LEGACY_APPARMOR_PROFILE" 2>/dev/null || true
    fi
    rm -f "$LEGACY_APPARMOR_PROFILE"
    echo "note: removed legacy AppArmor profile ${LEGACY_APPARMOR_PROFILE} (no longer shipped)"
fi

# Reload systemd, but do NOT auto-start the service: the operator must
# enroll first. Skip silently on non-systemd systems (Alpine/OpenRC).
if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload || true
fi

cat <<EOF

pgBelayCrew agent installed.
Service user: ${SERVICE_USER} (group: ${SERVICE_GROUP})

Next steps:
  1. Edit /etc/pgbelaycrew/agent.toml (console URL, etc.)
  2. Provision the observer role:
       sudo -u postgres psql -f /usr/share/pgbelaycrew/observer-role.sql
  3. Enroll the agent:
       sudo -u ${SERVICE_USER} pgbelaycrew-agent enroll \\
            --token <token> --console <https://console.example>
  4. Start the service (systemd):
       sudo systemctl enable --now pgbelaycrew-agent
     On Alpine/OpenRC, ship a custom init script (not bundled).

EOF
