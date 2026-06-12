# pgBelayCrew root Makefile.
# Orchestrates the full project lifecycle:
#   - agent OS packages (deb / rpm / apk / archlinux / tar.gz × amd64+arm64)
#   - container images (backend / ui / agent), local or multi-arch+push
#   - validation environment (compose stack + helper scripts)
#   - per-module shortcuts (build / test / lint / dev)
#
# Run `make help` (or just `make`) for a summary.

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c

ROOT_DIR       := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
AGENT_DIR      := $(ROOT_DIR)/modules/agent
BACKEND_DIR    := $(ROOT_DIR)/modules/backend
UI_DIR         := $(ROOT_DIR)/modules/ui
VALIDATION_DIR := $(ROOT_DIR)/validation

# All three modules carry the same VERSION (kept in sync by scripts/bump-version.sh).
VERSION    := $(shell tr -d '[:space:]' < $(AGENT_DIR)/VERSION 2>/dev/null || echo dev)
COMMIT     := $(shell git -C $(ROOT_DIR) rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# Image registry / tag — override per environment, e.g.
#   make image-backend REGISTRY=ghcr.io/myorg TAG=v1.2.3
REGISTRY  ?= ghcr.io/pgbelaycrew
TAG       ?= $(VERSION)
PLATFORMS ?= linux/amd64,linux/arm64

DOCKER  ?= docker
COMPOSE ?= docker compose
NPM     ?= npm

BACKEND_IMG := $(REGISTRY)/console
UI_IMG      := $(REGISTRY)/ui
AGENT_IMG   := $(REGISTRY)/agent

DOCKER_BUILD_ARGS := \
    --build-arg VERSION=$(VERSION) \
    --build-arg COMMIT=$(COMMIT) \
    --build-arg BUILD_DATE=$(BUILD_DATE)

VALIDATION_COMPOSE             := $(COMPOSE) -f $(VALIDATION_DIR)/docker-compose.yml --project-directory $(VALIDATION_DIR)
VALIDATION_DESTRUCTIVE_COMPOSE := $(COMPOSE) \
                                  -f $(VALIDATION_DIR)/docker-compose.yml \
                                  -f $(VALIDATION_DIR)/docker-compose.destructive.yml \
                                  --project-directory $(VALIDATION_DIR)

.DEFAULT_GOAL := help

# -----------------------------------------------------------------------------
##@ Meta

.PHONY: help version bump-version
help: ## Show this help
	@awk 'BEGIN {FS = ":.*?## "} \
	      /^##@/ {printf "\n\033[1;33m%s\033[0m\n", substr($$0, 5); next} \
	      /^[a-zA-Z0-9_.-]+:.*?## / {printf "  \033[36m%-26s\033[0m %s\n", $$1, $$2}' \
	     $(MAKEFILE_LIST)

version: ## Print resolved version, commit, build date, registry/tag
	@echo "VERSION=$(VERSION)"
	@echo "COMMIT=$(COMMIT)"
	@echo "BUILD_DATE=$(BUILD_DATE)"
	@echo "REGISTRY=$(REGISTRY)"
	@echo "TAG=$(TAG)"
	@echo "PLATFORMS=$(PLATFORMS)"

bump-version: ## Bump VERSION in every module to YY.MM.<short-sha>
	@$(ROOT_DIR)/scripts/bump-version.sh

##@ Packages (agent: deb / rpm / apk / archlinux / tar.gz, amd64+arm64)

BUILD_DEB := $(AGENT_DIR)/packaging/build-deb.sh

# WAL-G bundle: override version via `make packages-bundle WALG_VERSION=v3.0.5`.
# WALG_VERSION is forwarded to build-deb.sh as the --walg-version flag.
WALG_VERSION ?=
WALG_VERSION_FLAG := $(if $(WALG_VERSION),--walg-version $(WALG_VERSION),)

.PHONY: packages packages-deb packages-rpm packages-apk packages-archlinux packages-tgz packages-amd64 packages-arm64 \
        packages-bundle packages-bundle-deb packages-bundle-rpm packages-bundle-apk packages-bundle-archlinux packages-bundle-tgz
packages: ## Build all agent packages (deb+rpm+apk+archlinux+tgz × amd64+arm64)
	@$(BUILD_DEB)

packages-deb: ## Agent .deb only (amd64+arm64)
	@$(BUILD_DEB) --formats deb

packages-rpm: ## Agent .rpm only (amd64+arm64)
	@$(BUILD_DEB) --formats rpm

packages-apk: ## Agent .apk only (amd64+arm64)
	@$(BUILD_DEB) --formats apk

packages-archlinux: ## Agent .pkg.tar.zst only (amd64+arm64)
	@$(BUILD_DEB) --formats archlinux

packages-tgz: ## Agent .tar.gz only (amd64+arm64)
	@$(BUILD_DEB) --formats tgz

packages-amd64: ## All formats, amd64 only
	@$(BUILD_DEB) --arch amd64

packages-arm64: ## All formats, arm64 only
	@$(BUILD_DEB) --arch arm64

# Bundled variants: build pgbelaycrew-agent-bundle.* with wal-g shipped at /usr/bin/wal-g
packages-bundle: ## All bundle packages with WAL-G included (pgbelaycrew-agent-bundle.*)
	@$(BUILD_DEB) --with-walg $(WALG_VERSION_FLAG)

packages-bundle-deb: ## Bundle .deb only (with WAL-G, amd64+arm64)
	@$(BUILD_DEB) --with-walg --formats deb $(WALG_VERSION_FLAG)

packages-bundle-rpm: ## Bundle .rpm only (with WAL-G, amd64+arm64)
	@$(BUILD_DEB) --with-walg --formats rpm $(WALG_VERSION_FLAG)

packages-bundle-apk: ## Bundle .apk only (with WAL-G, amd64+arm64)
	@$(BUILD_DEB) --with-walg --formats apk $(WALG_VERSION_FLAG)

packages-bundle-archlinux: ## Bundle .pkg.tar.zst only (with WAL-G, amd64+arm64)
	@$(BUILD_DEB) --with-walg --formats archlinux $(WALG_VERSION_FLAG)

packages-bundle-tgz: ## Bundle .tar.gz only (with WAL-G, amd64+arm64)
	@$(BUILD_DEB) --with-walg --formats tgz $(WALG_VERSION_FLAG)

##@ Container images

# Local single-arch builds load into the host engine (`docker build`).
# Multi-arch builds use `docker buildx --push` since buildx cannot load
# a multi-arch manifest into the local engine.

.PHONY: images images-push image-backend image-ui image-agent \
        image-backend-push image-ui-push image-agent-push

images: image-backend image-ui image-agent ## Build all images for host arch

images-push: image-backend-push image-ui-push image-agent-push ## Build + push multi-arch (amd64+arm64) for all images

image-backend: ## Build console image for host arch
	$(DOCKER) build $(DOCKER_BUILD_ARGS) \
	    -t $(BACKEND_IMG):$(TAG) -t $(BACKEND_IMG):latest \
	    -f $(BACKEND_DIR)/deploy/Dockerfile $(BACKEND_DIR)

image-ui: ## Build UI image for host arch
	$(DOCKER) build $(DOCKER_BUILD_ARGS) \
	    -t $(UI_IMG):$(TAG) -t $(UI_IMG):latest \
	    -f $(UI_DIR)/Dockerfile $(UI_DIR)

image-agent: ## Build agent image for host arch
	$(DOCKER) build $(DOCKER_BUILD_ARGS) \
	    -t $(AGENT_IMG):$(TAG) -t $(AGENT_IMG):latest \
	    -f $(AGENT_DIR)/packaging/Dockerfile $(AGENT_DIR)

image-backend-push: ## Build + push multi-arch console image
	$(DOCKER) buildx build --platform $(PLATFORMS) --push $(DOCKER_BUILD_ARGS) \
	    -t $(BACKEND_IMG):$(TAG) -t $(BACKEND_IMG):latest \
	    -f $(BACKEND_DIR)/deploy/Dockerfile $(BACKEND_DIR)

image-ui-push: ## Build + push multi-arch UI image
	$(DOCKER) buildx build --platform $(PLATFORMS) --push $(DOCKER_BUILD_ARGS) \
	    -t $(UI_IMG):$(TAG) -t $(UI_IMG):latest \
	    -f $(UI_DIR)/Dockerfile $(UI_DIR)

image-agent-push: ## Build + push multi-arch agent image
	$(DOCKER) buildx build --platform $(PLATFORMS) --push $(DOCKER_BUILD_ARGS) \
	    -t $(AGENT_IMG):$(TAG) -t $(AGENT_IMG):latest \
	    -f $(AGENT_DIR)/packaging/Dockerfile $(AGENT_DIR)

##@ Validation environment

.PHONY: validation-bootstrap \
        validation-up validation-down validation-restart \
        validation-logs validation-ps \
        validation-reset validation-redeploy \
        validation-seed validation-seed-bulk validation-seed-restore \
        validation-enroll validation-smoke validation-destructive

validation-bootstrap: ## Provision validation env (.env)
	@$(VALIDATION_DIR)/scripts/bootstrap.sh

validation-up: ## Start validation stack (compose up -d)
	$(VALIDATION_COMPOSE) up -d

validation-down: ## Stop validation stack (volumes preserved)
	$(VALIDATION_COMPOSE) down

validation-restart: validation-down validation-up ## Restart validation stack

validation-logs: ## Tail validation logs (svc=<service> to filter)
	$(VALIDATION_COMPOSE) logs -f --tail=200 $(svc)

validation-ps: ## Show validation stack status
	$(VALIDATION_COMPOSE) ps

validation-reset: ## Tear down stack and wipe PKI/volumes
	@$(VALIDATION_DIR)/scripts/reset.sh

validation-redeploy: ## Rebuild + redeploy services in the validation stack
	@$(VALIDATION_DIR)/scripts/redeploy.sh

validation-seed: ## Seed baseline workload data
	@$(VALIDATION_DIR)/scripts/seed-data.sh

validation-seed-bulk: ## Seed bulk workload data
	@$(VALIDATION_DIR)/scripts/seed-bulk-data.sh

validation-seed-restore: ## Seed restore-workload scenario
	@$(VALIDATION_DIR)/scripts/seed-restore-workload.sh

validation-enroll: ## Enroll validation agents against the console
	@$(VALIDATION_DIR)/scripts/enroll-agents.sh

validation-smoke: ## Run validation smoke tests
	@$(VALIDATION_DIR)/scripts/smoke.sh

validation-destructive: ## Run destructive scenarios (compose with override)
	@$(VALIDATION_DIR)/scripts/destructive-runner.sh

##@ Module shortcuts

.PHONY: backend-build backend-test backend-ci backend-run \
        ui-install ui-build ui-test ui-lint ui-dev \
        agent-build agent-test agent-ci

backend-build: ## Build console binary
	$(MAKE) -C $(BACKEND_DIR) build

backend-test: ## Run backend unit tests
	$(MAKE) -C $(BACKEND_DIR) test

backend-ci: ## Backend full CI (lint, test, vuln, openapi)
	$(MAKE) -C $(BACKEND_DIR) ci

backend-run: ## Run console with dev defaults
	$(MAKE) -C $(BACKEND_DIR) run

ui-install: ## Install UI deps (npm ci)
	cd $(UI_DIR) && $(NPM) ci

ui-build: ## Build UI (production, strict mock-gate)
	cd $(UI_DIR) && $(NPM) run build:prod

ui-test: ## UI unit tests
	cd $(UI_DIR) && $(NPM) test

ui-lint: ## UI lint (eslint + prettier)
	cd $(UI_DIR) && $(NPM) run lint

ui-dev: ## UI dev server (vite)
	cd $(UI_DIR) && $(NPM) run dev

agent-build: ## Build agent binary (host)
	$(MAKE) -C $(AGENT_DIR) build

agent-test: ## Agent unit tests
	$(MAKE) -C $(AGENT_DIR) test

agent-ci: ## Agent full CI
	$(MAKE) -C $(AGENT_DIR) ci

##@ Aggregates

.PHONY: release release-push test ci clean

release: packages images ## Local release: all packages + all images (host arch)

release-push: packages images-push ## Full release: packages + multi-arch image push

test: backend-test ui-test agent-test ## All unit tests

ci: backend-ci agent-ci ## Module CI suites (backend + agent)

clean: ## Remove built artifacts (dist, bin, ui build, .svelte-kit)
	rm -rf $(AGENT_DIR)/dist $(AGENT_DIR)/bin
	rm -rf $(BACKEND_DIR)/bin
	rm -rf $(UI_DIR)/build $(UI_DIR)/.svelte-kit
