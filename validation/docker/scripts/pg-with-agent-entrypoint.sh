#!/usr/bin/env bash
# Top-level entrypoint for the merged PG + agent validation image.
#
#   1. Run managed-pg-entrypoint.sh in the background — it handles initdb +
#      seed scripts (primary) or pg_basebackup clone (standby) and ends
#      execed as `postgres`.
#   2. Wait for PG to accept connections on the unix socket.
#   3. exec the agent as the postgres user. Replacing this shell with the
#      agent means PG stays a child of this PID, which means:
#        - the agent owns PG's lifecycle (pg_ctl stop / start during a
#          real-restore is a normal in-band step, not an outage),
#        - when the agent exits the container's PID 1 exits and docker
#          tears the rest down for us.
#
# This mirrors how the agent ships in production: installed alongside PG
# on the same host via the .deb/.rpm package, with full local data-dir
# access and pg_ctl rights.
set -euo pipefail

# The agent fails fast on a missing client cert (controlplane.New loads
# the cert eagerly so misconfiguration surfaces at startup, not at first
# handshake). In the validation harness the cert is provisioned by
# `pgbelaycrew-agent enroll`, which the operator runs through
# scripts/enroll-agents.sh — that script docker-execs into this
# running container. So the supervisor must keep the container alive
# (PG up, no agent yet) until enrollment lands the cert; only then
# does it hand off to the agent.
CERT_PATH="${PGBC_AGENT_CERT_PATH:-/var/lib/pgbelaycrew/cert/agent.crt}"

# walg.json is bind-mounted from the host; the agent (running as postgres
# via gosu below) rewrites it on every policy.apply so wal-g picks up
# compression / concurrency changes on its next invocation. The atomic
# rename in `mergeWalgJSON` creates a tempfile in /etc/pgbelaycrew/
# first, so the *directory* needs to be writable by postgres too — not
# just the file. Failures (read-only mount, missing directory, …) are
# tolerated; the agent has an env-based fallback when the on-disk write
# fails. Bind-mount semantics: chown on a host-bind-mounted file
# propagates to the host file's owner, which is fine for validation
# (the repo file is the seed, not the source of truth).
if [ -d /etc/pgbelaycrew ]; then
    chown postgres:postgres /etc/pgbelaycrew 2>/dev/null || true
    chmod u+w /etc/pgbelaycrew 2>/dev/null || true
fi
WALG_JSON="/etc/pgbelaycrew/walg.json"
if [ -f "$WALG_JSON" ]; then
    chown postgres:postgres "$WALG_JSON" 2>/dev/null || true
    chmod u+w "$WALG_JSON" 2>/dev/null || true
fi

echo "[supervisor] starting postgres..."
/usr/local/bin/managed-pg-entrypoint.sh "$@" &
PG_PID=$!

echo "[supervisor] waiting for postgres to accept connections..."
for _ in $(seq 1 180); do
    if pg_isready -h /var/run/postgresql -U postgres >/dev/null 2>&1; then
        echo "[supervisor] postgres ready (pid=$PG_PID)"
        break
    fi
    if ! kill -0 "$PG_PID" 2>/dev/null; then
        echo "[supervisor] postgres exited before ready"
        wait "$PG_PID" || true
        exit 1
    fi
    sleep 1
done

if [ ! -s "$CERT_PATH" ]; then
    echo "[supervisor] no agent cert at $CERT_PATH yet — waiting for enrollment"
    echo "[supervisor]   (run ./scripts/enroll-agents.sh from the validation host)"
fi
while [ ! -s "$CERT_PATH" ]; do
    if ! kill -0 "$PG_PID" 2>/dev/null; then
        echo "[supervisor] postgres exited while waiting for cert"
        wait "$PG_PID" || true
        exit 1
    fi
    sleep 2
done
echo "[supervisor] cert present; handing off to agent"

# --lock points at the agent state volume so the postgres user (the agent's
# runtime uid) can write it; the default /var/run path is root-owned.
exec gosu postgres /usr/local/bin/pgbelaycrew-agent run \
    --config "${PGBELAYCREW_CONFIG:-/etc/pgbelaycrew/agent.toml}" \
    --lock /var/lib/pgbelaycrew/agent.pid
