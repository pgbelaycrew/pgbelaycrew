# pgBelayCrew Console — Backend

Go service that powers the pgBelayCrew control plane: REST API for the UI,
mTLS gRPC plane for agents, multi-framework compliance reporting.

The OpenAPI 3.1 contract in [`openapi/v1.yaml`](openapi/v1.yaml) is the
source of truth. The TypeScript client in `modules/ui/src/lib/api/generated`
is regenerated from it; the CI `openapi-drift` job blocks merges whose
contract diverges from the UI domain types.

## Layout

```
modules/backend/
├── cmd/console/          entrypoint
├── internal/
│   ├── api/              router, error model, middleware, handlers
│   ├── auth/             OIDC, RBAC, sessions, PKI            (EPIC-BE-02)
│   ├── domain/           pure business types
│   ├── store/            pgx pool + sqlc-generated queries
│   ├── workers/          river job queue
│   ├── events/           in-process pub/sub bus
│   ├── crypto/           AES-GCM, key wrapping              (EPIC-BE-04)
│   ├── observability/    slog, prometheus, trace IDs
│   └── config/           env loading
├── migrations/           goose schema migrations
├── openapi/              v1 contract
├── proto/                gRPC AgentService definitions       (EPIC-BE-03)
├── scripts/              tooling (openapi-drift, dex config)
└── observability/        Grafana/Prometheus dashboards       (EPIC-BE-12)
```

## Running locally

```bash
# Start Postgres + MinIO + Dex
make compose-up

# Apply migrations
DATABASE_URL=postgres://pgbc:pgbc@localhost:5432/pgbelaycrew?sslmode=disable \
  make migrate-up

# Boot the console (HTTP :8080, metrics :9091, gRPC :9090 once BE-03 lands)
make run

# Hit it
curl -s localhost:8080/api/v1/healthz
curl -s localhost:8080/api/v1/version
curl -s localhost:8080/api/v1/clusters    # 501 until EPIC-BE-03
```

## Configuration

All knobs are environment variables; defaults are dev-friendly. Mandatory in
production: `PGBC_SESSION_SECRET`, `DATABASE_URL`, `PGBC_OIDC_*`. The master
key is **not** an env var — the console generates it on first boot and wraps
it under an operator-supplied unseal password collected through the UI's
SealOverlay (see [`../../docs/configure.md` §1.b](../../docs/configure.md#1b-master-key-sealed)).

| Variable                  | Default                                                            |
|---------------------------|--------------------------------------------------------------------|
| `PGBC_ENV`                | `development`                                                      |
| `PGBC_HTTP_ADDR`          | `:8080`                                                            |
| `PGBC_METRICS_ADDR`       | `:9091`                                                            |
| `PGBC_GRPC_ADDR`          | `:9090`                                                            |
| `DATABASE_URL`            | `postgres://pgbc:pgbc@localhost:5432/pgbelaycrew?sslmode=disable`  |
| `PGBC_OIDC_ISSUER`        | `http://localhost:5556`                                            |
| `PGBC_OIDC_CLIENT_ID`     | `pgbelaycrew-console`                                              |
| `PGBC_STRICT_OPENAPI`     | `false` (route not in spec → 404 if `true`)                        |
| `PGBC_IDEMPOTENCY_TTL`    | `24h`                                                              |
| `PGBC_LOG_LEVEL`          | `info`                                                             |

## CI

`make ci` runs locally what GitHub Actions runs:

- `golangci-lint` (errcheck, gosec, staticcheck, …)
- `go test -race ./...` against a real Postgres (testcontainers in CI)
- `spectral lint` on `openapi/v1.yaml`
- `openapi-drift` between OpenAPI schemas and UI `domain/index.ts`
- `govulncheck`

## Status

Every endpoint declared in the OpenAPI spec but not yet implemented returns
`501 Not Implemented` with an RFC 7807 body — that's by design (EPIC-BE-01
ships the scaffolding; subsequent epics fill in the handlers). For the
operator-facing entry points see [`docs/install.md`](../../docs/install.md),
[`docs/configure.md`](../../docs/configure.md), and
[`docs/user-guide.md`](../../docs/user-guide.md).
