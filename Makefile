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
# (PostgreSQL 19); the e2e tier uses the e2e tag.
TEST_POSTGRES_PKGS := ./test/postgres/... ./cmd/server/... ./cmd/reconciler/...
TEST_INT_PKGS      := ./test/integration/...
TEST_E2E_PKGS      := ./test/e2e/...
TEST_POSTGRES_PARALLEL ?= 4
# make test-ci splits test/postgres into this many processes, each with its own container.
POSTGRES_SHARDS ?= 4
ALL_TEST_TAGS := integration,e2e

COVER_PKG_LIST := $(shell $(GO) list ./internal/... 2>/dev/null | grep -v -e /sqlcgen -e /port/mocks | tr '\n' ',' | sed 's/,$$//')
COVERAGE_THRESHOLD ?= 95

# The alert rules of LLD §13.3 and their promtool tests, shipped by the chart.
ALERTS_DIR := deploy/helm/tender-service/files

SCHEMA_GOV_IMAGE    ?= ghcr.io/bcbp-solutions-fzc-llc/platform-schemagov:0.5
SCHEMA_GOV_PLATFORM ?= linux/amd64

.PHONY: help
help:
	@echo "make setup             copy .env-example to .env and install the git hooks"
	@echo "make install-hooks     install the git hooks"
	@echo "make tidy | mod-verify  go mod tidy | go mod verify"
	@echo "make fmt | fmt-check   gofmt the tree | fail on unformatted files"
	@echo "make vet | lint        go vet | golangci-lint, each with and without the test tags"
	@echo "make arch-lint         enforce .go-arch-lint.yml (layering and module boundaries)"
	@echo "make sqlc | sqlc-check generate the query code | fail when it is stale"
	@echo "make mocks | generate  generate the port mocks | sqlc and mocks together"
	@echo "make platform-guards   the guard scans CI runs: platform libraries, test rules, go.mod, doc headings"
	@echo "make lint-workflows    actionlint over .github/workflows"
	@echo "make test              unit, postgres and integration tiers"
	@echo "make test-unit         unit tests only (no Docker)"
	@echo "make test-postgres     schema, row-level security, trigger and repository tests, and the server wiring test (Docker)"
	@echo "make test-integration  cross-layer tests against containers (Docker)"
	@echo "make test-stable       repeat the tests changed since origin/main five times; -race on unit packages (Docker)"
	@echo "make test-stable-full  repeat every changed test package whole five times, all with -race (Docker; before release)"
	@echo "make test-e2e          end-to-end tests of the built server, worker and reconciler (Docker)"
	@echo "make test-ci           every tier with merged coverage; -race on unit packages"
	@echo "make cover-check-pkg   fail when a package is below $(COVERAGE_THRESHOLD)% (after test-ci)"
	@echo "make alerts-check      promtool check and test of the alert rules"
	@echo "make metrics-lint      the HTTP library's metrics lint over a real scrape"
	@echo "make helm-check        helm lint, render, kubeconform, job egress and identity"
	@echo "make extract-schemas   write the event schemas from the AsyncAPI file"
	@echo "make schema-validate   validate the AsyncAPI file and event schemas"
	@echo "make schema-pull       pull the schema governance image"
	@echo "make schema-verify     check each produced schema is registered (AWS)"
	@echo "make vuln-check        govulncheck"
	@echo "make build             build server, worker, reconciler and migrate"
	@echo "make clean             remove bin and coverage output"
	@echo "make docker-up | down  start | stop the local stack (builds pkisrv, the test PKI, first)"
	@echo "make pkisrv            build the test PKI binary the local and blackbox stacks mount (build/pkisrv)"
	@echo "make scanstub          build the Document Scan Service stub those stacks mount (build/scanstub)"
	@echo "make dev-secrets       write the local secret files the stack and .env point at"
	@echo "make migrate           apply the outbox, inbox and service migrations (reads .env)"
	@echo "make run               migrate, then start the server (reads .env)"
	@echo "make blackbox | blackbox-down  start | stop the blackbox stack (compose, real and WireMock peers, server and worker) at BLACKBOX_URL"
	@echo "make hurl              run the Hurl suite of test/hurl against the blackbox stack (JUnit in build/hurl)"
	@echo "make hurl-coverage     count the deployed operations the Hurl suite calls"
	@echo "make schemathesis      Schemathesis over api/openapi.yaml against the blackbox stack (JUnit in build/schemathesis)"
	@echo "make image             build the image as CI does (GO_PRIVATE_TOKEN or the gh login)"
	@echo "make image-scan        Trivy scan of the image with CI's severity gate"
	@echo "make image-smoke       image size and startup gate for the four binaries"
	@echo "make ci                the CI gate"
	@echo "make ci-local          every CI check that needs no AWS: e2e, Hurl, Schemathesis, image scan and smoke tests included"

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
PORT_FILES := $(filter-out %_test.go,$(wildcard internal/core/port/*.go))
MODULE_PORT_FILES := $(filter-out internal/core/port/mocks/% %_test.go,$(wildcard internal/core/port/*/*.go))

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
	@bash .github/scripts/check-test-rules.sh
	@bash .github/scripts/check-go-mod.sh
	@bash .github/scripts/check-doc-headings.sh
	@bash .github/scripts/check-image-pins.sh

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
	$(GO) test $(TEST_POSTGRES_PKGS) -tags=integration -count=1 -timeout 1800s -parallel $(TEST_POSTGRES_PARALLEL)

.PHONY: test-integration
test-integration:
	$(GO) test $(TEST_INT_PKGS) -tags=integration -count=1 -timeout 600s

.PHONY: test-stable
test-stable:
	@TEST_POSTGRES_PARALLEL=$(TEST_POSTGRES_PARALLEL) STABLE_TAGS=$(ALL_TEST_TAGS) bash .github/scripts/test-stable.sh

# Five race-instrumented runs of the whole database tier take longer than the per-package default.
STABLE_FULL_TIMEOUT ?= 14400s

.PHONY: test-stable-full
test-stable-full:
	@STABLE_FULL=1 STABLE_TIMEOUT=$(STABLE_FULL_TIMEOUT) TEST_POSTGRES_PARALLEL=$(TEST_POSTGRES_PARALLEL) STABLE_TAGS=$(ALL_TEST_TAGS) bash .github/scripts/test-stable.sh

.PHONY: test-e2e
test-e2e:
	@if [ -d test/e2e ]; then $(GO) test $(TEST_E2E_PKGS) -tags=e2e -count=1 -timeout 600s; else echo "no end-to-end suite under test/e2e yet"; fi

.PHONY: test
test:
	$(MAKE) --no-print-directory test-unit
	$(MAKE) --no-print-directory test-postgres
	$(MAKE) --no-print-directory test-integration

POSTGRES_SHARD_TARGETS := $(addprefix _test-postgres-shard-,$(shell seq 1 $(POSTGRES_SHARDS)))

# Routers built in tests start the platform tracer, whose default exporter would dial localhost:4317 for the whole run.
test-ci test-postgres test-integration test-stable test-stable-full: export OTEL_TRACES_EXPORTER ?= none

# The unit tier runs with the race detector. The Docker tiers run without it here, which halves their time; make
# test-stable-full runs every tier with it before a release.
DOCKER_TIER_RACE ?=

.PHONY: _test-unit-ci _test-postgres-ci _test-server-ci _test-integration-ci $(POSTGRES_SHARD_TARGETS)
_test-unit-ci: | .coverage
	$(GO) test ./... -race -count=1 -timeout 300s -coverpkg=$(COVER_PKG_LIST) -coverprofile=.coverage/unit.out
_test-postgres-ci: $(POSTGRES_SHARD_TARGETS) _test-server-ci
$(POSTGRES_SHARD_TARGETS): _test-postgres-shard-%: | .coverage
	@GO=$(GO) RACE=$(DOCKER_TIER_RACE) COVERPKG=$(COVER_PKG_LIST) bash .github/scripts/test-postgres-shard.sh $* $(POSTGRES_SHARDS) .coverage/postgres-$*.out
_test-server-ci: | .coverage
	$(GO) test ./cmd/server/... ./cmd/reconciler/... -tags=integration $(DOCKER_TIER_RACE) -count=1 -timeout 900s \
	  -coverpkg=$(COVER_PKG_LIST) -coverprofile=.coverage/server.out
_test-integration-ci: | .coverage
	$(GO) test $(TEST_INT_PKGS) -tags=integration $(DOCKER_TIER_RACE) -count=1 -timeout 900s \
	  -coverpkg=$(COVER_PKG_LIST) -coverprofile=.coverage/integration.out

.PHONY: test-ci
test-ci: | .coverage
	@rm -f .coverage/*.out
	$(MAKE) --no-print-directory -j$(shell echo $$(($(POSTGRES_SHARDS) + 3))) _test-unit-ci _test-postgres-ci _test-integration-ci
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

# The test PKI of the local and blackbox stacks (test/e2e/pkisrv): a static linux binary the pki container mounts.
# It is built for the host's architecture, which is the Docker VM's. build/pki is where it writes the trust files.
PKISRV_BIN ?= build/pkisrv

.PHONY: pkisrv
pkisrv:
	@mkdir -p build/pki
	@chmod 755 build/pki
	CGO_ENABLED=0 GOOS=linux $(GO) build -o $(PKISRV_BIN) ./test/e2e/pkisrv

# The Document Scan Service stub of the local and blackbox stacks (test/e2e/scanstub), mounted as pkisrv is.
SCANSTUB_BIN ?= build/scanstub

.PHONY: scanstub
scanstub:
	@mkdir -p build
	CGO_ENABLED=0 GOOS=linux $(GO) build -o $(SCANSTUB_BIN) ./test/e2e/scanstub

# PKI_USER makes the files the PKI writes the host user's.
.PHONY: docker-up
docker-up: pkisrv scanstub
	PKI_USER=$$(id -u):$$(id -g) PKISRV_BIN=$(abspath $(PKISRV_BIN)) SCANSTUB_BIN=$(abspath $(SCANSTUB_BIN)) docker compose up -d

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

# Blackbox stack (scripts/blackbox.sh): the compose dependencies under their own
# project and host ports, the real Catalog Admin and Org & Membership, WireMock for
# the other peers (test/stubs) and the server and
# worker binaries on the host. It stays up between `make hurl` runs and other
# suites that reuse BLACKBOX_URL, until `make blackbox-down`.
BLACKBOX_PROJECT             ?= tender-blackbox
BLACKBOX_DIR                 ?= build/blackbox
BLACKBOX_HTTP_PORT           ?= 28080
BLACKBOX_METRICS_PORT        ?= 29090
BLACKBOX_WORKER_METRICS_PORT ?= 29091
BLACKBOX_POSTGRES_PORT       ?= 25442
BLACKBOX_PGBOUNCER_PORT      ?= 26442
BLACKBOX_VALKEY_PORT         ?= 26382
BLACKBOX_FLOCI_PORT          ?= 24568
BLACKBOX_MINIO_PORT          ?= 29002
BLACKBOX_OPENBAO_PORT        ?= 28202
BLACKBOX_TSA_PORT            ?= 23004
BLACKBOX_AUGMENTER_PORT      ?= 23005
BLACKBOX_PUSHGATEWAY_PORT    ?= 29092
BLACKBOX_WIREMOCK_PORT       ?= 28089
BLACKBOX_ORG_MEMBERSHIP_PORT ?= 28091
BLACKBOX_CATALOG_PORT        ?= 28092
BLACKBOX_SCANSTUB_PORT       ?= 23006
BLACKBOX_URL                 ?= http://localhost:$(BLACKBOX_HTTP_PORT)
HURL_REPORT_DIR              ?= build/hurl
export BLACKBOX_PROJECT BLACKBOX_DIR BLACKBOX_HTTP_PORT BLACKBOX_METRICS_PORT BLACKBOX_WORKER_METRICS_PORT \
	BLACKBOX_POSTGRES_PORT BLACKBOX_PGBOUNCER_PORT BLACKBOX_VALKEY_PORT BLACKBOX_FLOCI_PORT BLACKBOX_MINIO_PORT \
	BLACKBOX_OPENBAO_PORT BLACKBOX_TSA_PORT BLACKBOX_AUGMENTER_PORT BLACKBOX_PUSHGATEWAY_PORT BLACKBOX_WIREMOCK_PORT \
	BLACKBOX_ORG_MEMBERSHIP_PORT BLACKBOX_CATALOG_PORT BLACKBOX_SCANSTUB_PORT BLACKBOX_URL HURL_REPORT_DIR

.PHONY: blackbox
blackbox: build pkisrv scanstub
	bash scripts/blackbox.sh up

.PHONY: blackbox-down
blackbox-down:
	bash scripts/blackbox.sh down

.PHONY: hurl
hurl:
	@command -v hurl >/dev/null || { echo "hurl is not installed: brew install hurl, or a release binary from https://github.com/Orange-OpenSource/hurl/releases"; exit 1; }
	@bash scripts/blackbox.sh status >/dev/null || $(MAKE) --no-print-directory blackbox
	bash test/hurl/run.sh

.PHONY: hurl-coverage
hurl-coverage:
	@python3 test/hurl/coverage.py

# Schemathesis over api/openapi.yaml against the blackbox stack: schemathesis.toml
# (seed, one worker, phases, expected statuses) and test/schemathesis (run script,
# hooks, the baseline of recorded findings). JUnit in build/schemathesis.
SCHEMATHESIS_VERSION    ?= 4.33.2
SCHEMATHESIS_REPORT_DIR ?= build/schemathesis
export SCHEMATHESIS_VERSION SCHEMATHESIS_REPORT_DIR

.PHONY: schemathesis
schemathesis:
	@command -v uvx >/dev/null || { echo "uvx is not installed: brew install uv, or https://docs.astral.sh/uv/getting-started/installation/"; exit 1; }
	@bash scripts/blackbox.sh status >/dev/null || $(MAKE) --no-print-directory blackbox
	bash test/schemathesis/run.sh

# The image as CI builds, scans and smoke-tests it. The private module token
# comes from GO_PRIVATE_TOKEN, or from the GitHub CLI's login.
IMAGE_TAG     ?= tender-service-local
TRIVY_VERSION ?= 0.70.0

.PHONY: image
image:
	@token="$${GO_PRIVATE_TOKEN:-$$(gh auth token 2>/dev/null)}"; \
	if [ -z "$$token" ]; then echo "set GO_PRIVATE_TOKEN or log in with gh auth login"; exit 1; fi; \
	GO_PRIVATE_TOKEN="$$token" docker build --secret id=go_private_token,env=GO_PRIVATE_TOKEN \
		--build-arg BUILD_VERSION=$(BUILD_VERSION) -t $(IMAGE_TAG) .

.PHONY: image-scan
image-scan: image
	docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -v "$(CURDIR)/.trivyignore:/.trivyignore:ro" \
		-v trivy-cache:/root/.cache/trivy aquasec/trivy:$(TRIVY_VERSION) image \
		--severity CRITICAL,HIGH,UNKNOWN --ignore-unfixed --pkg-types os,library \
		--ignorefile /.trivyignore --exit-code 1 $(IMAGE_TAG)

.PHONY: image-smoke
image-smoke: image
	IMAGE_TAG=$(IMAGE_TAG) BINARY=server bash .github/scripts/smoke-tests.sh
	IMAGE_TAG=$(IMAGE_TAG) BINARY=worker ENTRYPOINT=/worker bash .github/scripts/smoke-tests.sh
	IMAGE_TAG=$(IMAGE_TAG) BINARY=reconciler ENTRYPOINT=/reconciler bash .github/scripts/smoke-tests.sh
	IMAGE_TAG=$(IMAGE_TAG) BINARY=migrate ENTRYPOINT=/migrate bash .github/scripts/smoke-tests.sh

.PHONY: clean
clean:
	rm -rf bin .coverage coverage.out

# ---------------------------------------------------------------- gates

.PHONY: check
check: fmt-check vet lint arch-lint platform-guards sqlc-check mocks-check test-unit

.PHONY: ci
ci: tidy fmt-check vet lint arch-lint platform-guards sqlc-check mocks-check test-ci cover-check-pkg alerts-check build

# Every CI check that needs no AWS access, run before a push so CI does not
# fail on something a local run would have caught. The stability repeat
# (test-stable) is separate and runs once after a large piece of work.
.PHONY: ci-local
ci-local: mod-verify lint-workflows vuln-check ci test-e2e hurl schemathesis metrics-lint helm-check schema-validate image-scan image-smoke
