#!/usr/bin/env bash
# Custom entrypoint for the managed-pg image.
#
# Primary role
#   We just defer to the upstream `docker-entrypoint.sh`. It runs initdb on
#   first boot, executes every script in /docker-entrypoint-initdb.d (in
#   order: 00-observer-role.sql, 01-workload.sql, 99-overlay-config.sh —
#   that last one drops our postgresql.conf and pg_hba.conf into PGDATA),
#   then restarts postgres with our config in effect.
#
# Standby role
#   Bootstrap by streaming a base backup from the primary, then exec
#   postgres directly. The upstream entrypoint isn't suitable here — it
#   would try to initdb a fresh cluster on top of our cloned datadir.
set -euo pipefail

if [[ "${PGBC_ROLE:-primary}" == "standby" ]]; then
    if [[ ! -s "$PGDATA/PG_VERSION" ]]; then
        : "${PGBC_PRIMARY_HOST:?PGBC_PRIMARY_HOST is required for standby role}"
        : "${PGBC_REPL_PASSWORD:?PGBC_REPL_PASSWORD is required for standby role}"

        echo "[managed-pg] cloning standby from $PGBC_PRIMARY_HOST"
        until PGPASSWORD="$PGBC_REPL_PASSWORD" \
                pg_isready -h "$PGBC_PRIMARY_HOST" \
                -U "${PGBC_REPL_USER:-replicator}" >/dev/null 2>&1; do
            echo "[managed-pg] waiting for primary $PGBC_PRIMARY_HOST..."
            sleep 2
        done

        # PGDATA's parent must exist + be writable by postgres before
        # pg_basebackup. We're root here.
        mkdir -p "$PGDATA"
        chown -R postgres:postgres "$(dirname "$PGDATA")"
        chmod 0700 "$PGDATA"

        gosu postgres bash -c "PGPASSWORD='$PGBC_REPL_PASSWORD' pg_basebackup \
            --pgdata='$PGDATA' \
            --host='$PGBC_PRIMARY_HOST' \
            --username='${PGBC_REPL_USER:-replicator}' \
            --wal-method=stream \
            --slot='${PGBC_REPL_SLOT:-standby_slot}' \
            --create-slot \
            --write-recovery-conf \
            --checkpoint=fast \
            --progress --verbose"

        # The base backup pulls primary's postgresql.conf; overlay our local
        # tweaks on top so the standby ends up with the same config we'd
        # apply on the primary.
        if [[ -f /etc/postgresql/postgresql.conf ]]; then
            cp /etc/postgresql/postgresql.conf "$PGDATA/postgresql.conf"
        fi
        if [[ -f /etc/postgresql/pg_hba.conf ]]; then
            cp /etc/postgresql/pg_hba.conf "$PGDATA/pg_hba.conf"
        fi
        chown postgres:postgres "$PGDATA/postgresql.conf" "$PGDATA/pg_hba.conf" 2>/dev/null || true
    fi
    exec gosu postgres postgres
fi

# Primary path — let the upstream entrypoint do everything.
exec docker-entrypoint.sh "$@"
