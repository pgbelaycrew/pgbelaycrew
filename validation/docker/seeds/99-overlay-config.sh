#!/bin/bash
# Runs as the LAST init step on first boot (postgres user). Copies our
# bind-mounted postgresql.conf and pg_hba.conf over the freshly-initdb'd
# defaults in $PGDATA. After this script returns, the upstream entrypoint
# stops PG and re-launches it with our config in effect.
set -eu

if [ -f /etc/postgresql/postgresql.conf ]; then
    cp /etc/postgresql/postgresql.conf "$PGDATA/postgresql.conf"
    echo "[overlay] copied postgresql.conf"
fi
if [ -f /etc/postgresql/pg_hba.conf ]; then
    cp /etc/postgresql/pg_hba.conf "$PGDATA/pg_hba.conf"
    echo "[overlay] copied pg_hba.conf"
fi
