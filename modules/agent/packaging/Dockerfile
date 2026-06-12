# Multi-stage build for the pgbelaycrew agent image.
#
# Two consumers today:
#
#   1. The console's sandbox RestoreWorker — runs the image one-shot with
#      ENTRYPOINT overridden to `wal-g backup-fetch …` against an S3-style
#      backup archive. This is why wal-g is bundled here even though the
#      production agent on PG hosts gets it from the .deb (--with-walg).
#
#   2. The validation harness — runs the image long-lived with the default
#      ENTRYPOINT (`pgbelaycrew-agent run`), enrolls against the console,
#      and supervises the colocated PG. wal-g on PATH is harmless here.
#
# Base images can be overridden with digest-pinned build args for
# reproducible production builds:
#
#   docker build \
#     --build-arg GO_IMAGE=golang:1.25-alpine@sha256:... \
#     --build-arg RUNTIME_IMAGE=ubuntu:24.04@sha256:... \
#     --build-arg WALG_VERSION=v3.0.8 ...
ARG GO_IMAGE=golang:1.25-alpine
ARG RUNTIME_IMAGE=ubuntu:24.04

# --- Agent binary build --------------------------------------------------
FROM ${GO_IMAGE} AS builder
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

# --- wal-g fetch (kept in its own stage so curl + tar don't end up in
#     the runtime layer). WALG_VERSION=latest resolves to whatever GitHub
#     redirects `/releases/latest` to at build time; pin explicitly for
#     reproducible builds. URL pattern matches modules/agent/packaging/
#     build-deb.sh so the .deb and the image track the same release line. -
FROM ubuntu:24.04 AS walg
# Pin a specific wal-g release by default for reproducible, supply-chain-safe
# builds (WP-G). `latest` would silently change what binary lands in the
# image. Override with --build-arg WALG_VERSION=vX.Y.Z, and optionally pass
# WALG_SHA256=<hex> to verify the downloaded tarball before installing.
# Minimum v3.0.8: the asset naming below (wal-g-pg-24.04-<arch>) only exists
# from v3.0.8 on; older releases used wal-g-pg-ubuntu-<distro>-<arch> and
# shipped no 24.04 aarch64 build.
ARG WALG_VERSION=v3.0.8
ARG WALG_SHA256=""
ARG TARGETARCH=amd64
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl tar \
 && rm -rf /var/lib/apt/lists/*
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) WALG_ARCH=amd64 ;; \
      arm64) WALG_ARCH=aarch64 ;; \
      *) echo "unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    if [ "${WALG_VERSION}" = "latest" ]; then \
      URL="https://github.com/wal-g/wal-g/releases/latest/download/wal-g-pg-24.04-${WALG_ARCH}.tar.gz"; \
    else \
      URL="https://github.com/wal-g/wal-g/releases/download/${WALG_VERSION}/wal-g-pg-24.04-${WALG_ARCH}.tar.gz"; \
    fi; \
    echo "==> Downloading wal-g from ${URL}"; \
    curl -fSL --retry 3 --retry-delay 2 -o /tmp/walg.tgz "${URL}"; \
    if [ -n "${WALG_SHA256}" ]; then \
      echo "${WALG_SHA256}  /tmp/walg.tgz" | sha256sum -c -; \
    fi; \
    mkdir -p /tmp/walg && tar -xzf /tmp/walg.tgz -C /tmp/walg; \
    found="$(find /tmp/walg -type f \( -name 'wal-g' -o -name 'wal-g-*' \) | head -n1)"; \
    test -n "${found}" || { echo "no wal-g binary inside ${URL}" >&2; exit 1; }; \
    install -m 0755 "${found}" /usr/local/bin/wal-g

# --- Runtime -------------------------------------------------------------
# Ubuntu 24.04 rather than distroless because wal-g binaries are built
# against Ubuntu glibc and won't run on alpine/musl.
#
# No USER directive: the sandbox RestoreWorker mounts a fresh root-owned
# Docker volume at /sandbox and wal-g needs to write into it. Running as
# root is acceptable for the short-lived one-shot containers this image
# is used for; the validation harness's long-lived agent role also needs
# broad file access against the colocated PG socket. Operators who want
# to lock this down further should set USER + pre-chown the volume.
FROM ${RUNTIME_IMAGE}
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=builder /out/pgbelaycrew-agent /usr/local/bin/pgbelaycrew-agent
COPY --from=walg    /usr/local/bin/wal-g   /usr/local/bin/wal-g
EXPOSE 9234
ENTRYPOINT ["/usr/local/bin/pgbelaycrew-agent", "run"]
