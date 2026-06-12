# syntax=docker/dockerfile:1
#
# Live-built upgrade-runner image. The console worker writes this file
# verbatim into a tar build context per upgrade-test run, sets
# OLD_VERSION/NEW_VERSION via build args, and POSTs the tar to the
# docker daemon's /build endpoint with `pull=true` so the FROM stage
# picks up the freshest postgres image on every run.
#
# Architecture choice — single FROM, not multi-stage:
#
#   Earlier this Dockerfile multi-stage'd two `postgres:*-bookworm`
#   images and COPY'd their bin/share trees into a debian-slim base.
#   That broke at runtime because the new PG binaries link against
#   libpq.so.5, libicu*, libldap-2.5-0 etc. — every dynamic dep had
#   to be enumerated by hand and the slim base diverged whenever
#   upstream Postgres changed dependencies (which it does between
#   majors: PG 18 added/removed a handful relative to 16).
#
#   Single-FROM `postgres:${NEW_VERSION}-bookworm` ships the new
#   binaries with their full apt-installed lib closure. Then a single
#   `apt-get install postgresql-${OLD_VERSION}` from the same PGDG
#   repo the base image already enables pulls the OLD version *with*
#   its lib closure. No hand-curated dep list, no version skew.

ARG OLD_VERSION=16
ARG NEW_VERSION=17

FROM postgres:${NEW_VERSION}-bookworm

ARG OLD_VERSION
ARG DEBIAN_FRONTEND=noninteractive

# Bring in the older major's binaries + libs from the same apt repo.
# Both versions live side-by-side under /usr/lib/postgresql/<v>/bin
# so pg_upgrade can flip between them with --old-bindir / --new-bindir.
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
        "postgresql-${OLD_VERSION}"; \
    apt-get clean; \
    rm -rf /var/lib/apt/lists/*

# The base image already has the postgres user (uid=999, gid=999),
# locales, gosu, and the new PG. The old PG install is idempotent
# WRT those.

# Override the base postgres image's entrypoint — we don't want the
# stock docker-entrypoint that initdb's into /var/lib/postgresql/data
# (which would conflict with our /old + /new mounts).
WORKDIR /work
COPY upgrade-runner.sh /usr/local/bin/upgrade-runner.sh
RUN chmod +x /usr/local/bin/upgrade-runner.sh
ENTRYPOINT ["/usr/local/bin/upgrade-runner.sh"]
