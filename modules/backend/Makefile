.PHONY: help build run test lint openapi-lint openapi-drift vuln-scan ci migrate sqlc gen proto compose-up compose-down compose-logs clean

GO ?= go
BIN_DIR := bin
BINARY := $(BIN_DIR)/console
OPENAPI := openapi/v1.yaml
TS_CLIENT := ../ui/src/lib/api/generated/index.ts

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

build: ## Build the console binary
	mkdir -p $(BIN_DIR)
	$(GO) build -ldflags="-X main.commit=$$(git rev-parse --short HEAD 2>/dev/null || echo dev) -X main.buildDate=$$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o $(BINARY) ./cmd/console

run: ## Run console locally with dev defaults
	$(GO) run ./cmd/console

test: ## Run unit tests
	$(GO) test -race -coverprofile=coverage.out ./...

lint: ## Run golangci-lint
	golangci-lint run ./...

openapi-lint: ## Lint the OpenAPI contract with spectral
	@command -v spectral >/dev/null 2>&1 || { echo "spectral required: npm i -g @stoplight/spectral-cli"; exit 1; }
	spectral lint $(OPENAPI)

openapi-drift: ## Compare OpenAPI schemas to UI domain types
	$(GO) run ./scripts/openapi-drift -openapi=$(OPENAPI) -domain=../ui/src/lib/domain/index.ts

vuln-scan: ## Run govulncheck
	@command -v govulncheck >/dev/null 2>&1 || $(GO) install golang.org/x/vuln/cmd/govulncheck@latest
	govulncheck ./...

ci: lint test openapi-lint openapi-drift vuln-scan ## Full CI check

migrate-up: ## Apply all migrations
	@command -v goose >/dev/null 2>&1 || $(GO) install github.com/pressly/goose/v3/cmd/goose@latest
	goose -dir migrations postgres "$$DATABASE_URL" up

migrate-down: ## Rollback last migration
	goose -dir migrations postgres "$$DATABASE_URL" down

migrate-status: ## Show migration status
	goose -dir migrations postgres "$$DATABASE_URL" status

sqlc: ## Generate sqlc code
	@command -v sqlc >/dev/null 2>&1 || $(GO) install github.com/sqlc-dev/sqlc/cmd/sqlc@latest
	sqlc generate

proto: ## Compile protobufs (gRPC control plane)
	@command -v protoc >/dev/null 2>&1 || { echo "protoc required"; exit 1; }
	protoc --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		proto/agent.proto

gen: sqlc proto ## Run all code generation

ts-client: ## Regenerate the TypeScript client for the UI
	@command -v openapi-typescript >/dev/null 2>&1 || { echo "openapi-typescript required: npm i -g openapi-typescript"; exit 1; }
	openapi-typescript $(OPENAPI) -o $(TS_CLIENT)

compose-up: ## Start the dev compose stack (Postgres + MinIO + Dex)
	docker compose -f docker-compose.dev.yml up -d
	@echo "Waiting for Postgres..."
	@until docker compose -f docker-compose.dev.yml exec -T postgres pg_isready -U pgbc -d pgbelaycrew >/dev/null 2>&1; do sleep 1; done
	@echo "Stack is ready."

compose-down: ## Stop the dev compose stack
	docker compose -f docker-compose.dev.yml down -v

compose-logs: ## Tail the dev compose logs
	docker compose -f docker-compose.dev.yml logs -f --tail=100

clean: ## Remove build artifacts
	rm -rf $(BIN_DIR) coverage.out
