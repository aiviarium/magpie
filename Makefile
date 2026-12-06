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
	./cli ./config ./install ./slicectl ./release ./backup ./backups ./dbdump ./sqlite/... ./internal/codes ./internal/deprule ./internal/dyn ./internal/ids ./internal/names ./internal/plain ./internal/rank ./internal/signal

.PHONY: help go-check build vet lint fmt-check test test-pg gen gen-check pg-up pg-down dev-hub dist sh-check replica-deps replica-check replica-bundle

help:
	@echo "go-check       build, vet, lint, gofmt, the generated files and the unit tests (CI's check and test jobs)"
	@echo "test           the unit tests, which need no Postgres"
	@echo "test-pg        every test, on Postgres (make pg-up first)"
	@echo "gen            write the files generated from interfaces/: vectors, docs and packages/api"
	@echo "pg-up, pg-down a local Postgres for the tests ($(PG_NAME) on 127.0.0.1:$(PG_PORT))"
	@echo "dev-hub        the dev host on a fresh database of MAGPIE_TEST_POSTGRES (FRONTEND=DIR serves a client's build); prints one line of JSON"
	@echo "dist           the release's files in $(DIST): magpie for each system, install.sh, release.json, SHA256SUMS"
	@echo "sh-check       sh -n and shellcheck (when installed) on install.sh"
	@echo "replica-check  the replica's lint, types and bun tests, and that replica/bundle is current"
	@echo "replica-bundle build replica/bundle from packages/replica"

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
	interfaces/heron/generate.sh
	cd interfaces && $(GO) run ./cmd/gen

gen-check:
	interfaces/heron/generate.sh --check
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

# The live documents' replica, packages/replica, on Bun: its checks, and
# the bundle in replica/bundle that magpie embeds, which replica-check
# finds stale when it differs from a fresh build.
BUN ?= bun

replica-deps:
	cd packages/replica && $(BUN) install --frozen-lockfile

replica-check: replica-deps
	cd packages/replica && $(BUN) run check
	cp replica/bundle/main.js replica/.bundle-committed.js
	cd packages/replica && $(BUN) run build >/dev/null
	@if ! cmp -s replica/bundle/main.js replica/.bundle-committed.js; then \
	  mv replica/.bundle-committed.js replica/bundle/main.js; \
	  echo "replica/bundle is stale: run make replica-bundle and commit it"; exit 1; fi
	rm -f replica/.bundle-committed.js

replica-bundle: replica-deps
	cd packages/replica && $(BUN) run build

dev-hub:
	$(GO) run ./cmd/devhub $(if $(FRONTEND),-frontend $(FRONTEND))

# The release: magpie for every system, from one Linux machine (no C), and
# the files install.sh and the upgrader read beside them, and the client
# package as a tarball.
DIST    ?= dist
VERSION ?= $(shell git describe --tags --match 'v*' 2>/dev/null | sed 's/^v//')
COMMIT  ?= $(shell git rev-parse HEAD 2>/dev/null)
RELEASE_TARGETS = linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64
LDFLAGS = -s -w -X main.version=$(or $(VERSION),0.0.0-dev+$(shell git rev-parse --short HEAD)) -X main.commit=$(COMMIT)
HOST_TARGET = $(shell $(GO) env GOHOSTOS)-$(shell $(GO) env GOHOSTARCH)$(if $(filter windows,$(shell $(GO) env GOHOSTOS)),.exe)

dist:
	@mkdir -p $(DIST)
	@for t in $(RELEASE_TARGETS); do os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  echo "magpie-$$os-$$arch$$ext"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/magpie-$$os-$$arch$$ext ./cmd/magpie || exit 1; done
	cp install.sh $(DIST)/
	$(DIST)/magpie-$(HOST_TARGET) version --json > $(DIST)/release.json
	@# The client package, @aiviarium/magpie-api, as magpie-api-VERSION.tgz,
	@# packed from a staging copy (.pack/) with the release's version. A dev
	@# build (DEV_SHA, for the rolling prerelease of main) versions it
	@# 0.0.0-dev.<sha> and names it with the stamp.
	@if [ -n "$$DEV_SHA" ]; then v=0.0.0-dev.$$DEV_SHA; s=$$DEV_SHA; \
	else v=$$(jq -r .version $(DIST)/release.json); s=$$v; fi; \
	mkdir -p .pack/api && cp -R packages/api/. .pack/api/; \
	jq --arg v "$$v" '.version = $$v | del(.private)' packages/api/package.json > .pack/api/package.json; \
	(cd .pack/api && npm pack --silent --pack-destination ../../$(DIST) >/dev/null); \
	cd $(DIST) && for f in aiviarium-magpie-api-*.tgz; do mv "$$f" "magpie-api-$$s.tgz"; done
	cd $(DIST) && sha256sum magpie-* install.sh release.json > SHA256SUMS

sh-check:
	sh -n install.sh scripts/test-install.sh
	@if command -v shellcheck >/dev/null; then shellcheck install.sh scripts/test-install.sh; fi
