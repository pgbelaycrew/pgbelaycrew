.PHONY: help build run test lint vuln-scan ci proto clean

GO ?= go
BIN_DIR := bin
BINARY := $(BIN_DIR)/pgbelaycrew-agent

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

build: ## Build the agent binary
	mkdir -p $(BIN_DIR)
	$(GO) build -ldflags="-X main.commit=$$(git rev-parse --short HEAD 2>/dev/null || echo dev) -X main.buildDate=$$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o $(BINARY) ./cmd/agent

run: ## Run the agent locally with dev defaults
	$(GO) run ./cmd/agent run

test: ## Run unit tests
	$(GO) test -race -coverprofile=coverage.out ./...

lint: ## Run golangci-lint
	golangci-lint run ./...

vuln-scan: ## Run govulncheck
	@command -v govulncheck >/dev/null 2>&1 || $(GO) install golang.org/x/vuln/cmd/govulncheck@latest
	govulncheck ./...

ci: lint test vuln-scan ## Full CI check

proto: ## Compile protobufs (gRPC control plane shared with backend)
	@command -v protoc >/dev/null 2>&1 || { echo "protoc required"; exit 1; }
	protoc --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		../backend/proto/agent.proto

clean: ## Remove build artifacts
	rm -rf $(BIN_DIR) coverage.out
