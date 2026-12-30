# Conduit Gateway Makefile

.PHONY: build houseplan build-prod build-full build-prod-full build-sre build-iot build-custom \
        run test test-full test-coverage clean deps format lint \
        install-deps install init dev health help \
        container-core container-full container-sre container-iot container-toolbox \
        container-run container-stop deploy-validate \
        vet vet-full test-race test-race-full staticcheck staticcheck-report fmt-check ci hooks leak-check

# Build configuration
BINARY_NAME=conduit
BUILD_DIR=bin
MAIN_PATH=./cmd/gateway

# Go configuration
# Conduit is one module. A go.work in a directory above the checkout that
# does not list it makes every go command here fail with "directory ... is
# contained in a module that is not one of the workspace modules", so the
# targets ignore workspaces. Outside make: GOWORK=off go test ./...
export GOWORK=off
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOGET=$(GOCMD) get
GOFMT=gofmt
GOLINT=golint
# Pinned staticcheck (2026.2). v0.8.x is the first line that reads Go 1.27
# export data; v0.7.0 fails on it with "export data version 5 is greater
# than maximum supported". GOTOOLCHAIN=local stops `go run` from silently
# downloading a newer toolchain. Bump this together with the go directive.
STATICCHECK_VERSION=v0.8.2
STATICCHECK=GOTOOLCHAIN=local $(GOCMD) run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)

# Version information
# A build is dirty when a tracked file that goes into it differs from HEAD.
# Some tracked paths never go into it and change on a live checkout: a
# running gateway rewrites .mcp.json in its claude-code working_dir (and
# puts it back when it stops), the issue tracker rewrites .beads/, and the
# coding agent's own settings live in .claude/. A build made beside a
# running gateway used to report "-dirty" for those alone. `git status`
# refreshes the index first, so a file that was only touched does not count
# either. A dirty build names the files (DIRTY_FILES) so the cause shows.
NOT_SOURCE := ':(exclude).mcp.json' ':(exclude).beads' ':(exclude).claude'
DIRTY_FILES := $(shell git status --porcelain --untracked-files=no -- . $(NOT_SOURCE) 2>/dev/null | cut -c4- | head -20)
GIT_DIRTY := $(if $(strip $(DIRTY_FILES)),true)
VERSION := $(shell git describe --tags --always)$(if $(GIT_DIRTY),-dirty)
GIT_COMMIT := $(shell git rev-parse --short HEAD)
GIT_TAG := $(shell git describe --tags --exact-match 2>/dev/null || echo "")
BUILD_DATE := $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')

# Build flags
LDFLAGS := -X 'conduit/internal/version.Version=$(VERSION)'
LDFLAGS += -X 'conduit/internal/version.GitCommit=$(GIT_COMMIT)'
LDFLAGS += -X 'conduit/internal/version.GitTag=$(GIT_TAG)'
LDFLAGS += -X 'conduit/internal/version.GitDirty=$(GIT_DIRTY)'
LDFLAGS += -X 'conduit/internal/version.BuildDate=$(BUILD_DATE)'

# Per-machine settings that should survive `git pull`, such as the optional
# tools this deployment is built with:  echo 'TOOLS := tailnet' > local.mk
# The file is not tracked.
-include local.mk

# Optional tools compiled into `make build`, `make build-prod`, `make run`
# and `make install`, e.g. TOOLS="tailnet" or TOOLS="datadog k8s tailnet".
# Empty builds the default binary.
TOOLS ?=
BUILD_TAGS = $(if $(strip $(TOOLS)),$(call tags_for,$(TOOLS)),)

# Default target
all: deps build

# Enable the leak-guard commit/push hooks in this clone. The repo is
# public; build and test depend on this so every working copy (including
# agent worktrees) has them without a separate setup step.
hooks:
	@if git rev-parse --git-dir >/dev/null 2>&1 && \
	   [ "$$(git config --get core.hooksPath)" != ".githooks" ]; then \
		git config core.hooksPath .githooks && \
		echo "Enabled leak-guard hooks (core.hooksPath=.githooks)"; \
	fi

# Scan the whole work tree for secrets and private denylist values
leak-check:
	python3 scripts/leak-guard.py --all

# Build the gateway binary
build: hooks
	@echo "Building $(BINARY_NAME)..."
	@echo "Version: $(VERSION)"
	@$(if $(GIT_DIRTY),echo "Dirty because these tracked files differ from HEAD: $(DIRTY_FILES)")
	@echo "Tags: $(if $(BUILD_TAGS),$(BUILD_TAGS),none (set TOOLS or local.mk to add optional tools))"
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME) $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME)"

# Polycam floor plans to a house plan (docs/house-plan.md)
houseplan:
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -o $(BUILD_DIR)/houseplan ./cmd/houseplan
	@echo "Built $(BUILD_DIR)/houseplan"

# Build with optimizations for production
build-prod:
	@echo "Building $(BINARY_NAME) for production..."
	@echo "Version: $(VERSION)"
	@$(if $(GIT_DIRTY),echo "Dirty because these tracked files differ from HEAD: $(DIRTY_FILES)")
	@echo "Tags: $(if $(BUILD_TAGS),$(BUILD_TAGS),none)"
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS) -s -w" -o $(BUILD_DIR)/$(BINARY_NAME) $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME)"

# =============================================================================
# Optional Tool Build Variants
# =============================================================================
# Build tags for optional tools
# "tailnet" is not a tool: with_tailnet compiles the embedded Tailscale
# listener (gateway/tailnet_tsnet.go). It is in this list so the full build,
# vet, race tests and staticcheck cover that file too.
OPTIONAL_TOOLS := datadog k8s pagerduty sre mqtt ssh unifi tailnet
SRE_TOOLS := datadog pagerduty sre
IOT_TOOLS := mqtt unifi

# Convert tool names to build tags: "datadog k8s" -> "with_datadog,with_k8s"
define tags_for
$(shell echo $(1) | tr ' ' '\n' | sed 's/^/with_/' | tr '\n' ',' | sed 's/,$$//')
endef

# Build with all optional tools included
build-full:
	@echo "Building $(BINARY_NAME) with all optional tools..."
	@echo "Tags: $(call tags_for,$(OPTIONAL_TOOLS))"
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(call tags_for,$(OPTIONAL_TOOLS))" -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME) $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME) (full)"

# Build production binary with all optional tools
build-prod-full:
	@echo "Building $(BINARY_NAME) for production with all optional tools..."
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(call tags_for,$(OPTIONAL_TOOLS))" -ldflags="$(LDFLAGS) -s -w" -o $(BUILD_DIR)/$(BINARY_NAME) $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME) (full, production)"

# Build SRE-focused variant (Datadog + PagerDuty + SRE)
build-sre:
	@echo "Building $(BINARY_NAME) with SRE tools..."
	@echo "Tags: $(call tags_for,$(SRE_TOOLS))"
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(call tags_for,$(SRE_TOOLS))" -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-sre $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME)-sre"

# Build IoT-focused variant (MQTT + UniFi)
build-iot:
	@echo "Building $(BINARY_NAME) with IoT tools..."
	@echo "Tags: $(call tags_for,$(IOT_TOOLS))"
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(call tags_for,$(IOT_TOOLS))" -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME)-iot $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME)-iot"

# Build with custom tools: make build-custom TOOLS="datadog mqtt"
build-custom:
	@echo "Building $(BINARY_NAME) with custom tools: $(TOOLS)..."
	@echo "Tags: $(call tags_for,$(TOOLS))"
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -buildvcs=false -tags "$(call tags_for,$(TOOLS))" -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME) $(MAIN_PATH)
	@echo "Built $(BUILD_DIR)/$(BINARY_NAME) (custom)"

# Run tests with all optional tools
test-full:
	@echo "Running tests with all optional tools..."
	$(GOTEST) -v -tags "$(call tags_for,$(OPTIONAL_TOOLS))" ./...

# --- CI targets (conduit-31jg.41); .github/workflows/ci.yml calls these ---

vet:
	$(GOCMD) vet ./...

vet-full:
	$(GOCMD) vet -tags "$(call tags_for,$(OPTIONAL_TOOLS))" ./...

test-race:
	$(GOTEST) -race -count=1 -timeout 20m ./...

test-race-full:
	$(GOTEST) -race -count=1 -timeout 20m -tags "$(call tags_for,$(OPTIONAL_TOOLS))" ./...

# Blocking staticcheck: checks configured in staticcheck.conf.
staticcheck:
	$(STATICCHECK) ./...
	$(STATICCHECK) -tags "$(call tags_for,$(OPTIONAL_TOOLS))" ./...

# Full default check set ignoring staticcheck.conf (move it aside first).
# Informational; staticcheck.conf currently disables nothing (conduit-31jg.72).
staticcheck-report:
	$(STATICCHECK) ./...

# Everything CI runs, locally.
ci: fmt-check build build-full vet vet-full staticcheck test-race test-race-full

# =============================================================================

# Install binary to $(BUILD_DIR) and manage service
install: build
	@echo "Installing Conduit..."
	@./install.sh

# Run the gateway with default config
run: build
	@echo "Starting gateway..."
	./$(BUILD_DIR)/$(BINARY_NAME) --config config.json --verbose

# Run with Telegram adapter enabled
run-telegram: build
	@echo "Starting gateway with Telegram..."
	@if [ -z "$$TELEGRAM_BOT_TOKEN" ]; then \
		echo "Error: TELEGRAM_BOT_TOKEN environment variable is required"; \
		exit 1; \
	fi
	./$(BUILD_DIR)/$(BINARY_NAME) --config config.telegram.json --verbose

# Run tests
test: hooks
	@echo "Running tests..."
	$(GOTEST) -v ./...

# Run tests with coverage
test-coverage:
	@echo "Running tests with coverage..."
	$(GOTEST) -v -coverprofile=coverage.out ./...
	$(GOCMD) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

# Clean build artifacts
clean:
	@echo "Cleaning..."
	$(GOCLEAN)
	rm -rf $(BUILD_DIR)
	rm -f coverage.out coverage.html
	rm -f conduit.db *.db

# Download Go dependencies.
# No `go get ./...` or `go mod tidy` here: both resolve imports inside
# tag-gated files too and would rewrite go.mod/go.sum. This target
# only fetches what the module files already pin; run `go mod tidy`
# by hand when dependencies intentionally change.
deps:
	@echo "Downloading Go dependencies..."
	$(GOCMD) mod download
	$(GOCMD) mod verify

# Install all dependencies
install-deps: deps

# Format Go code
format:
	@echo "Formatting Go code..."
	$(GOFMT) -w .
	go mod tidy

# Fail if any Go file in the repo is not gofmt-clean (CI gate; conduit-31jg.72).
fmt-check:
	@unformatted=$$($(GOFMT) -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "These files are not gofmt-clean (run: make format):"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

# Lint Go code (requires golint: go install golang.org/x/lint/golint@latest)
lint:
	@echo "Linting Go code..."
	golint ./...
	go vet ./...

# Initialize workspace directory with starter templates
init-workspace:
	@echo "Creating workspace directory..."
	@mkdir -p workspace
	@for f in configs/workspace-templates/*.md; do \
		name=$$(basename $$f); \
		if [ ! -f "workspace/$$name" ]; then \
			cp "$$f" "workspace/$$name"; \
			echo "  Created workspace/$$name"; \
		else \
			echo "  Skipped workspace/$$name (already exists)"; \
		fi; \
	done
	@echo "Workspace ready at ./workspace"

# Create example config if it doesn't exist
init-config:
	@if [ ! -f config.json ]; then \
		echo "Creating config.json from example..."; \
		cp configs/examples/config.example.json config.json; \
		chmod 600 config.json; \
		echo "Edit config.json with your API keys"; \
	else \
		echo "config.json already exists"; \
	fi

# Full initialization for new setup
init: hooks deps init-workspace init-config
	@echo ""
	@echo "Conduit Gateway initialized!"
	@echo ""
	@echo "Next steps:"
	@echo "1. Edit config.json with your API keys"
	@echo "2. Run 'make run' to start the gateway"
	@echo ""

# Development mode with auto-restart (requires 'air' tool)
dev:
	@if command -v air > /dev/null; then \
		echo "Starting development mode with auto-restart..."; \
		air; \
	else \
		echo "Install 'air' for auto-restart: go install github.com/cosmtrek/air@latest"; \
		echo "Falling back to single run..."; \
		make run; \
	fi

# =============================================================================
# Container Build Targets (podman by default; CONTAINER_ENGINE=docker works)
# =============================================================================
CONTAINER_IMAGE ?= conduit
CONTAINER_ENGINE ?= podman
# podman builds OCI images by default, which drop the HEALTHCHECK; the
# docker format keeps it.
CONTAINER_FORMAT_FLAG := $(if $(filter podman,$(notdir $(CONTAINER_ENGINE))),--format docker,)
CONTAINER_BUILD = $(CONTAINER_ENGINE) build $(CONTAINER_FORMAT_FLAG) -f Containerfile \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg GIT_TAG=$(GIT_TAG) \
		--build-arg BUILD_DATE=$(BUILD_DATE)
# container-run: which tag to run, the host port, and an env file with the
# config's secrets (deploy/conduit.env.example).
CONTAINER_TAG ?= core
CONTAINER_PORT ?= 18789
CONTAINER_ENV_FILE ?= deploy/conduit.env

container-core:
	@echo "Building core container image..."
	$(CONTAINER_BUILD) -t $(CONTAINER_IMAGE):core .

container-full:
	@echo "Building full container image (all optional tools)..."
	$(CONTAINER_BUILD) --build-arg BUILD_TAGS="$(call tags_for,$(OPTIONAL_TOOLS))" \
		-t $(CONTAINER_IMAGE):full .

container-sre:
	@echo "Building SRE container image (Datadog+PagerDuty+SRE)..."
	$(CONTAINER_BUILD) --build-arg BUILD_TAGS="$(call tags_for,$(SRE_TOOLS))" \
		-t $(CONTAINER_IMAGE):sre .

container-iot:
	@echo "Building IoT container image (MQTT+UniFi)..."
	$(CONTAINER_BUILD) --build-arg BUILD_TAGS="$(call tags_for,$(IOT_TOOLS))" \
		-t $(CONTAINER_IMAGE):iot .

container-toolbox:
	@echo "Building toolbox container image (all optional tools + bash, git, ssh, python3, ...)..."
	$(CONTAINER_BUILD) --target toolbox --build-arg BUILD_TAGS="$(call tags_for,$(OPTIONAL_TOOLS))" \
		-t $(CONTAINER_IMAGE):toolbox .

# Run a locally built image the way deploy/compose.yaml does (named volumes,
# loopback port, read-only root). Stop with `make container-stop`.
container-run:
	@test -f $(CONTAINER_ENV_FILE) || { echo "$(CONTAINER_ENV_FILE) missing: cp deploy/conduit.env.example $(CONTAINER_ENV_FILE)"; exit 1; }
	$(CONTAINER_ENGINE) run -d --name conduit-local \
		--env-file $(CONTAINER_ENV_FILE) \
		-p 127.0.0.1:$(CONTAINER_PORT):18789 \
		-v conduit-local-data:/data -v conduit-local-workspace:/workspace \
		--read-only --tmpfs /tmp:mode=1777 \
		--cap-drop ALL --security-opt no-new-privileges \
		--stop-timeout 30 \
		$(CONTAINER_IMAGE):$(CONTAINER_TAG)
	@echo "Waiting for /health on 127.0.0.1:$(CONTAINER_PORT)..."
	@for i in $$(seq 1 30); do curl -fsS http://127.0.0.1:$(CONTAINER_PORT)/health && echo && exit 0; sleep 1; done; \
		$(CONTAINER_ENGINE) logs conduit-local | tail -30; exit 1

container-stop:
	-$(CONTAINER_ENGINE) stop conduit-local
	-$(CONTAINER_ENGINE) rm conduit-local

# Offline checks of the deployment manifests: kustomize renders, the Compose
# file parses. CI (container.yml) also runs kubeconform and Quadlet.
deploy-validate:
	kubectl kustomize deploy/kubernetes/base > /dev/null
	kubectl kustomize deploy/kubernetes/overlays/example > /dev/null
	@tmp=$$(mktemp -d) && cp deploy/compose.yaml "$$tmp/" && cp deploy/conduit.env.example "$$tmp/conduit.env" && \
		docker compose -f "$$tmp/compose.yaml" config -q && rm -rf "$$tmp" && echo "deploy manifests OK"

# Quick health check
health:
	@echo "Checking gateway health..."
	@if curl -s http://localhost:18789/health > /dev/null; then \
		echo "Gateway is running ✓"; \
	else \
		echo "Gateway is not responding ✗"; \
	fi

# Show help
help:
	@echo "Conduit Gateway - Available commands:"
	@echo ""
	@echo "Build Commands:"
	@echo "  make build           Build core binary (minimal, no optional tools)"
	@echo "  make build-prod      Build optimized core binary for production"
	@echo "  make build-full      Build with all optional tools included"
	@echo "  make build-prod-full Build production binary with all optional tools"
	@echo "  make build-sre       Build with SRE tools (Datadog+PagerDuty+SRE)"
	@echo "  make build-iot       Build with IoT tools (MQTT+UniFi)"
	@echo "  make build-custom    Build with custom tools: TOOLS=\"datadog mqtt\""
	@echo "  TOOLS=\"tailnet\"      Also honored by build, build-prod, run and install; put it in local.mk to keep it"
	@echo ""
	@echo "Run & Test:"
	@echo "  make run             Build and run the gateway"
	@echo "  make test            Run core tests"
	@echo "  make test-full       Run tests with all optional tools"
	@echo "  make test-coverage   Run tests with coverage report"
	@echo "  make test-race       Run tests with the race detector"
	@echo "  make ci              Run everything CI runs (gofmt, vet, staticcheck, race, all tags)"
	@echo "  make fmt-check       Fail if any Go file is not gofmt-clean"
	@echo "  make dev             Development mode with auto-restart"
	@echo "  make health          Check if gateway is running"
	@echo ""
	@echo "Setup & Maintenance:"
	@echo "  make install         Build and install via install.sh"
	@echo "  make deps            Download Go dependencies"
	@echo "  make init            Full initialization for new setup"
	@echo "  make clean           Clean build artifacts"
	@echo "  make format          Format Go code"
	@echo "  make lint            Lint Go code"
	@echo ""
	@echo "Container Builds (CONTAINER_ENGINE=podman|docker, default podman):"
	@echo "  make container-core     Build core container image"
	@echo "  make container-full     Build container with all optional tools"
	@echo "  make container-sre      Build container with SRE tools"
	@echo "  make container-iot      Build container with IoT tools"
	@echo "  make container-toolbox  Build full tools + shell toolbox (bash, git, ssh, python3)"
	@echo "  make container-run      Run CONTAINER_TAG (default core) like deploy/compose.yaml"
	@echo "  make container-stop     Stop and remove the container-run container"
	@echo "  make deploy-validate    Render the Kubernetes base and parse the Compose file"
	@echo ""
	@echo "Optional Tools (build tags):"
	@echo "  datadog, k8s, pagerduty, sre, mqtt, ssh, unifi"
	@echo ""
	@echo "Environment variables:"
	@echo "  ANTHROPIC_API_KEY   Your Anthropic API key"
	@echo "  TELEGRAM_BOT_TOKEN  Your Telegram bot token"
	@echo ""