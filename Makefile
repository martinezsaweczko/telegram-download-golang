# Makefile for building and managing the Go application
# Set LDFlags for versioning and build information
VERSION := $(shell git describe --tags --always 2>/dev/null || echo dev)
BUILD_TIME := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
APP_NAME := telegram-download-golang
LDFLAGS := -X main.version=$(VERSION) -X main.buildTime=$(BUILD_TIME) -X main.appName=$(APP_NAME)

# golangci-lint version used when the binary is not installed.
GOLANGCI_LINT_VERSION ?= v2.15.0

# goreleaser version used when the binary is not installed.
# Keep in line with the goreleaser-action version in .github/workflows/release.yml.
GORELEASER_VERSION ?= v2.18.3

# govulncheck version used when the binary is not installed.
# Keep in line with GOVULNCHECK_VERSION in .github/workflows/ci.yml and vulncheck.yml.
GOVULNCHECK_VERSION ?= v1.9.0

# Set FORCE=1 to overwrite existing signing keys with `make keys`.
FORCE ?= 0

# Container engine for image builds: podman (default) or docker.
CONTAINER_ENGINE ?= podman

# Coverage profile written by `make coverage`, and the paths left out of it
# (the generated swagger package).
COVERAGE_PROFILE := coverage.out
COVERAGE_EXCLUDE := /docs/

# Build tags for `make coverage`. CI sets TAGS=integration so the figure
# includes the MySQL tests.
TAGS ?=

# With DOCKER_HOST unset, a rootless Podman socket in $XDG_RUNTIME_DIR, and no
# Docker socket this user can use, point DOCKER_HOST at Podman and disable Ryuk
# (unreliable on rootless Podman; the tests remove their own container).
# Otherwise testcontainers' own detection applies.
USE_PODMAN = podman_sock="$${XDG_RUNTIME_DIR:+$${XDG_RUNTIME_DIR}/podman/podman.sock}"; \
	if [ -z "$${DOCKER_HOST:-}" ] && [ -n "$$podman_sock" ] && [ -S "$$podman_sock" ] && [ ! -w /var/run/docker.sock ]; then \
		export DOCKER_HOST="unix://$$podman_sock" TESTCONTAINERS_RYUK_DISABLED=true; \
		echo "Using Podman at $$DOCKER_HOST (Ryuk disabled)"; \
	fi

.PHONY: all build run test test-integration coverage coverage-total check fmt lint release-check vulncheck swagger docker-build clean clean-swagger keys clean-keys

all: check test build

## build: compile the application into build/main (never touches keys or docs)
build:
	go build -ldflags "$(LDFLAGS)" -o build/main ./cmd/api

## run: build and run the application
run: build
	./build/main

## test: run the test suite with the race detector
test:
	go test -race -count=1 ./...

## test-integration: run the integration-tagged tests against a MySQL 8.4
## container (rootless Podman when usable, see USE_PODMAN)
test-integration:
	@$(USE_PODMAN); \
	go test -race -count=1 -tags integration ./...

## coverage: run the tests with the race detector and write coverage.out
## without the generated docs package; prints the total. `make coverage
## TAGS=integration` adds the MySQL tests, as CI does for the README badge.
coverage:
	@$(USE_PODMAN); \
	go test -race -count=1 $(if $(TAGS),-tags $(TAGS)) -covermode=atomic -coverprofile=$(COVERAGE_PROFILE).tmp ./...
	@grep -v '$(COVERAGE_EXCLUDE)' $(COVERAGE_PROFILE).tmp > $(COVERAGE_PROFILE)
	@rm -f $(COVERAGE_PROFILE).tmp
	@go tool cover -func=$(COVERAGE_PROFILE) | tail -n 1

## coverage-total: print the total of coverage.out as a bare number (run
## `make coverage` first). CI uses it for the badge.
coverage-total:
	@go tool cover -func=$(COVERAGE_PROFILE) | awk '/^total:/ { sub(/%/, "", $$NF); print $$NF }'

## check: non-mutating checks (formatting, vet, module tidiness)
check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "The following files are not gofmt-formatted:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	go vet ./...
	go mod tidy -diff

## fmt: format the code and tidy modules (mutating)
fmt:
	gofmt -w .
	go mod tidy

## lint: run golangci-lint (the installed binary, or the pinned version via go run)
lint:
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...; \
	fi

## release-check: validate .goreleaser.yaml (the installed binary, or the pinned version via go run)
release-check:
	@if command -v goreleaser >/dev/null 2>&1; then \
		goreleaser check; \
	else \
		go run github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION) check; \
	fi

## vulncheck: scan dependencies for known vulnerabilities (the installed binary, or the pinned version via go run)
vulncheck:
	@if command -v govulncheck >/dev/null 2>&1; then \
		govulncheck ./...; \
	else \
		go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...; \
	fi

## swagger: regenerate the OpenAPI docs in docs/
swagger:
	swag init -g cmd/api/main.go -o docs

## docker-build: build the container image tagged $(APP_NAME):$(VERSION) with $(CONTAINER_ENGINE) (Podman by default; CONTAINER_ENGINE=docker uses Docker)
docker-build:
	$(CONTAINER_ENGINE) build --build-arg VERSION=$(VERSION) --build-arg BUILD_TIME=$(BUILD_TIME) -t $(APP_NAME):$(VERSION) .

## clean: remove build artifacts
clean:
	rm -rf build

## clean-swagger: remove generated OpenAPI docs
clean-swagger:
	rm -rf docs

## keys: generate the RSA key pair for JWT signing if missing (FORCE=1 to overwrite)
keys:
	@if [ -f keys/private.pem ] && [ -f keys/public.pem ] && [ "$(FORCE)" != "1" ]; then \
		echo "Keys already exist in keys/ (use FORCE=1 to regenerate)"; \
	else \
		mkdir -p keys && \
		echo "Generating RSA private key..." && \
		openssl genrsa -out keys/private.pem 2048 && \
		echo "Generating RSA public key..." && \
		openssl rsa -in keys/private.pem -pubout -out keys/public.pem && \
		echo "Keys generated successfully in keys/ directory"; \
	fi

## clean-keys: delete the JWT signing keys
clean-keys:
	rm -rf keys
