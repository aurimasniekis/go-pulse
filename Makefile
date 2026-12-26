SHELL        := /usr/bin/env bash
GO           ?= go
VERSION      ?= $(shell git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo dev)
COMMIT       ?= $(shell git rev-parse --short HEAD 2>/dev/null)
PKG          := github.com/aurimasniekis/go-pulse
GO_LDFLAGS   := -s -w -X $(PKG)/internal/app.Version=$(VERSION) -X $(PKG)/internal/app.Commit=$(COMMIT)
IMAGE        ?= pulsed:local
# Nested Go modules: ./... in the root skips them, so vet, race, lint and vuln run in each (docs/RELEASING.md).
MODULES      := pkg/pulse/pulseoutbox
GITLEAKS     ?= $(GO) run github.com/zricethezav/gitleaks/v8@v8.30.1
GOVULNCHECK  ?= $(GO) run golang.org/x/vuln/cmd/govulncheck@v1.9.0
DEV          := docker compose -f deploy/compose.dev.yaml -p pulse-dev

.DEFAULT_GOAL := help
.PHONY: help api test-nft test-acme test-s3 drill sdk-test sdk-build test-sdk-interop web web-dev build build-go test race test-cost fuzz vet lint vuln secrets web-test check image dev-up dev-down dev-logs dev-reset dev-admin spike e2e screenshots site site-dev clean

help: ## List targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# ---- build -------------------------------------------------------------------

web: ## Build the web UI into internal/ui/dist (embedded into the binary)
	cd web && pnpm install --frozen-lockfile && pnpm build

web-dev: ## Vite dev server (proxies /api to PULSE_API, default 127.0.0.1:8080)
	cd web && pnpm dev

build: web build-go ## Build UI + pulsed + pulse into bin/

build-go: ## Build pulsed and pulse without rebuilding the UI
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(GO_LDFLAGS)" -o bin/pulsed ./cmd/pulsed
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(GO_LDFLAGS)" -o bin/pulse ./cmd/pulse

image: ## Build the container image for the local platform ($(IMAGE))
	docker buildx build --load -t $(IMAGE) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) .

# ---- checks ------------------------------------------------------------------

api: ## Regenerate api/*.openapi.json and the UI's TypeScript types
	$(GO) run ./cmd/pulsed openapi --out-dir api
	cd web && pnpm gen:api

vet: ## go vet
	$(GO) vet ./...
	@set -e; for m in $(MODULES); do echo "go vet ($$m)"; (cd $$m && $(GO) vet ./...); done

test: vet race ## go vet + race tests (embedded nats-server)

race: ## Go tests with the race detector
	$(GO) test -race -count=1 ./...
	@set -e; for m in $(MODULES); do echo "go test -race ($$m)"; (cd $$m && $(GO) test -race -count=1 ./...); done

test-cost: ## Timing gates without -race: the cost model's budget attacks, calibration and fuzz seeds against the real 50 ms bound (x3), the States tick latency (p99 < 100 ms)
	$(GO) test -count=3 -run 'TestBuiltinsEndByBudget|TestCostCalibration|TestEstimateCalibration|TestRegexBound|TestRegexCompileCost|FuzzEval' ./internal/states/expr/
	$(GO) test -v -count=1 -run 'TestTickLatency' ./internal/states/

fuzz: ## Fuzz the state expression sandbox for 30 s (each evaluation must stay under 50 ms)
	$(GO) test -run='^$$' -fuzz=FuzzEval -fuzztime=30s ./internal/states/expr

lint: ## golangci-lint
	golangci-lint run ./...
	@set -e; for m in $(MODULES); do echo "golangci-lint ($$m)"; (cd $$m && golangci-lint run ./...); done

vuln: ## govulncheck
	$(GOVULNCHECK) ./...
	@set -e; for m in $(MODULES); do echo "govulncheck ($$m)"; (cd $$m && $(GOVULNCHECK) ./...); done

secrets: ## gitleaks over the git history (ignores user git config: forced colour breaks its parser)
	GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 $(GITLEAKS) git --redact --config .gitleaks.toml .

web-test: ## Web typecheck + vitest (the e2e specs import sdk/ts, so its dependencies are installed first)
	cd sdk/ts && pnpm install --frozen-lockfile --silent
	cd web && pnpm typecheck && pnpm test

check: lint test web-test vuln secrets ## Everything CI runs (except e2e)

# ---- dev stack ---------------------------------------------------------------

deploy/.dev/master.key:
	@mkdir -p deploy/.dev
	@umask 022; openssl rand -hex 32 > $@
	@echo "generated dev master key $@ (dev only, gitignored)"

deploy/.dev/age.key:
	@mkdir -p deploy/.dev
	@umask 077; $(GO) run ./cmd/pulsed backup keygen > $@ 2>/dev/null
	@grep '^# public key: ' $@ | sed 's/^# public key: //' > deploy/.dev/age.pub
	@echo "generated dev backup identity $@ (dev only, gitignored; restore with it from the Backups page)"

dev-up: deploy/.dev/master.key deploy/.dev/age.key ## Start the dev stack (init, nats, pulsed, alloy, seaweedfs)
	$(DEV) up -d --build --wait

dev-admin: ## Print a one-time setup link for the dev stack's first dashboard administrator
	$(DEV) exec -T pulsed pulsed admin bootstrap

dev-down: ## Stop the dev stack
	$(DEV) down

dev-logs: ## Follow dev stack logs
	$(DEV) logs -f --tail=200

dev-reset: ## Stop the dev stack and delete its volumes
	$(DEV) down -v

test-nft: ## banagent against real nftables in a privileged Linux container (needs Docker)
	./scripts/test-nft.sh

test-acme: ## ACME DNS-01 against pebble, NATS reload and served-cert check (needs Docker)
	./scripts/test-acme.sh

sdk/python/.venv:
	python3 -m venv sdk/python/.venv
	sdk/python/.venv/bin/pip install -q -e 'sdk/python[test]'

sdk-test: sdk/python/.venv ## Python and TS SDK unit tests (conformance vectors)
	sdk/python/.venv/bin/pytest -q sdk/python/tests
	cd sdk/ts && pnpm install --frozen-lockfile --silent && pnpm -s typecheck && pnpm -s test

sdk-build: ## Build the TS SDK (dist/, including the browser bundle the e2e uses)
	cd sdk/ts && pnpm install --frozen-lockfile --silent && pnpm -s build

test-sdk-interop: sdk/python/.venv ## Go ↔ Python ↔ TS (node tls:// and ws://) interop against a real server
	cd sdk/ts && pnpm install --frozen-lockfile --silent && pnpm -s build
	$(GO) test -tags interop -count=1 -v ./internal/sdktest/

drill: ## Restore drill: restored events keep their original timestamps (embedded NATS; no Docker)
	$(GO) test -race -count=1 -v -run TestRestoreDrill ./internal/backup/

test-s3: ## Backups against a real S3 service (SeaweedFS in Docker)
	$(GO) test -tags s3 -race -count=1 -v -run TestS3 ./internal/backup/

spike: ## Sizing spike: ~10 GB / 5k subjects into NATS under mem_limit 900m (heavy; run only when intended)
	./scripts/spike.sh

e2e: sdk-build ## Playwright against the dev stack (make dev-up first)
	cd web && pnpm e2e

screenshots: ## Regenerate site/public/screenshots from a fresh, fictional pulse-docs stack (~75 min, Docker)
	./scripts/screenshots.sh

site: ## Build the documentation website (site/, VitePress) into site/.vitepress/dist
	cd site && pnpm install --frozen-lockfile && pnpm build

site-dev: ## Documentation website dev server
	cd site && pnpm install --frozen-lockfile && pnpm dev

clean: ## Remove build output
	rm -rf bin dist internal/ui/dist/assets internal/ui/dist/index.html
