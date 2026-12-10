# OCFP CLI Go Implementation Makefile
# github.com/fivetwenty-io/ocfp-cli

# Colors for terminal output
GREEN  := \033[1;32m
YELLOW := \033[1;33m
BLUE   := \033[1;34m
CYAN   := \033[1;36m
WHITE  := \033[1;37m
RED    := \033[1;31m
MAGENTA:= \033[1;35m
RESET  := \033[0m

# Default target - show help
.DEFAULT_GOAL := help

# Variables
BINARY_NAME := ocfp
GIT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "unknown")
GIT_SHA := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev/$(GIT_BRANCH)/$(GIT_SHA)")
BUILD_TIME := $(shell date -u '+%Y-%m-%d_%H:%M:%S')
GO_VERSION := $(shell go version | cut -d' ' -f3)
GO_FILES := $(shell find . -name '*.go' -type f -not -path "./vendor/*")

# Build variables
MAIN_PATH := cmd/ocfp/main.go
BUILD_DIR := build
DIST_DIR := dist
COVERAGE_DIR := coverage

# GOPATH: honor an inherited environment value; fall back to `go env GOPATH`
# so install-local's stray-binary check works even in shells that never
# exported GOPATH explicitly (the common case with modern Go toolchains).
GOPATH ?= $(shell go env GOPATH)

# Docker variables
DOCKER_IMAGE := ocfp-cli
DOCKER_TAG := latest
DEV_CONTAINER := ocfp-dev

# stamp_ldflags is the standard set of linker flags, which stamps the
# version given as its argument along with the build time, the commit,
# and the Go version.
stamp_ldflags = -ldflags "\
	-s -w \
	-X github.com/fivetwenty-io/ocfp-cli/internal/version.Version=$(1) \
	-X github.com/fivetwenty-io/ocfp-cli/internal/version.BuildTime=$(BUILD_TIME) \
	-X github.com/fivetwenty-io/ocfp-cli/internal/version.GitCommit=$(GIT_SHA) \
	-X github.com/fivetwenty-io/ocfp-cli/internal/version.GoVersion=$(GO_VERSION)"

# LDFLAGS for version info and optimization
LDFLAGS := $(call stamp_ldflags,$(VERSION))

# The lab binary trusts the public RFC 8032 test root in place of the
# shipped signing roots, for a lab whose releases are signed with it. It
# is built with -buildvcs=false, so Go stamps "(devel)" as its module
# version, which is never a release version, even on a tagged commit.
# It is built from the main package's path, because a build from a file
# list records no module version at all, which the release check takes
# for a release. Its stamped version carries +testroots, so it never
# reads as a release either, and scripts/ci/check-no-testroots.sh
# refuses it as a release.
LAB_BINARY := $(BUILD_DIR)/$(BINARY_NAME)-linux-amd64-lab
LAB_MAIN_PACKAGE := ./cmd/ocfp
LAB_LDFLAGS := $(call stamp_ldflags,$(VERSION)+testroots)

##@ General

.PHONY: help
help: ## Display this help message
	@echo "$(BLUE)OCFP CLI Makefile$(RESET)"
	@echo ""
	@awk 'BEGIN {FS = ":.*##"; printf "Usage:\n  make $(CYAN)<target>$(RESET)\n"} /^[a-zA-Z_-]+:.*?##/ { printf "  $(CYAN)%-20s$(RESET) %s\n", $$1, $$2 } /^##@/ { printf "\n$(YELLOW)%s$(RESET)\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Build

.PHONY: build
build: ## Build macOS ARM64 and Linux AMD64 binaries
	@echo "$(GREEN)Building $(BINARY_NAME)...$(RESET)"
	@mkdir -p $(BUILD_DIR)

	@echo "$(WHITE)  Building macOS ARM64...$(RESET)"
	@GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64 $(MAIN_PATH)

	@echo "$(WHITE)  Building Linux AMD64...$(RESET)"
	@GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-linux-amd64 $(MAIN_PATH)

	@echo "$(GREEN)✓ Build complete:$(RESET)"
	@echo "$(WHITE)  - $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64$(RESET)"
	@echo "$(WHITE)  - $(BUILD_DIR)/$(BINARY_NAME)-linux-amd64$(RESET)"

.PHONY: build-linux
build-linux: ## Build Linux binary (amd64)
	@echo "$(GREEN)Building $(BINARY_NAME) for Linux amd64...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	@GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-linux-amd64 $(MAIN_PATH)
	@echo "$(GREEN)✓ Linux build complete$(RESET)"

.PHONY: build-lab
build-lab: ## Build the Linux amd64 lab binary, which trusts the public test root
	@echo "$(GREEN)Building the $(BINARY_NAME) lab binary for Linux amd64...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	@GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -buildvcs=false -tags ocfp_testroots $(LAB_LDFLAGS) -o $(LAB_BINARY) $(LAB_MAIN_PACKAGE)
	@echo "$(GREEN)✓ Lab build complete: $(LAB_BINARY)$(RESET)"

.PHONY: build-windows
build-windows: ## Build Windows binary (amd64)
	@echo "$(GREEN)Building $(BINARY_NAME) for Windows amd64...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	@GOOS=windows GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-windows-amd64.exe $(MAIN_PATH)
	@echo "$(GREEN)✓ Windows build complete$(RESET)"

.PHONY: build-macos
build-macos: ## Build macOS binary (universal)
	@echo "$(GREEN)Building $(BINARY_NAME) for macOS (universal)...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	@GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-darwin-amd64 $(MAIN_PATH)
	@GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64 $(MAIN_PATH)
	@lipo -create -output $(BUILD_DIR)/$(BINARY_NAME)-darwin-universal \
		$(BUILD_DIR)/$(BINARY_NAME)-darwin-amd64 \
		$(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64
	@rm $(BUILD_DIR)/$(BINARY_NAME)-darwin-amd64 $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64
	@echo "$(GREEN)✓ macOS universal build complete$(RESET)"

.PHONY: build-all
build-all: build-linux build-windows build-macos ## Build binaries for all platforms
	@echo "$(GREEN)✓ All platform builds complete$(RESET)"

.PHONY: install
install: build ## Install binary to GOPATH
	@echo "$(GREEN)Installing $(BINARY_NAME)...$(RESET)"
	@go install $(LDFLAGS) $(MAIN_PATH)
	@echo "$(GREEN)✓ Installed to $(GOPATH)/bin/$(BINARY_NAME)$(RESET)"

# install-local is the only supported local dev install path. It builds a
# single, fully version-stamped darwin-arm64 binary and points exactly one
# symlink ($(HOME)/bin/$(BINARY_NAME)) at it, so `ocfp --version` always
# reflects what you just built and there is never more than one binary a
# developer could accidentally be running. This directly fixes the failure
# class recorded in the artifacts-tls-internal-ca incident: a stale
# `~/bin/ocfp-darwin-arm64` (built weeks earlier) shadowed the current build
# and produced a confusing runtime error instead of the expected behavior.
.PHONY: install-local
install-local: ## Build darwin-arm64 (stamped) and symlink to $(HOME)/bin/ocfp — the only supported local dev install path
	@echo "$(GREEN)Installing $(BINARY_NAME) to $(HOME)/bin (local dev)...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	@GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64 $(MAIN_PATH)
	@mkdir -p "$(HOME)/bin"
	@target="$(CURDIR)/$(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64"; \
	linkname="$(HOME)/bin/$(BINARY_NAME)"; \
	tmplink=$$(mktemp -u "$$linkname.XXXXXX") || exit 1; \
	ln -sfn "$$target" "$$tmplink" && mv -f "$$tmplink" "$$linkname"; \
	echo "$(GREEN)✓ $$linkname -> $$target$(RESET)"
	@printf '%s\n%s\n' "$(HOME)/bin" "$(GOPATH)/bin" | sort -u | while IFS= read -r dir; do \
		[ -n "$$dir" ] || continue; \
		[ -d "$$dir" ] || continue; \
		stray=$$(find "$$dir" -maxdepth 1 -name '$(BINARY_NAME)*' -not -name '$(BINARY_NAME)' 2>/dev/null); \
		if [ -n "$$stray" ]; then \
			echo "$(YELLOW)⚠ other $(BINARY_NAME)* executables found in $$dir besides the $(BINARY_NAME) symlink — remove them to avoid running a stale binary:$(RESET)"; \
			echo "$$stray" | sed 's/^/    /'; \
		fi; \
	done
	@echo "$(WHITE)  install-local is the only supported local install path; avoid 'make install' or a bare 'go build' for day-to-day dev use$(RESET)"

.PHONY: run
run: build ## Build and run the application
	@echo "$(GREEN)Running $(BINARY_NAME)...$(RESET)"
	@$(BUILD_DIR)/$(BINARY_NAME) $(ARGS)

##@ Testing

.PHONY: test
test: test-unit test-integration test-plugins ## Run all tests
	@echo "$(GREEN)✓ All tests complete$(RESET)"

.PHONY: test-unit
test-unit: ## Run unit tests with coverage
	@echo "$(GREEN)Running unit tests...$(RESET)"
	@mkdir -p $(COVERAGE_DIR)
	@go test -v -race -coverprofile=$(COVERAGE_DIR)/unit.out -covermode=atomic ./internal/...
	@echo "$(GREEN)✓ Unit tests complete$(RESET)"

.PHONY: test-integration
test-integration: ## Run integration tests
	@echo "$(GREEN)Running integration tests...$(RESET)"
	@go test -v -race -tags=integration ./tests/integration/...
	@echo "$(GREEN)✓ Integration tests complete$(RESET)"

.PHONY: test-plugins
test-plugins: ## Run plugin tests
	@echo "$(GREEN)Running plugin tests...$(RESET)"
	@if [ -d pkg/plugins ]; then \
		go test -v -race ./pkg/plugins/...; \
	else \
		echo "$(YELLOW)⚠ pkg/plugins/ not found, skipping plugin tests$(RESET)"; \
	fi
	@echo "$(GREEN)✓ Plugin tests complete$(RESET)"

.PHONY: test-short
test-short: ## Run tests in short mode
	@echo "$(GREEN)Running short tests...$(RESET)"
	@go test -short $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Short tests complete$(RESET)"

.PHONY: test-race
test-race: ## Run tests with race detector
	@echo "$(GREEN)Running tests with race detector...$(RESET)"
	@go test -race -v $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Race condition tests complete$(RESET)"

.PHONY: test-all
test-all: test coverage test-race ## Run all tests with coverage and race detection
	@echo "$(GREEN)✓ All tests and coverage complete$(RESET)"

.PHONY: coverage
coverage: ## Generate test coverage report
	@echo "$(GREEN)Generating coverage report...$(RESET)"
	@mkdir -p $(COVERAGE_DIR)
	@go test -coverprofile=$(COVERAGE_DIR)/coverage.out $(shell go list ./... | grep -v vendor | grep -v tmp)
	@go tool cover -func=$(COVERAGE_DIR)/coverage.out
	@echo "$(GREEN)✓ Coverage report generated$(RESET)"

.PHONY: coverage-html
coverage-html: coverage ## Generate and open HTML coverage report
	@echo "$(GREEN)Opening HTML coverage report...$(RESET)"
	@go tool cover -html=$(COVERAGE_DIR)/coverage.out -o $(COVERAGE_DIR)/coverage.html
	@echo "$(GREEN)✓ Coverage report: $(COVERAGE_DIR)/coverage.html$(RESET)"

.PHONY: bench
bench: ## Run benchmarks
	@echo "$(GREEN)Running benchmarks...$(RESET)"
	@go test -bench=. -benchmem ./...
	@echo "$(GREEN)✓ Benchmarks complete$(RESET)"

##@ CI

# Everything below mirrors .github/workflows/ci.yml job for job. Steps that
# are more than a one-liner live in scripts/ci/, which both ci.yml and these
# targets call, so the two cannot drift apart.

# The one place the golangci-lint version is set; ci.yml reads the same file.
GOLANGCI_LINT_VERSION = $(shell tr -d '[:space:]' < .golangci-version)
GOLANGCI_LINT_BIN := $(CURDIR)/.bin/golangci-lint
# Keep lint and security package loading on the build toolchain.
# ci.yml and scripts/ci/security-scan.sh read the same file.
LINT_GOTOOLCHAIN = $(shell tr -d '[:space:]' < .lint-gotoolchain)
HOST_BINARY = dist/ocfp-$(shell go env GOOS)-$(shell go env GOARCH)

# Mirrors the GOFLAGS cap in ci.yml, which bounds compiler parallelism.
# `make preflight` warns when ci.yml's value differs from this one.
PREFLIGHT_GOFLAGS := -p=4
CI_GOFLAGS = $(shell sed -n 's/^[[:space:]]*GOFLAGS:[[:space:]]*//p' .github/workflows/ci.yml | head -n 1)

# The prebuilt release binary CI uses, not a local `go install` build; the
# script skips the download when .bin already holds exactly this version.
$(GOLANGCI_LINT_BIN): .golangci-version
	@bash scripts/ci/install-golangci-lint.sh .golangci-version $(CURDIR)/.bin
	@touch $@

.PHONY: test-scripts
test-scripts: ## Run the shell script tests (scripts/ci/tests)
	@echo "$(GREEN)Running script tests...$(RESET)"
	@bash scripts/ci/tests/run.sh
	@echo "$(GREEN)✓ Script tests complete$(RESET)"

.PHONY: hooks
hooks: ## Enable the hooks in .githooks (name check on commits and pushes, preflight on pushes to main and tags)
	@git config core.hooksPath .githooks
	@echo "$(GREEN)✓ core.hooksPath set to .githooks$(RESET)"

.PHONY: preflight
preflight: ## Run every CI check locally (lint, test, build, integration, security)
	@bash scripts/ci/check-go-version.sh
	@[ "$(CI_GOFLAGS)" = "$(PREFLIGHT_GOFLAGS)" ] || echo "WARNING: preflight uses GOFLAGS '$(PREFLIGHT_GOFLAGS)' but ci.yml sets '$(CI_GOFLAGS)'" >&2
	@$(MAKE) --no-print-directory preflight-lint && \
		$(MAKE) --no-print-directory preflight-test && \
		$(MAKE) --no-print-directory preflight-build && \
		$(MAKE) --no-print-directory preflight-integration && \
		$(MAKE) --no-print-directory preflight-security
	@echo "$(GREEN)✓ Preflight passed$(RESET)"

# CI runs these jobs as a chain, not a fan-out: a wide fan-out OOM-killed the
# runners. The recipe above runs each one in its own sub-make joined with
# &&, so they stay in order and stop at the first failure even under
# `make -j`.
.PHONY: preflight-lint preflight-test preflight-build preflight-integration preflight-security
preflight-lint: $(GOLANGCI_LINT_BIN) ## CI Lint job: gofmt, go vet, golangci-lint
	@echo "$(GREEN)[preflight] Lint$(RESET)"
	@bash scripts/ci/check-gofmt.sh
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" go vet ./...
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" GOTOOLCHAIN="$(LINT_GOTOOLCHAIN)" $(GOLANGCI_LINT_BIN) run

preflight-test: test-scripts ## CI Test job (plus the script tests)
	@echo "$(GREEN)[preflight] Test$(RESET)"
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" go mod download
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" bash scripts/ci/check-test-isolation.sh
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" go test -race -timeout 25m -coverprofile=coverage.txt -covermode=atomic ./...

preflight-build: ## CI Build job: cross-compile every target
	@echo "$(GREEN)[preflight] Build$(RESET)"
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" bash scripts/ci/build-all.sh

# CI runs dist/ocfp-linux-amd64, which cannot execute on a macOS host, so
# this runs the binary built for the host platform instead. The commands
# exercised are identical.
preflight-integration: ## CI Integration Tests job, against the host-platform binary
	@echo "$(GREEN)[preflight] Integration$(RESET)"
	@bash scripts/ci/integration-smoke.sh $(HOST_BINARY)

preflight-security: ## CI Security Scan job: govulncheck and gosec
	@echo "$(GREEN)[preflight] Security$(RESET)"
	@GOFLAGS="$(PREFLIGHT_GOFLAGS)" GOBIN=$(CURDIR)/.bin bash scripts/ci/security-scan.sh

##@ Code Quality

.PHONY: fmt
fmt: ## Format all Go source files
	@echo "$(GREEN)Formatting code (go fmt)...$(RESET)"
	@go fmt $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Code formatted$(RESET)"

.PHONY: vet
vet: ## Run go vet on all source files
	@echo "$(GREEN)Vetting code (go vet)...$(RESET)"
	@go vet $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Vet analysis complete$(RESET)"

.PHONY: lint
lint: ## Run golangci-lint
	@echo "$(GREEN)Running golangci-lint...$(RESET)"
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing golangci-lint...$(RESET)"; \
		curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $$(go env GOPATH)/bin $(GOLANGCI_LINT_VERSION); \
	}
	@golangci-lint cache clean
	@golangci-lint run --timeout=5m ./...
	@echo "$(GREEN)✓ Lint check complete$(RESET)"

.PHONY: golangci
golangci: lint ## Alias for lint (runs golangci-lint)

.PHONY: golangci-autofix
golangci-autofix: ## Run golangci-lint auto-fixers for specific linters
	@echo "$(GREEN)Running golangci-lint auto-fixers...$(RESET)"
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing golangci-lint...$(RESET)"; \
		curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $$(go env GOPATH)/bin $(GOLANGCI_LINT_VERSION); \
	}
	@for target in canonicalheader copyloopvar dupword errorlint exptostd fatcontext ginkgolinter godot goheader importas intrange mirror misspell nakedret nlreturn perfsprint protogetter sloglint tagalign usestdlibvars usetesting wsl_v5; do \
		echo "$(WHITE)  Fixing $$target...$(RESET)"; \
		golangci-lint run --max-same-issues 50 --enable-only $$target --fix; \
	done
	@echo "$(GREEN)✓ Auto-fix complete$(RESET)"

.PHONY: staticcheck
staticcheck: ## Run staticcheck static analysis
	@echo "$(GREEN)Running staticcheck...$(RESET)"
	@command -v staticcheck >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing staticcheck...$(RESET)"; \
		go install honnef.co/go/tools/cmd/staticcheck@v0.8.2; \
	}
	@staticcheck $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Staticcheck analysis complete$(RESET)"

.PHONY: gocyclo
gocyclo: ## Run gocyclo complexity analysis
	@echo "$(GREEN)Running gocyclo complexity analysis...$(RESET)"
	@command -v gocyclo >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing gocyclo...$(RESET)"; \
		go install github.com/fzipp/gocyclo/cmd/gocyclo@v0.6.0; \
	}
	@gocyclo -over 15 $(shell find . -name '*.go' -type f -not -path "./vendor/*" -not -path "./tmp/*")
	@echo "$(GREEN)✓ Gocyclo analysis complete$(RESET)"

.PHONY: ineffassign
ineffassign: ## Run ineffassign to detect ineffectual assignments
	@echo "$(GREEN)Running ineffassign...$(RESET)"
	@command -v ineffassign >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing ineffassign...$(RESET)"; \
		go install github.com/gordonklaus/ineffassign@v0.2.0; \
	}
	@ineffassign ./...
	@echo "$(GREEN)✓ Ineffassign analysis complete$(RESET)"

.PHONY: errcheck
errcheck: ## Run errcheck to find unchecked errors
	@echo "$(GREEN)Running errcheck...$(RESET)"
	@command -v errcheck >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing errcheck...$(RESET)"; \
		go install github.com/kisielk/errcheck@v1.30.0; \
	}
	@errcheck -ignoretests $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Errcheck analysis complete$(RESET)"

.PHONY: goimports
goimports: ## Run goimports to check import formatting
	@echo "$(GREEN)Running goimports...$(RESET)"
	@command -v goimports >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing goimports...$(RESET)"; \
		go install golang.org/x/tools/cmd/goimports@v0.52.0; \
	}
	@goimports -l $(shell find . -name '*.go' -type f -not -path "./vendor/*" -not -path "./tmp/*") | (! grep . || (echo "$(RED)✗ Files need goimports formatting$(RESET)" && false))
	@echo "$(GREEN)✓ Goimports check complete$(RESET)"

.PHONY: revive
revive: ## Run revive linter
	@echo "$(GREEN)Running revive linter...$(RESET)"
	@command -v revive >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing revive...$(RESET)"; \
		go install github.com/mgechev/revive@v1.17.1; \
	}
	@revive -config revive.toml -formatter friendly ./...
	@echo "$(GREEN)✓ Revive linter complete$(RESET)"

.PHONY: deadcode
deadcode: ## Run deadcode to find unused code
	@echo "$(GREEN)Running deadcode analysis...$(RESET)"
	@command -v deadcode >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing deadcode...$(RESET)"; \
		go install golang.org/x/tools/cmd/deadcode@v0.52.0; \
	}
	@deadcode -test $(shell go list ./... | grep -v vendor | grep -v tmp) || true
	@echo "$(GREEN)✓ Deadcode analysis complete$(RESET)"

.PHONY: check
check: fmt vet lint staticcheck ## Run basic checks (fmt, vet, lint, staticcheck)
	@echo "$(GREEN)✓ Basic checks passed$(RESET)"

.PHONY: check-all
check-all: fmt vet lint staticcheck revive gocyclo ineffassign errcheck goimports ## Run all code quality checks
	@echo "$(GREEN)✓ All checks passed$(RESET)"

##@ Security

.PHONY: govulncheck
govulncheck: ## Run vulnerability check on dependencies
	@echo "$(GREEN)Checking for vulnerabilities (govulncheck)...$(RESET)"
	@command -v govulncheck >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing govulncheck...$(RESET)"; \
		go install golang.org/x/vuln/cmd/govulncheck@v1.11.0; \
	}
	@govulncheck $(shell go list ./... | grep -v vendor | grep -v tmp)
	@echo "$(GREEN)✓ Vulnerability check complete$(RESET)"

.PHONY: gosec
gosec: $(GOLANGCI_LINT_BIN) ## Run security scanner on source code
	@echo "$(GREEN)Running security scan (gosec)...$(RESET)"
	@GOTOOLCHAIN="$(LINT_GOTOOLCHAIN)" $(GOLANGCI_LINT_BIN) run --enable-only gosec ./...
	@echo "$(GREEN)✓ Security scan complete$(RESET)"

.PHONY: trivy
trivy: ## Run Trivy container and dependency scanner
	@echo "$(GREEN)Running Trivy scan...$(RESET)"
	@command -v trivy >/dev/null 2>&1 || { \
		echo "$(YELLOW)Trivy not found. Please install it:$(RESET)"; \
		echo "$(CYAN)  brew install trivy$(RESET) (macOS)"; \
		echo "$(CYAN)  apt-get install trivy$(RESET) (Debian/Ubuntu)"; \
		echo "$(CYAN)  Or visit: https://aquasecurity.github.io/trivy$(RESET)"; \
		exit 1; \
	}
	@trivy fs --scanners vuln,misconfig,secret --severity HIGH,CRITICAL --skip-dirs vendor,tmp .
	@echo "$(GREEN)✓ Trivy scan complete$(RESET)"

.PHONY: security
security: govulncheck gosec trivy ## Run all security scans
	@echo "$(GREEN)✓ All security scans complete$(RESET)"

##@ Development

.PHONY: build-dev
build-dev: ## Build development container
	@echo "$(GREEN)Building development container...$(RESET)"
	@docker build -f .devcontainer/Dockerfile -t $(DEV_CONTAINER) .
	@echo "$(GREEN)✓ Development container built$(RESET)"

.PHONY: dev
dev: ## Run development container
	@echo "$(GREEN)Starting development container...$(RESET)"
	@docker run -it --rm \
		-v $(PWD):/workspace \
		-v $(HOME)/.ocfp:/root/.ocfp \
		-w /workspace \
		$(DEV_CONTAINER) \
		/bin/bash
	@echo "$(GREEN)✓ Development session ended$(RESET)"

.PHONY: mocks
mocks: ## Generate mock interfaces for testing
	@echo "$(GREEN)Generating mocks...$(RESET)"
	@command -v mockgen >/dev/null 2>&1 || { \
		echo "$(YELLOW)Installing mockgen...$(RESET)"; \
		go install go.uber.org/mock/mockgen@v0.6.0; \
	}
	@go generate ./...
	@echo "$(GREEN)✓ Mocks generated$(RESET)"

.PHONY: docs
docs: ## Generate documentation
	@echo "$(GREEN)Generating documentation...$(RESET)"
	@go doc -all > docs/API.md
	@echo "$(GREEN)✓ Documentation generated$(RESET)"

##@ Dependencies

.PHONY: tools
tools: ## Install/update all Go development tools
	@echo "$(GREEN)Installing/updating Go development tools...$(RESET)"
	@echo "$(WHITE)  golangci-lint$(RESET)"
	@curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $$(go env GOPATH)/bin $(GOLANGCI_LINT_VERSION)
	@echo "$(WHITE)  staticcheck$(RESET)"
	@go install honnef.co/go/tools/cmd/staticcheck@v0.8.2
	@echo "$(WHITE)  gocyclo$(RESET)"
	@go install github.com/fzipp/gocyclo/cmd/gocyclo@v0.6.0
	@echo "$(WHITE)  ineffassign$(RESET)"
	@go install github.com/gordonklaus/ineffassign@v0.2.0
	@echo "$(WHITE)  errcheck$(RESET)"
	@go install github.com/kisielk/errcheck@v1.30.0
	@echo "$(WHITE)  goimports$(RESET)"
	@go install golang.org/x/tools/cmd/goimports@v0.52.0
	@echo "$(WHITE)  revive$(RESET)"
	@go install github.com/mgechev/revive@v1.17.1
	@echo "$(WHITE)  deadcode$(RESET)"
	@go install golang.org/x/tools/cmd/deadcode@v0.52.0
	@echo "$(WHITE)  govulncheck$(RESET)"
	@go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
	@echo "$(WHITE)  mockgen$(RESET)"
	@go install go.uber.org/mock/mockgen@v0.6.0
	@echo "$(GREEN)✓ All tools installed/updated$(RESET)"

.PHONY: deps
deps: ## Download and verify dependencies
	@echo "$(GREEN)Downloading dependencies...$(RESET)"
	@go mod download
	@go mod verify
	@echo "$(GREEN)✓ Dependencies ready$(RESET)"

.PHONY: deps-update
deps-update: ## Update all dependencies to latest versions
	@echo "$(GREEN)Updating dependencies...$(RESET)"
	@go get -u ./...
	@go mod tidy
	@echo "$(GREEN)✓ Dependencies updated$(RESET)"

.PHONY: deps-tidy
deps-tidy: ## Clean up go.mod and go.sum
	@echo "$(GREEN)Tidying dependencies...$(RESET)"
	@go mod tidy
	@echo "$(GREEN)✓ Dependencies tidied$(RESET)"

##@ Release

.PHONY: build-release
build-release: clean ## Build release binaries with version info
	@echo "$(GREEN)Building release binaries v$(VERSION)...$(RESET)"
	@mkdir -p $(DIST_DIR)
	
	@echo "$(WHITE)  Building Linux amd64...$(RESET)"
	@GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(DIST_DIR)/$(BINARY_NAME)-$(VERSION)-linux-amd64 $(MAIN_PATH)
	
	@echo "$(WHITE)  Building Linux arm64...$(RESET)"
	@GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o $(DIST_DIR)/$(BINARY_NAME)-$(VERSION)-linux-arm64 $(MAIN_PATH)
	
	@echo "$(WHITE)  Building Windows amd64...$(RESET)"
	@GOOS=windows GOARCH=amd64 go build $(LDFLAGS) -o $(DIST_DIR)/$(BINARY_NAME)-$(VERSION)-windows-amd64.exe $(MAIN_PATH)
	
	@echo "$(WHITE)  Building macOS universal...$(RESET)"
	@GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o $(DIST_DIR)/$(BINARY_NAME)-darwin-amd64 $(MAIN_PATH)
	@GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(DIST_DIR)/$(BINARY_NAME)-darwin-arm64 $(MAIN_PATH)
	@lipo -create -output $(DIST_DIR)/$(BINARY_NAME)-$(VERSION)-darwin-universal \
		$(DIST_DIR)/$(BINARY_NAME)-darwin-amd64 \
		$(DIST_DIR)/$(BINARY_NAME)-darwin-arm64
	@rm $(DIST_DIR)/$(BINARY_NAME)-darwin-amd64 $(DIST_DIR)/$(BINARY_NAME)-darwin-arm64
	
	@echo "$(WHITE)  Generating checksums...$(RESET)"
	@cd $(DIST_DIR) && sha256sum $(BINARY_NAME)-$(VERSION)-* > checksums.sha256
	
	@echo "$(GREEN)✓ Release build complete$(RESET)"
	@echo "$(WHITE)  Release artifacts in $(DIST_DIR)/$(RESET)"

.PHONY: shipit
shipit: ## Build release artifacts (requires VERSION env var)
	@echo "$(BLUE)Preparing release...$(RESET)"
	@test -n "$(VERSION)" || { echo "$(RED)ERROR: VERSION not set$(RESET)"; exit 1; }
	@echo "$(GREEN)OK. VERSION=$(VERSION)$(RESET)"
	@$(MAKE) build-release VERSION=$(VERSION)
	@echo ""
	@echo "$(GREEN)━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━$(RESET)"
	@echo "$(WHITE)Release $(VERSION) artifacts ready in $(DIST_DIR)/$(RESET)"
	@echo "$(GREEN)━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━$(RESET)"

##@ Cleanup

.PHONY: clean
clean: ## Clean build artifacts and test cache
	@echo "$(YELLOW)Cleaning up...$(RESET)"
	@rm -rf $(BUILD_DIR) $(DIST_DIR) $(COVERAGE_DIR)
	@rm -f coverage.out coverage.html test.cov
	@go clean -cache -testcache
	@echo "$(GREEN)✓ Cleanup complete$(RESET)"

##@ CI/CD

.PHONY: ci
ci: deps check-all test-all security ## Run full CI pipeline locally
	@echo "$(GREEN)✓ CI pipeline complete$(RESET)"

.PHONY: integration-pve
integration-pve: ## Run PVE integration lifecycle harness (requires OCFP_PVE_HOST + auth creds)
	@if [ -z "$$OCFP_PVE_HOST" ]; then \
		echo "$(RED)ERROR: OCFP_PVE_HOST is not set$(RESET)"; \
		echo "$(YELLOW)Set OCFP_PVE_HOST to the PVE API hostname (e.g. pve.example.com)$(RESET)"; \
		echo "$(YELLOW)Also set OCFP_PVE_TOKEN or OCFP_PVE_USER+OCFP_PVE_PASSWORD and OCFP_STEMCELL_PATH$(RESET)"; \
		exit 2; \
	fi
	@if [ -z "$$OCFP_CPI_BIN" ]; then \
		echo "$(YELLOW)WARNING: OCFP_CPI_BIN not set; defaulting to ./bin/cpi$(RESET)"; \
	fi
	go test -tags=integration -count=1 -v -timeout 30m ./tests/integration/...

.PHONY: integration-pve-lifecycle
integration-pve-lifecycle: ## Run only TestPVELifecycle_16Steps (requires same env vars as integration-pve)
	@if [ -z "$$OCFP_PVE_HOST" ]; then \
		echo "$(RED)ERROR: OCFP_PVE_HOST is not set$(RESET)"; \
		echo "$(YELLOW)Set OCFP_PVE_HOST to the PVE API hostname (e.g. pve.example.com)$(RESET)"; \
		echo "$(YELLOW)Also set OCFP_PVE_TOKEN or OCFP_PVE_USER+OCFP_PVE_PASSWORD and OCFP_STEMCELL_PATH$(RESET)"; \
		exit 2; \
	fi
	go test -tags=integration -count=1 -v -timeout 30m -run TestPVELifecycle_16Steps ./tests/integration/...

.PHONY: integration-pve-dry-run
integration-pve-dry-run: ## Validate integration config without hitting a live PVE cluster (DRY_RUN=1)
	DRY_RUN=1 go test -tags=integration -count=1 -v -timeout 5m -run TestDryRun ./tests/integration/...

##@ Info

.PHONY: version
version: ## Display version information
	@echo "$(CYAN)Version Information$(RESET)"
	@echo "$(WHITE)  Version:    $(VERSION)$(RESET)"
	@echo "$(WHITE)  Git Branch: $(GIT_BRANCH)$(RESET)"
	@echo "$(WHITE)  Git Commit: $(GIT_SHA)$(RESET)"
	@echo "$(WHITE)  Build Time: $(BUILD_TIME)$(RESET)"
	@echo "$(WHITE)  Go Version: $(GO_VERSION)$(RESET)"