#!/usr/bin/env bash
# upgrade-runner.sh — driver for in-container pg_upgrade.
#
# Args (positional):
#   $1 — old major version  (e.g. 16)
#   $2 — new major version  (e.g. 17)
#
# Mounts (provided by the restore worker):
#   /old/pgdata — source PG data dir (writable; --link mode hard-links into /new)
#   /new/pgdata — target PG data dir (must be empty before initdb)
#
# Phases:
#   1. sanity:       check PG_VERSION on /old matches $1
#   2. initdb:       create /new/pgdata with the new version's binaries
#   3. pg_upgrade:   --link --old-* --new-* into /new
#   4. start target: pg_ctl start the upgraded cluster on port 5432
#                    (so the worker's assertion runner can psql in)
#
# Logs go to stdout so `docker logs <container>` shows everything.

set -euo pipefail

OLD_VER="${1:-}"
NEW_VER="${2:-}"
if [[ -z "$OLD_VER" || -z "$NEW_VER" ]]; then
    echo "usage: upgrade-runner.sh <old-major> <new-major>" >&2
    exit 64
fi

OLD_BIN="/usr/lib/postgresql/${OLD_VER}/bin"
NEW_BIN="/usr/lib/postgresql/${NEW_VER}/bin"
OLD_DATA="/old/pgdata"
NEW_DATA="/new/pgdata"

if [[ ! -d "$OLD_BIN" ]]; then
    echo "ERROR: no binaries for PG ${OLD_VER} in this image (looked at ${OLD_BIN})" >&2
    exit 65
fi
if [[ ! -d "$NEW_BIN" ]]; then
    echo "ERROR: no binaries for PG ${NEW_VER} in this image (looked at ${NEW_BIN})" >&2
    exit 65
fi
if [[ ! -f "$OLD_DATA/PG_VERSION" ]]; then
    echo "ERROR: $OLD_DATA looks empty (no PG_VERSION marker)" >&2
    exit 66
fi
ON_DISK_VER="$(cat "$OLD_DATA/PG_VERSION")"
if [[ "$ON_DISK_VER" != "$OLD_VER" ]]; then
    echo "WARN: caller said old=${OLD_VER} but PG_VERSION on disk says ${ON_DISK_VER}; using on-disk value" >&2
    OLD_VER="$ON_DISK_VER"
    OLD_BIN="/usr/lib/postgresql/${OLD_VER}/bin"
    if [[ ! -d "$OLD_BIN" ]]; then
        echo "ERROR: no binaries for PG ${OLD_VER} in this image" >&2
        exit 65
    fi
fi

echo "=== upgrade-runner: PG ${OLD_VER} → ${NEW_VER} ==="

# pg_upgrade refuses to run as root (sensibly: it shells out to PG
# binaries that won't run as root either). Make sure both data dirs
# are owned by the postgres user, then drop privileges via gosu.
#
# /new is a fresh empty volume; create the pgdata subdir BEFORE
# chowning so the recursive walk has something to descend into. /old
# already has files (the wal-g restore landed there) so we just chown
# it in place.
mkdir -p "$NEW_DATA" /work
chown -R postgres:postgres "$OLD_DATA"
chmod 700 "$OLD_DATA"
chown -R postgres:postgres "$NEW_DATA" /work
chmod 700 "$NEW_DATA"

# Step 1 — initdb on /new with the *new* PG's binaries, copying
# encoding/locale from the old cluster's pg_controldata so the upgrade
# matches. Doing it here (rather than ahead of time on the worker)
# keeps the version-specific quirks contained in this image.
SRC_ENCODING="$(gosu postgres "$OLD_BIN/pg_controldata" "$OLD_DATA" \
    | awk -F: '/Database block size/ { exit } /Database encoding/ { gsub(/^[[:space:]]+/, "", $2); print $2 }')"
SRC_LC_COLLATE="$(gosu postgres "$OLD_BIN/pg_controldata" "$OLD_DATA" \
    | awk -F: '/LC_COLLATE/ { gsub(/^[[:space:]]+/, "", $2); print $2; exit }')"
SRC_LC_CTYPE="$(gosu postgres "$OLD_BIN/pg_controldata" "$OLD_DATA" \
    | awk -F: '/LC_CTYPE/ { gsub(/^[[:space:]]+/, "", $2); print $2; exit }')"
# Read the source's data-page-checksum setting. PG 18 changed initdb's
# default from "checksums off" to "checksums on", so the new datadir
# must explicitly match the source — pg_upgrade refuses to bridge
# clusters whose checksum settings differ. The pg_controldata field
# is "Data page checksum version" — 0 = disabled, 1 = enabled.
SRC_CHECKSUMS="$(gosu postgres "$OLD_BIN/pg_controldata" "$OLD_DATA" \
    | awk -F: '/Data page checksum version/ { gsub(/^[[:space:]]+/, "", $2); print $2; exit }')"

INITDB_ARGS=(-D "$NEW_DATA" --auth-local=trust --auth-host=trust)
if [[ -n "$SRC_ENCODING" ]]; then INITDB_ARGS+=(--encoding "$SRC_ENCODING"); fi
if [[ -n "$SRC_LC_COLLATE" ]]; then INITDB_ARGS+=(--lc-collate "$SRC_LC_COLLATE"); fi
if [[ -n "$SRC_LC_CTYPE" ]]; then INITDB_ARGS+=(--lc-ctype "$SRC_LC_CTYPE"); fi
# Match source checksum setting. `--no-data-checksums` only exists on
# PG 18+ (the version that flipped the default), so we probe the new
# initdb's --help before passing it. Pre-18 versions defaulted to
# disabled, so omitting the flag is correct there.
if [[ "$SRC_CHECKSUMS" == "1" ]]; then
    INITDB_ARGS+=(--data-checksums)
elif "$NEW_BIN/initdb" --help 2>&1 | grep -q -- '--no-data-checksums'; then
    INITDB_ARGS+=(--no-data-checksums)
fi

echo "--- initdb ${NEW_BIN}/initdb ${INITDB_ARGS[*]}"
gosu postgres "$NEW_BIN/initdb" "${INITDB_ARGS[@]}"

# Step 2 — pg_upgrade.
#
# `--link` hard-links data files between old and new pgdata, which is
# fast (no actual data copy) but requires both paths to be on the same
# filesystem. The docker harness mounts /old and /new as separate
# volumes, which are always different filesystems → hard-link fails
# with "Invalid cross-device link". Production agents typically have
# both pgdata dirs on the same FS, where --link is the right choice.
#
# We can't trust `stat -c %d` for this: docker's overlay filesystem
# reports both volume mounts under one virtual device id, but the
# underlying mounts are different, so link(2) still returns EXDEV.
# Instead we *probe* by attempting an actual hard link from old → new.
# If it works we use --link, otherwise --copy.
PROBE_OLD="$OLD_DATA/.pgbc_link_probe"
PROBE_NEW="$NEW_DATA/.pgbc_link_probe"
gosu postgres touch "$PROBE_OLD"
if gosu postgres ln "$PROBE_OLD" "$PROBE_NEW" 2>/dev/null; then
    UPGRADE_MODE="--link"
    gosu postgres rm -f "$PROBE_OLD" "$PROBE_NEW"
    echo "--- pg_upgrade mode: --link (hard-link probe succeeded)"
else
    UPGRADE_MODE="--copy"
    gosu postgres rm -f "$PROBE_OLD" 2>/dev/null || true
    echo "--- pg_upgrade mode: --copy (hard-link probe failed — old + new on different filesystems)"
fi
cd /work
gosu postgres "$NEW_BIN/pg_upgrade" \
    --old-bindir="$OLD_BIN" \
    --new-bindir="$NEW_BIN" \
    --old-datadir="$OLD_DATA" \
    --new-datadir="$NEW_DATA" \
    "$UPGRADE_MODE"

# Step 3 — make pg_hba.conf permissive on the upgraded cluster too so
# the assertion runner (and the UI's psql shell) can connect without
# a password, the same way apply-wal does it on source sandboxes.
cat > "$NEW_DATA/pg_hba.conf" <<EOF
local all all trust
host  all all 0.0.0.0/0 trust
host  all all ::/0      trust
EOF
chown postgres:postgres "$NEW_DATA/pg_hba.conf"
chmod 600 "$NEW_DATA/pg_hba.conf"

# Step 4 — start the upgraded cluster in the foreground so the
# container stays alive for the worker to run assertions against.
# listen on every interface so other containers on the docker network
# can connect via this container's name.
echo "--- starting PG ${NEW_VER} on :5432"
exec gosu postgres "$NEW_BIN/postgres" -D "$NEW_DATA" -p 5432 -h '*'
