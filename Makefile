# AgentGate — the only entry points (Reuse Registry: Make targets).
# Each service is skipped until its project file exists, so the build stays
# green while services are scaffolded one by one; real failures still fail.

SHELL := bash
# .SHELLFLAGS is not the protection it looks like. It needs GNU Make 3.82;
# macOS ships 3.81, which ignores it, so locally every recipe runs as plain
# `bash -c` (no -e, -u or pipefail) while CI's Make 4 applies it. The
# permissive environment is the local one, where you form your belief about
# what a recipe does. Recipes must not rely on it: a recipe whose failure
# handling matters sets its own flags (bench does). Rolling that out to the
# other recipes is its own step (Ivan, 2026-12-31, SPEC-003 5a).
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

PY_SERVICES := control-plane harness

# Versions (ADR-116), one source each:
#   Go            → the `go` line of gateway/go.mod (CI reads it via go-version-file)
#   golangci-lint → GOLANGCI_LINT_VERSION below (CI installs it via `make install-lint`)
GO_TOOLCHAIN := go$(shell awk '/^go /{print $$2}' gateway/go.mod 2>/dev/null)
GOLANGCI_LINT_VERSION ?= v2.14.0

# Local stack (SPEC-002/3b). Compose interpolates GO_VERSION for the gateway
# image build on every command (even `down` and `config`), so export it.
GO_VERSION := $(GO_TOOLCHAIN:go%=%)
export GO_VERSION
COMPOSE := docker compose -f infra/compose/compose.yml

# Database for `make migrate` (SPEC-002/4b): defaults to the `make dev`
# PostgreSQL, with the same dev-only placeholder credentials as compose.yml.
# Set DATABASE_URL in the environment to migrate another database. Recipes
# must never echo it: it can hold a real password.
DATABASE_URL ?= postgres://strata:strata@127.0.0.1:5432/strata?sslmode=disable

.PHONY: help install-lint lint test test-cold bench dev dev-down dev-logs dev-seed migrate fakepsp chaos export-docs check-docs

help: ## List the make targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-13s %s\n", $$1, $$2}'

install-lint: ## Install the pinned golangci-lint, built with the pinned Go
	GOTOOLCHAIN=$(GO_TOOLCHAIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

lint: ## Lint every scaffolded service
	@if [ -f gateway/go.mod ]; then \
	  have=$$(golangci-lint version --short 2>/dev/null || echo none); \
	  if [ "$$have" != "$(GOLANGCI_LINT_VERSION:v%=%)" ]; then \
	    echo "golangci-lint $$have installed, $(GOLANGCI_LINT_VERSION) required: run make install-lint" >&2; exit 1; \
	  fi; \
	  echo "== gateway"; (cd gateway && GOTOOLCHAIN=$(GO_TOOLCHAIN) golangci-lint run ./...); \
	fi
	@for s in $(PY_SERVICES); do \
	  if [ -f $$s/pyproject.toml ]; then echo "== $$s"; (cd $$s && uv run ruff check .); fi; \
	done
	@if [ -f console/package.json ]; then echo "== console"; (cd console && npm ci --no-audit --no-fund && npm run lint); fi
	@echo "== scripts"; python3 -m py_compile scripts/*.py scripts/chaos/*.py
	@if [ -f infra/compose/compose.yml ]; then \
	  echo "== compose"; \
	  command -v docker >/dev/null || { echo "docker CLI not found: needed to validate infra/compose/compose.yml" >&2; exit 1; }; \
	  $(COMPOSE) config -q; \
	fi
	@$(MAKE) --no-print-directory check-docs

# `make test` keeps Go's test cache: it is the inner loop, and caching is what
# makes it usable. The gates run `make test-cold` instead (/verify and CI), so
# a cached pass can never reach a merge. That matters more here than usual:
# the gateway tests depend on a live PostgreSQL and applied migrations, which
# the cache can't see, so a cached PASS can be stale in a way it can't detect.
#
# Two different meanings of -count; don't collapse one into the other:
#   -count=1         disables caching for this run (what test-cold adds)
#   -race -count=5   repeats each test to shake out flakes (ad hoc, by hand)
# Prefer -count=1 over `go clean -testcache`, which discards every cached
# result, related or not, and makes the next inner-loop run slow.
GO_TEST_FLAGS ?=

test: ## Run every scaffolded service's tests (Go test cache allowed: inner loop)
	@if [ -f gateway/go.mod ]; then echo "== gateway"; (cd gateway && GOTOOLCHAIN=$(GO_TOOLCHAIN) go test -race $(GO_TEST_FLAGS) ./...); fi
	@for s in $(PY_SERVICES); do \
	  if [ -f $$s/pyproject.toml ]; then echo "== $$s"; (cd $$s && uv run pytest) || [ $$? -eq 5 ]; fi; \
	done
	@if [ -f console/package.json ]; then echo "== console"; (cd console && npm ci --no-audit --no-fund && npm test); fi
	@echo "== scripts"; python3 -m unittest discover -s scripts -p 'test_*.py'

# A gate must not pass with every integration test skipped: with Docker down,
# `go test` prints `ok` for a package whose tests all skipped. So test-cold
# refuses to start without Docker, and STRATA_REQUIRE_DOCKER=1 makes testutil
# fail rather than skip (as CI already does), in case Docker goes away
# mid-run. `make test`, the inner loop, still skips (SPEC-002 11a).
test-cold: ## Run every test with the Go test cache off (the gate: /verify and CI); needs Docker
	@docker info >/dev/null 2>&1 || { echo "Docker is not running: start Docker Desktop (test-cold is a gate and won't skip the integration tests)" >&2; exit 1; }
	@STRATA_REQUIRE_DOCKER=1 $(MAKE) --no-print-directory test GO_TEST_FLAGS=-count=1

# Baseline for P6, ADR-119's evidence (SPEC-002/8b-ii) and the before/after
# for SPEC-002/10a-ii. Never under -race, not in CI (runners are too noisy).
# Refuses uncommitted changes in gateway/ or this Makefile (it holds the
# settings), so the printed SHA is what ran. Uncontended runs at full
# settings (the numbers P6 cites); the two k-sweeps (contended: duplicates of
# one key; concurrent-settled: distinct keys) at reduced ones (they measure
# shape). Then mandate verification (SPEC-003 AC7: ns/op plus p50/p99/max;
# needs no Docker), the cart freshness check with its nonce claim
# (PostgreSQL, SPEC-003 5b-i), concurrent claims of distinct cart nonces
# (retries/claim; ADR-131's young-index risk) and the decision insert
# (PostgreSQL; SPEC-003 5a). Output is also saved to bench-<sha>.txt for
# benchstat. bench_go takes the bench flags, then the package; each
# benchmark's package is pinned in scripts/test_make_recipes.py, because a
# wrong package runs nothing and exits 0.
#
# STRATA_REQUIRE_DOCKER=1, as in test-cold: a benchmark whose testutil
# container is unreachable would otherwise skip and print no figure for
# itself. It must fail instead (Ivan, 2026-12-31: the silent-guard shape).
# Don't remove it to "tidy" the line.
#
# Failure handling. bench is not a CI target, so this gates no merge: it is
# about whether the recorded figures can be trusted, including the ones the
# dissertation quotes (P6). A failed benchmark makes `make bench` exit
# non-zero, and the remaining benchmarks still run, so one run gives the
# whole figure file rather than a partial one. Don't "simplify" this to &&.
#
# How: bench_run appends each call to the file on its own (tee -a) and
# records a failure in rc. Nothing wraps all the calls in one pipe, because
# rc set inside a piped group is set in a subshell and lost. pipefail is set
# in the recipe, not taken from .SHELLFLAGS (see the top of this file), so
# `go test | tee` reports go's status rather than tee's.
# scripts/test_make_recipes.py runs this recipe with a failing benchmark and
# checks both halves: the exit status, and that later benchmarks still ran.
bench_go = (cd gateway && STRATA_REQUIRE_DOCKER=1 GOTOOLCHAIN=$(GO_TOOLCHAIN) go test -run '^$$' -timeout 60m $(1) $(2))
bench_run = { $(call bench_go,$(1),$(2)) 2>&1 | tee -a "$$out"; } || rc=1
bench: ## Benchmark POST /v1/payments (with/without Redis, settled on fake/internal rail, contended and concurrent-settled sweeps), mandate verification and freshness, concurrent cart nonce claims, and the decision insert; needs Docker
	@docker info >/dev/null 2>&1 || { echo "Docker is not running: start Docker Desktop" >&2; exit 1; }
	@if [ -n "$$(git status --porcelain -- gateway Makefile)" ]; then echo "bench: gateway/ or Makefile has uncommitted changes; commit first so the SHA matches" >&2; exit 1; fi
	@set -o pipefail; out=bench-$$(git rev-parse --short HEAD).txt; rc=0; : > "$$out"; \
	{ \
	  echo "commit: $$(git rev-parse HEAD)"; \
	  echo "date: $$(date -u +%Y-%m-%dT%H:%M:%SZ)"; \
	  echo "host: $$(uname -srm)"; \
	  if command -v sysctl >/dev/null; then echo "machine: $$(sysctl -n hw.model 2>/dev/null), $$(sysctl -n machdep.cpu.brand_string 2>/dev/null), $$(sysctl -n hw.ncpu 2>/dev/null) cores, $$(( $$(sysctl -n hw.memsize 2>/dev/null || echo 0) / 1073741824 )) GiB"; fi; \
	  echo "docker: $$(docker info --format '{{.NCPU}} CPUs, {{.MemTotal}} B, server {{.ServerVersion}}')"; \
	  echo "go: $$(cd gateway && GOTOOLCHAIN=$(GO_TOOLCHAIN) go version)"; \
	} 2>&1 | tee -a "$$out"; \
	$(call bench_run,-bench '^BenchmarkCreatePayment$$' -benchtime 2000x -count 5,./internal/payments); \
	$(call bench_run,-bench '^BenchmarkCreatePaymentSettled$$' -benchtime 2000x -count 5,./internal/payments); \
	$(call bench_run,-bench '^BenchmarkCreatePaymentContended$$' -benchtime 200x -count 3,./internal/payments); \
	$(call bench_run,-bench '^BenchmarkCreatePaymentConcurrentSettled$$' -benchtime 200x -count 3,./internal/payments); \
	$(call bench_run,-bench '^BenchmarkVerifyCart$$' -count 5,./internal/mandate); \
	$(call bench_run,-bench '^BenchmarkCheckCart$$' -benchtime 2000x -count 5,./internal/mandate); \
	$(call bench_run,-bench '^BenchmarkClaimCartNonceConcurrent$$' -benchtime 200x -count 3,./internal/idem); \
	$(call bench_run,-bench '^BenchmarkInsert$$' -benchtime 2000x -count 5,./internal/decision); \
	echo "saved $$out"; \
	if [ "$$rc" -ne 0 ]; then echo "bench: at least one benchmark failed; its FAIL is in $$out" >&2; fi; \
	exit "$$rc"

dev: ## Start the local stack (gateway, PostgreSQL 16, Redis 7) and wait until /readyz is 200
	@docker info >/dev/null 2>&1 || { echo "Docker is not running: start Docker Desktop" >&2; exit 1; }
	$(COMPOSE) up -d --build --wait --wait-timeout 120
	@for i in $$(seq 30); do \
	  if curl -fsS http://127.0.0.1:8080/readyz; then echo; exit 0; fi; \
	  sleep 1; \
	done; \
	curl -sS http://127.0.0.1:8080/readyz >&2 || true; \
	echo "gateway not ready after 30 s; its last log lines (the reason, in its own words):" >&2; \
	$(COMPOSE) logs --no-log-prefix --tail 3 gateway >&2 || true; \
	echo "full logs: make dev-logs" >&2; exit 1

dev-down: ## Stop the local stack (keeps the pgdata volume)
	$(COMPOSE) down

dev-logs: ## Follow the local stack's logs (Ctrl-C to stop)
	$(COMPOSE) logs -f

# Dev-only accounts for `make chaos` (infra/compose/seed.sql). Idempotent.
# Needs the stack's PostgreSQL up and migrated.
dev-seed: ## Insert the dev-only chaos accounts into the make dev database
	$(COMPOSE) exec -T postgres psql -X -q -v ON_ERROR_STOP=1 -U strata -d strata < infra/compose/seed.sql

# SPEC-002 11: crash safety (AC4) and webhook duplicates/reordering (AC5)
# against the running stack on the fake PSP. It migrates before starting the
# gateway, kills the gateway mid-settlement, restarts it and checks every
# payment resolves, then plays the PSP's side with `make fakepsp`; it
# finishes with a plain `make dev`, so the stack is left on the internal
# rail. Uses the make dev database, scoped to the payments it creates.
chaos: ## Kill, restart, duplicate and reorder webhooks; check every payment (AC4, AC5; fake PSP); needs Docker
	@docker info >/dev/null 2>&1 || { echo "Docker is not running: start Docker Desktop" >&2; exit 1; }
	python3 scripts/chaos/chaos.py

# Runs on the host with the pinned Go, not in the gateway image. The DSN is
# passed through the environment (exported for this target only), so it never
# appears in the echoed command line. Safe to run concurrently: runs are
# serialised by goose's PostgreSQL advisory lock. $(value) passes it through
# unexpanded, so a `$` in a real password isn't eaten by make.
migrate: export DATABASE_URL := $(value DATABASE_URL)
migrate: ## Apply pending schema migrations to DATABASE_URL (default: the make dev database)
	cd gateway && GOTOOLCHAIN=$(GO_TOOLCHAIN) go run ./cmd/migrate up

# Dev only (SPEC-002 11b): the fake PSP's side of an asynchronous payment,
# e.g. `make fakepsp ARGS="resolve --ref pay_<uuid> --outcome settled"`. The
# DSN is passed as for migrate. PGAPPNAME names its connections, so the
# chaos run can tell them from the gateway's. It refuses
# STRATA_ENV=production and applies no migration.
fakepsp: export DATABASE_URL := $(value DATABASE_URL)
fakepsp: ## Pend or resolve a reference at the fake PSP (dev only; ARGS="pend --ref pay_<uuid>")
	cd gateway && PGAPPNAME=fakepsp GOTOOLCHAIN=$(GO_TOOLCHAIN) go run ./cmd/fakepsp $(ARGS)

export-docs: ## Export vault specs into docs/specs (one-way, ADR-107; needs STRATA_VAULT)
	@python3 scripts/export_docs.py export

check-docs: ## Check docs/ exports are stamped and unedited (no vault needed; CI runs it)
	@python3 scripts/export_docs.py check && echo "check-docs: ok"
