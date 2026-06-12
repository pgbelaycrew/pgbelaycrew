# Validation-harness image: PostgreSQL + pgBelayCrew agent in a single
# container, mirroring how the agent is installed alongside PG on a
# production host (deb/rpm package). Replaces the split managed-pg /
# agent-X-Y setup so the agent has native local PG access (pg_ctl, write
# to PGDATA, run wal-g against the local data dir) and the real-restore
# flow can be agent-driven over gRPC.
#
# Build context: the *repo root* (parent of validation/). That lets us
# build the agent binary from modules/agent in a Go stage and COPY it
# into the postgres-based runtime stage in one Dockerfile, instead of
# juggling two contexts.

ARG POSTGRES_VERSION=16

# ---- Stage 1: agent binary ---------------------------------------------------
FROM golang:1.25-alpine AS agent-builder
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY modules/agent/go.mod modules/agent/go.sum ./
RUN go mod download
COPY modules/agent/ ./
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 go build -ldflags="-s -w \
    -X main.version=${VERSION} \
    -X main.commit=${COMMIT} \
    -X main.buildDate=${BUILD_DATE}" \
    -o /out/pgbelaycrew-agent ./cmd/agent

# ---- Stage 2: postgres + wal-g + agent ---------------------------------------
FROM postgres:${POSTGRES_VERSION}-bookworm

ARG WALG_VERSION=v3.0.8
ARG TARGETARCH

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
        ca-certificates curl tar bzip2 procps gosu \
        libsodium23 brotli \
 && rm -rf /var/lib/apt/lists/*

# WAL-G — same release pattern as the previous managed-pg image.
RUN set -eux; \
    case "${TARGETARCH}" in \
        amd64) WALG_ARCH="amd64" ;; \
        arm64) WALG_ARCH="aarch64" ;; \
        *) echo "unsupported arch: ${TARGETARCH}"; exit 1 ;; \
    esac; \
    cd /tmp; \
    curl -fsSL -o walg.tar.gz \
        "https://github.com/wal-g/wal-g/releases/download/${WALG_VERSION}/wal-g-pg-22.04-${WALG_ARCH}.tar.gz"; \
    tar -xzf walg.tar.gz; \
    install -m 0755 wal-g-pg-22.04-${WALG_ARCH} /usr/local/bin/wal-g; \
    rm -rf /tmp/walg.tar.gz /tmp/wal-g-pg-22.04-${WALG_ARCH}; \
    /usr/local/bin/wal-g --version

# Agent binary from stage 1.
COPY --from=agent-builder /out/pgbelaycrew-agent /usr/local/bin/pgbelaycrew-agent

# initdb seeds + per-cluster config overlay (postgres' entrypoint runs each
# script under /docker-entrypoint-initdb.d on first boot, alphabetically).
COPY validation/docker/seeds/00-observer-role.sql  /docker-entrypoint-initdb.d/
COPY validation/docker/seeds/01-workload.sql       /docker-entrypoint-initdb.d/
COPY validation/docker/seeds/99-overlay-config.sh  /docker-entrypoint-initdb.d/
RUN chmod +x /docker-entrypoint-initdb.d/99-overlay-config.sh

# Wrapper that handles primary vs standby boot (initdb/clone/config) and
# top-level supervisor that runs PG + agent together.
COPY validation/docker/scripts/managed-pg-entrypoint.sh    /usr/local/bin/managed-pg-entrypoint.sh
COPY validation/docker/scripts/pg-with-agent-entrypoint.sh /usr/local/bin/pg-with-agent-entrypoint.sh
RUN chmod +x /usr/local/bin/managed-pg-entrypoint.sh /usr/local/bin/pg-with-agent-entrypoint.sh

# Agent state lives on a named volume mounted at /var/lib/pgbelaycrew so
# the cert + machine-id survive image rebuilds. The cert subdir is created
# by the enroll command (writeSecret does MkdirAll); seed it with the
# right ownership here.
RUN mkdir -p /var/lib/pgbelaycrew /var/log/pgbelaycrew /etc/pgbelaycrew \
 && chown -R postgres:postgres /var/lib/pgbelaycrew /var/log/pgbelaycrew /etc/pgbelaycrew

ENV PGDATA=/var/lib/postgresql/data/pgdata
ENV PGBELAYCREW_CONFIG=/etc/pgbelaycrew/agent.toml

EXPOSE 9234

ENTRYPOINT ["pg-with-agent-entrypoint.sh"]
CMD ["postgres"]
