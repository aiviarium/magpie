# Magpie: one Go module at the root, with the generated client package in
# packages/api. Every job of .github/workflows/ci.yml is one target here,
# and runs the same way on a laptop.

GO        ?= go
LINT      ?= golangci-lint
# Pinned so the lint findings stay stable from run to run, as CI installs it.
LINT_VERSION ?= v2.14.0
# Unit tests are bounded: nothing may stall. The bound is for hangs, not speed.
TEST_TIMEOUT ?= 3m

# The Postgres the tests clone their databases from.
PG_NAME  ?= magpie-pg
PG_PORT  ?= 55434
PG_IMAGE ?= postgres:17-alpine
PG_URL   ?= postgres://magpie:magpie-test@127.0.0.1:$(PG_PORT)/postgres?sslmode=disable

# The packages whose tests need no Postgres; the rest run in test-pg.
UNIT = ./api ./seal/... ./jobs/... ./events/... ./filter/... ./interfaces/... \
	./internal/codes ./internal/deprule ./internal/dyn ./internal/ids ./internal/names ./internal/plain ./internal/rank ./internal/signal

.PHONY: help go-check build vet lint fmt-check test test-pg gen gen-check pg-up pg-down

help:
	@echo "go-check       build, vet, lint, gofmt, the generated files and the unit tests (CI's check and test jobs)"
	@echo "test           the unit tests, which need no Postgres"
	@echo "test-pg        every test, on Postgres (make pg-up first)"
	@echo "gen            write the files generated from interfaces/: vectors, docs and packages/api"
	@echo "pg-up, pg-down a local Postgres for the tests ($(PG_NAME) on 127.0.0.1:$(PG_PORT))"

go-check: build vet fmt-check lint gen-check test

build:
	$(GO) build ./...

vet:
	$(GO) vet ./...

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

lint:
	@if command -v $(LINT) >/dev/null 2>&1; then L=$(LINT); else L="$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(LINT_VERSION)"; fi; \
	$$L run ./...

test:
	$(GO) test -race -timeout $(TEST_TIMEOUT) $(UNIT)

test-pg:
	MAGPIE_TEST_POSTGRES=$${MAGPIE_TEST_POSTGRES:-$(PG_URL)} $(GO) test -race -timeout $(TEST_TIMEOUT) ./...

gen:
	cd interfaces && $(GO) run ./cmd/gen

gen-check:
	cd interfaces && $(GO) run ./cmd/gen -check

pg-up:
	@if ! docker inspect $(PG_NAME) >/dev/null 2>&1; then \
	  docker run -d --name $(PG_NAME) -e POSTGRES_USER=magpie -e POSTGRES_PASSWORD=magpie-test \
	    -p 127.0.0.1:$(PG_PORT):5432 $(PG_IMAGE) -c fsync=off -c synchronous_commit=off -c full_page_writes=off >/dev/null; \
	else docker start $(PG_NAME) >/dev/null; fi
	@for i in $$(seq 1 60); do docker exec $(PG_NAME) pg_isready -U magpie -q && break; sleep 0.5; done; \
	docker exec $(PG_NAME) pg_isready -U magpie -q || { echo "Postgres did not start within 30 s; see docker logs $(PG_NAME)"; exit 1; }
	@echo "export MAGPIE_TEST_POSTGRES='$(PG_URL)'"

pg-down:
	docker rm -f $(PG_NAME) >/dev/null 2>&1 || true
