BINARY := bin/xtwin
PKG := ./cmd/xtwin
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/cmd/golangci-lint@v1.64.5
SQLC := go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.29.0

GIT_COMMIT = $(shell git rev-parse --short=8 HEAD 2>/dev/null || echo "dev")
GIT_TAG = $(shell git describe --tags --exact-match 2>/dev/null || git tag --points-at HEAD 2>/dev/null | head -n 1)
GIT_DESCRIBE = $(shell git describe --tags --abbrev=8 2>/dev/null)
VERSION ?= $(if $(GIT_TAG),$(GIT_TAG),$(if $(GIT_DESCRIBE),$(GIT_DESCRIBE),v0.1.0-$(GIT_COMMIT)))
BUILD_TIME = $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')
BUILD_USER = $(shell git config user.name 2>/dev/null || whoami)

LDFLAGS = -s -w \
	-X github.com/double12gzh/xtwin/pkg/version.Version=$(VERSION) \
	-X github.com/double12gzh/xtwin/pkg/version.GitTag=$(if $(GIT_TAG),$(GIT_TAG),none) \
	-X github.com/double12gzh/xtwin/pkg/version.GitCommit=$(GIT_COMMIT) \
	-X github.com/double12gzh/xtwin/pkg/version.BuildTime=$(BUILD_TIME) \
	-X github.com/double12gzh/xtwin/pkg/version.BuildUser=$(BUILD_USER)

.PHONY: all help build build-darwin-arm64 build-darwin-amd64 build-linux-amd64 build-all package-macos-app test vet fmt lint lint-fix sqlc pre-commit-install check docs-dev docs-build clean

.DEFAULT_GOAL := help

all: build

help: ## Show available build, test, and lint targets
	@echo "================================================================="
	@echo "               XTwin (xtwin) Build & Quality CLI"
	@echo "================================================================="
	@awk '/^[a-zA-Z0-9_-]+:.*?##/ { \
		helpMessage = match($$0, /## (.*)/); \
		if (helpMessage) { \
			helpSplit = substr($$0, RSTART + 3); \
			gsub(/:.*?##.*/, "", $$1); \
			printf "  \033[36m%-22s\033[0m %s\n", $$1, helpSplit; \
		} \
	}' $(MAKEFILE_LIST)
	@echo ""

build: ## Build pure-Go single binary bin/xtwin (CGO_ENABLED=0)
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)

build-darwin-arm64: ## Cross-compile macOS Apple Silicon binary
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/xtwin-darwin-arm64 $(PKG)

build-darwin-amd64: ## Cross-compile macOS Intel binary
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/xtwin-darwin-amd64 $(PKG)

build-linux-amd64: ## Cross-compile Linux AMD64 binary
	@mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/xtwin-linux-amd64 $(PKG)

build-all: build-darwin-arm64 build-darwin-amd64 build-linux-amd64 ## Build release binaries for all platforms

package-macos-app: ## Build universal macOS XTwinMenuBar.app (.zip + .dmg)
	./scripts/package-macos-app.sh --version "$(VERSION)"

test: ## Run all unit tests with race detector
	go test -race -v ./... -timeout 300s

vet: ## Run go vet static analysis
	CGO_ENABLED=0 go vet ./...

fmt: ## Format code with gofmt and goimports
	gofmt -w -s .
	goimports -w .

lint: ## Run golangci-lint static analysis
	$(GOLANGCI_LINT) run ./...

lint-fix: ## Run golangci-lint with auto-fix
	$(GOLANGCI_LINT) run --fix ./...

sqlc: ## Regenerate type-safe SQLite store queries via sqlc
	$(SQLC) generate

pre-commit-install: ## Install local Git pre-commit hooks
	pre-commit install --config .pre-commit-config.yaml

check: lint test build ## Run full quality gate: lint + test + build + version smoke check
	./$(BINARY) version

docs-dev: ## Run VitePress documentation site locally
	npm --prefix docs run dev

docs-build: ## Build static VitePress documentation site
	npm --prefix docs run build

clean: ## Clean build artifacts
	rm -rf bin/
