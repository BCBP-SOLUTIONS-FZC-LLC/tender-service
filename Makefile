# Tender Service. Every check runs through a target here; CI calls the same
# targets, so a local run and CI apply the same flags.

-include .env

APP_NAME      ?= tender-service
APP_ENV       ?= dev
GO            ?= go
BUILD_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

export GOPRIVATE ?= github.com/BCBP-SOLUTIONS-FZC-LLC/*
export GONOSUMDB ?= github.com/BCBP-SOLUTIONS-FZC-LLC/*

# Docker socket for testcontainers-go (Docker Desktop on a Mac uses a user socket).
DOCKER_SOCKET := $(shell [ -S /Users/$(USER)/.docker/run/docker.sock ] && echo unix:///Users/$(USER)/.docker/run/docker.sock || echo unix:///var/run/docker.sock)
export DOCKER_HOST ?= $(DOCKER_SOCKET)

# Test tiers. Unit tests sit beside the code and need no tag or Docker. The
# postgres and integration tiers use the integration tag and testcontainers
# (PostgreSQL 18); the e2e tier uses the e2e tag.
TEST_POSTGRES_PKGS := ./test/postgres/...
TEST_INT_PKGS      := ./test/integration/...
TEST_E2E_PKGS      := ./test/e2e/...
TEST_POSTGRES_PARALLEL ?= 4
ALL_TEST_TAGS := integration,e2e

COVER_PKG_LIST := $(shell $(GO) list ./internal/... 2>/dev/null | grep -v -e /sqlcgen -e /port/mocks | tr '\n' ',' | sed 's/,$$//')
COVERAGE_THRESHOLD ?= 95

# The LLD folder of the design repository; the LLD, contracts and alert rules must equal it.
DESIGN_DIR ?= ../../tender-hld-docs/LLD/tender_service
# The alert rules of LLD §13.3 and their promtool tests, shipped by the chart.
ALERTS_DIR := deploy/helm/tender-service/files

SCHEMA_GOV_IMAGE    ?= ghcr.io/bcbp-solutions-fzc-llc/platform-schemagov:0.4
SCHEMA_GOV_PLATFORM ?= linux/amd64

.PHONY: help
help:
	@echo "make setup             copy .env-example to .env and install the git hooks"
	@echo "make fmt | fmt-check   gofmt the tree | fail on unformatted files"
	@echo "make vet | lint        go vet | golangci-lint, each with and without the test tags"
	@echo "make arch-lint         enforce .go-arch-lint.yml (layering and module boundaries)"
	@echo "make sqlc | sqlc-check generate the query code | fail when it is stale"
	@echo "make mocks | generate  generate the port mocks | sqlc and mocks together"
	@echo "make platform-guards   the platform-library guard scans CI runs"
	@echo "make lint-workflows    actionlint over .github/workflows"
	@echo "make test              unit, postgres and integration tiers"
	@echo "make test-unit         unit tests only (no Docker)"
	@echo "make test-postgres     schema, row-level security, trigger and repository tests (Docker)"
	@echo "make test-integration  cross-layer tests against containers (Docker)"
	@echo "make test-e2e          end-to-end tests (Docker)"
	@echo "make test-ci           every tier with -race and merged coverage"
	@echo "make cover-check-pkg   fail when a package is below $(COVERAGE_THRESHOLD)% (after test-ci)"
	@echo "make alerts-check      promtool check and test of the alert rules"
	@echo "make metrics-lint      the HTTP library's metrics lint over a real scrape"
	@echo "make helm-check        helm lint, render and kubeconform"
	@echo "make extract-schemas   write the event schemas from the AsyncAPI file"
	@echo "make schema-validate   validate the AsyncAPI file and event schemas"
	@echo "make schema-verify     check each produced schema is registered (AWS)"
	@echo "make design-sync-check compare the LLD, contracts and alerts with DESIGN_DIR"
	@echo "make vuln-check        govulncheck"
	@echo "make build             build server, worker, reconciler and migrate"
	@echo "make docker-up | down  start | stop the local stack"
	@echo "make dev-secrets       write the local secret files the stack and .env point at"
	@echo "make migrate           apply the outbox, inbox and service migrations (reads .env)"
	@echo "make run               migrate, then start the server (reads .env)"
	@echo "make ci                the CI gate"

# ---------------------------------------------------------------- setup

.PHONY: setup
setup:
	@test -f .env || cp .env-example .env
	@$(MAKE) --no-print-directory install-hooks

.PHONY: install-hooks
install-hooks:
	@mkdir -p .git/hooks
	@cp .githooks/pre-commit .git/hooks/pre-commit && chmod +x .git/hooks/pre-commit
	@cp .githooks/pre-push .git/hooks/pre-push && chmod +x .git/hooks/pre-push
	@echo "git hooks installed"

# ---------------------------------------------------------------- go basics

.PHONY: tidy
tidy:
	$(GO) mod tidy

.PHONY: fmt
fmt:
	@gofmt -l -w $$(find . -name '*.go' -not -path './vendor/*')

.PHONY: fmt-check
fmt-check:
	@unformatted=$$(gofmt -l . 2>/dev/null); \
	if [ -n "$$unformatted" ]; then echo "unformatted files:"; echo "$$unformatted"; exit 1; fi
	@echo "gofmt: all files formatted"

.PHONY: vet
vet:
	$(GO) vet ./...
	$(GO) vet -tags=$(ALL_TEST_TAGS) ./...

.PHONY: lint
lint:
	$(GO) tool golangci-lint run ./...
	$(GO) tool golangci-lint run --build-tags=$(ALL_TEST_TAGS) ./...

.PHONY: arch-lint
arch-lint:
	bash .github/scripts/arch-lint.sh

.PHONY: mod-verify
mod-verify:
	$(GO) mod verify

.PHONY: vuln-check
vuln-check:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# ---------------------------------------------------------------- code generation

.PHONY: sqlc
sqlc:
	sqlc generate

.PHONY: sqlc-check
sqlc-check:
	sqlc diff

# Port mocks: one generated file per port file, never written by hand.
# Shared ports go to internal/core/port/mocks; a module's ports to
# internal/core/port/mocks/<module>, package <module>mocks.
PORT_FILES := $(wildcard internal/core/port/*.go)
MODULE_PORT_FILES := $(filter-out internal/core/port/mocks/%,$(wildcard internal/core/port/*/*.go))

.PHONY: mocks
mocks:
	@rm -rf internal/core/port/mocks
	@for f in $(PORT_FILES); do \
		$(GO) tool mockgen -source=$$f -destination=internal/core/port/mocks/$$(basename $$f) -package=mocks || exit 1; \
	done
	@for f in $(MODULE_PORT_FILES); do \
		m=$$(basename $$(dirname $$f)); \
		$(GO) tool mockgen -source=$$f -destination=internal/core/port/mocks/$$m/$$(basename $$f) -package=$${m}mocks || exit 1; \
	done

.PHONY: platform-guards
platform-guards:
	@bash .github/scripts/check-database-access.sh
	@bash .github/scripts/check-events-platform.sh
	@bash .github/scripts/check-forbidden-events-bypass.sh
	@bash .github/scripts/check-outbox-access.sh
	@bash .github/scripts/check-metric-naming.sh

.PHONY: design-sync-check-test
design-sync-check-test:
	@bash .github/scripts/design-sync-check_test.sh

.PHONY: lint-workflows
lint-workflows:
	$(GO) run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

.PHONY: generate
generate: sqlc mocks

.PHONY: mocks-check
mocks-check:
	@rm -rf .mockcheck && cp -R internal/core/port/mocks .mockcheck
	@$(MAKE) --no-print-directory mocks
	@diff -r .mockcheck internal/core/port/mocks >/dev/null; s=$$?; rm -rf internal/core/port/mocks; \
		mv .mockcheck internal/core/port/mocks; [ $$s -eq 0 ] || (echo "port mocks are stale: run make mocks" && exit 1)

# ---------------------------------------------------------------- tests

.coverage:
	@mkdir -p .coverage

.PHONY: test-unit
test-unit:
	$(GO) test ./... -count=1 -timeout 180s

.PHONY: test-postgres
test-postgres:
	$(GO) test $(TEST_POSTGRES_PKGS) -tags=integration -count=1 -timeout 900s -parallel $(TEST_POSTGRES_PARALLEL)

.PHONY: test-integration
test-integration:
	$(GO) test $(TEST_INT_PKGS) -tags=integration -count=1 -timeout 600s

.PHONY: test-e2e
test-e2e:
	$(GO) test $(TEST_E2E_PKGS) -tags=e2e -count=1 -timeout 600s

.PHONY: test
test:
	$(MAKE) --no-print-directory test-unit
	$(MAKE) --no-print-directory test-postgres
	$(MAKE) --no-print-directory test-integration

.PHONY: _test-unit-ci _test-postgres-ci _test-integration-ci
_test-unit-ci: | .coverage
	$(GO) test ./... -race -count=1 -timeout 300s -coverpkg=$(COVER_PKG_LIST) -coverprofile=.coverage/unit.out
_test-postgres-ci: | .coverage
	$(GO) test $(TEST_POSTGRES_PKGS) -tags=integration -race -count=1 -timeout 1500s -parallel $(TEST_POSTGRES_PARALLEL) \
	  -coverpkg=$(COVER_PKG_LIST) -coverprofile=.coverage/postgres.out
_test-integration-ci: | .coverage
	$(GO) test $(TEST_INT_PKGS) -tags=integration -race -count=1 -timeout 900s \
	  -coverpkg=$(COVER_PKG_LIST) -coverprofile=.coverage/integration.out

.PHONY: test-ci
test-ci: | .coverage
	$(MAKE) --no-print-directory -j3 _test-unit-ci _test-postgres-ci _test-integration-ci
	python3 .github/scripts/merge_coverage.py .coverage/*.out > coverage.out

.PHONY: cover-check-pkg
cover-check-pkg:
	@test -f coverage.out || { echo "coverage.out is missing: run make test-ci"; exit 1; }
	python3 .github/scripts/cover_check_pkg.py coverage.out $(COVERAGE_THRESHOLD)

.PHONY: cover
cover: test-ci
	$(GO) tool cover -html=coverage.out

# ---------------------------------------------------------------- contracts and operations

.PHONY: alerts-check
alerts-check:
	promtool check rules $(ALERTS_DIR)/tender_alerts.yaml
	promtool test rules $(ALERTS_DIR)/tender_alerts_test.yaml

.PHONY: metrics-lint
metrics-lint:
	bash .github/scripts/metricslint.sh

.PHONY: helm-check
helm-check:
	bash .github/scripts/helm-check.sh

.PHONY: design-sync-check
design-sync-check:
	bash .github/scripts/design-sync-check.sh "$(DESIGN_DIR)"

.PHONY: schema-pull
schema-pull:
	docker pull --platform "$(SCHEMA_GOV_PLATFORM)" "$(SCHEMA_GOV_IMAGE)"

.PHONY: extract-schemas
extract-schemas:
	docker run --rm --platform "$(SCHEMA_GOV_PLATFORM)" -v "$(CURDIR)":/workspace "$(SCHEMA_GOV_IMAGE)" \
	  extract --asyncapi api/asyncapi.yaml --schema-dir internal/adapter/outbound/eventbus/schemas

.PHONY: schema-validate
schema-validate:
	docker run --rm --platform "$(SCHEMA_GOV_PLATFORM)" -v "$(CURDIR)":/workspace "$(SCHEMA_GOV_IMAGE)" \
	  validate --asyncapi api/asyncapi.yaml --schema-dir internal/adapter/outbound/eventbus/schemas

.PHONY: schema-verify
schema-verify:
	bash .github/scripts/schema-verify.sh

# ---------------------------------------------------------------- build and run

.PHONY: build
build:
	@mkdir -p bin
	$(GO) build -ldflags "-X github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot.BuildVersion=$(BUILD_VERSION)" -o bin/server ./cmd/server
	$(GO) build -ldflags "-X github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot.BuildVersion=$(BUILD_VERSION)" -o bin/worker ./cmd/worker
	$(GO) build -ldflags "-X github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot.BuildVersion=$(BUILD_VERSION)" -o bin/reconciler ./cmd/reconciler
	$(GO) build -o bin/migrate ./cmd/migrate

.PHONY: docker-up
docker-up:
	docker compose up -d

.PHONY: docker-down
docker-down:
	docker compose down

.PHONY: dev-secrets
dev-secrets:
	bash scripts/dev-secrets.sh

.PHONY: migrate
migrate:
	bash -c 'set -a && source .env && set +a && $(GO) run ./cmd/migrate'

.PHONY: run
run: migrate
	bash -c 'set -a && source .env && set +a && $(GO) run ./cmd/server'

.PHONY: clean
clean:
	rm -rf bin .coverage coverage.out

# ---------------------------------------------------------------- gates

.PHONY: check
check: fmt-check vet lint arch-lint platform-guards sqlc-check mocks-check test-unit

.PHONY: ci
ci: tidy fmt-check vet lint arch-lint platform-guards sqlc-check mocks-check test-ci cover-check-pkg alerts-check build
