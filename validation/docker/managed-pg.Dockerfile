ARG POSTGRES_VERSION=16
FROM postgres:${POSTGRES_VERSION}-bookworm

ARG WALG_VERSION=v3.0.8
ARG TARGETARCH

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
        ca-certificates curl tar bzip2 procps gosu \
        libsodium23 brotli \
 && rm -rf /var/lib/apt/lists/*

# WAL-G — release tarballs are published per arch on GitHub.
# Asset naming for v3.0.8+: wal-g-pg-22.04-<arch>.tar.gz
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

# Observer role + workload seeds. Postgres' entrypoint runs every script in
# /docker-entrypoint-initdb.d on first boot, in alphabetical order.
COPY docker/seeds/00-observer-role.sql  /docker-entrypoint-initdb.d/
COPY docker/seeds/01-workload.sql       /docker-entrypoint-initdb.d/
COPY docker/seeds/99-overlay-config.sh  /docker-entrypoint-initdb.d/
RUN chmod +x /docker-entrypoint-initdb.d/99-overlay-config.sh

# Per-cluster postgresql.conf and pg_hba.conf are bind-mounted by compose
# into /etc/postgresql/. The entrypoint wrapper copies them into PGDATA on
# first boot so the standby can clone with the same config.
COPY docker/scripts/managed-pg-entrypoint.sh /usr/local/bin/managed-pg-entrypoint.sh
RUN chmod +x /usr/local/bin/managed-pg-entrypoint.sh

ENV PGDATA=/var/lib/postgresql/data/pgdata

ENTRYPOINT ["managed-pg-entrypoint.sh"]
CMD ["postgres"]
