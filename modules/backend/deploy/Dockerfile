# Multi-stage Dockerfile, multi-arch via goreleaser.
#
# Base images are pinned to minor versions only. For production
# deployments where supply-chain integrity matters, override these
# build args with digest-pinned references, e.g.:
#   docker build --build-arg GO_IMAGE=golang:1.25-alpine@sha256:... ...
# A renovate / dependabot workflow can keep those digests fresh.
ARG GO_IMAGE=golang:1.25-alpine
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot
FROM ${GO_IMAGE} AS builder
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown
RUN go build -ldflags="-s -w \
      -X main.version=${VERSION} \
      -X main.commit=${COMMIT} \
      -X main.buildDate=${BUILD_DATE}" \
    -o /out/console ./cmd/console

FROM ${RUNTIME_IMAGE}
COPY --from=builder /out/console /usr/local/bin/console
COPY openapi /etc/pgbelaycrew/openapi
# Schema migrations are embedded in the binary (migrations/embed.go) and run
# in-process at startup — no on-disk copy and no separate migrate image.
ENV PGBC_OPENAPI_PATH=/etc/pgbelaycrew/openapi/v1.yaml
EXPOSE 8080 9090 9091
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/console"]
