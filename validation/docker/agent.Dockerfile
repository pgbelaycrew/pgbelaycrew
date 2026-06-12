# Validation-only agent image. Adds the WAL-G binary + the runtime libs it
# pulls (libsodium, brotli) on top of the upstream agent build. Upstream
# `modules/agent/packaging/Dockerfile` stays distroless because production
# agents are installed natively on PG hosts via .deb/.rpm — they pick up
# wal-g from the host package set.

FROM golang:1.25-alpine AS builder
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 go build -ldflags="-s -w \
    -X main.version=${VERSION} \
    -X main.commit=${COMMIT} \
    -X main.buildDate=${BUILD_DATE}" \
    -o /out/pgbelaycrew-agent ./cmd/agent

FROM debian:bookworm-slim
ARG WALG_VERSION=v3.0.8
ARG TARGETARCH

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
        ca-certificates curl tar bzip2 procps \
        libsodium23 brotli postgresql-client \
 && rm -rf /var/lib/apt/lists/*

# WAL-G binary, same release pattern as the managed-pg image.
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

COPY --from=builder /out/pgbelaycrew-agent /usr/local/bin/pgbelaycrew-agent
EXPOSE 9234
ENTRYPOINT ["/usr/local/bin/pgbelaycrew-agent", "run"]
