# Sandbox PG image used by the restore worker: stock postgres:16 (debian) plus
# the wal-g binary so PostgreSQL's recovery `restore_command` can pull WAL
# segments from MinIO during sandbox provisioning.
FROM postgres:16-bookworm
ARG WALG_VERSION=v3.0.8
ARG TARGETARCH

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
        ca-certificates curl tar bzip2 libsodium23 brotli \
 && rm -rf /var/lib/apt/lists/*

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
