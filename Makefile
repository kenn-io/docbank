# Makefile for docbank

.DEFAULT_GOAL := help

# Tag names are attacker-controlled in CI and VERSION is interpolated into
# the shell command line of build/install: strip anything outside a strict
# allowlist rather than trusting git metadata.
VERSION := $(shell (git describe --tags --always --dirty 2>/dev/null || echo dev) | tr -cd 'A-Za-z0-9._+-')
ifeq ($(VERSION),)
VERSION := dev
endif
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")

# Public PostHog ingest key, not a credential. Builds without it send no
# telemetry; kit also sends nothing unless VERSION is a plain release tag.
POSTHOG_PROJECT_KEY ?= phc_AzHd9YvuHR7M5poKzC6eW654d3SgKyBdoQPuwkWhimUf

# Who ships the binary: kenn for official direct downloads, or a package
# manager such as homebrew. A package manager makes docbank update refuse to
# replace the binary and name that package manager. Telemetry reports it too.
DISTRIBUTION ?=

LDFLAGS = -X go.kenn.io/docbank/internal/version.Version=$(VERSION) \
           -X go.kenn.io/docbank/internal/version.Commit=$(COMMIT) \
           -X go.kenn.io/docbank/internal/version.Distribution=$(DISTRIBUTION) \
           -X go.kenn.io/kit/telemetry/posthog.distribution=$(DISTRIBUTION) \
           -X go.kenn.io/kit/telemetry/posthog.projectKey=$(POSTHOG_PROJECT_KEY)

# fts5: enable the SQLite FTS5 full-text search extension
BUILD_TAGS := fts5

# gotestsum writes gotestsum/<suite>.json, which CI uploads on every run for its
# shuffle seeds. CI sets PG_SUITE so each PostgreSQL version has its own files.
PG_SUITE ?= postgres
gotestsum = mkdir -p gotestsum && scripts/with-test-tmpdir.sh go tool gotestsum --format pkgname-and-test-fails --format-icons text \
	--jsonfile gotestsum/$(1).json \
	--packages "$(2)" -- -shuffle=on

# Output directory for make homebrew.
BINDIR ?= bin

# fastgcl builds custom-gcl: golangci-lint with the plugins in .custom-gcl.yml and a
# faster engine. Each fastgcl release supports exactly one golangci-lint version,
# so update both together.
FASTGCL_VERSION := v0.0.6
CUSTOM_GCL := $(CURDIR)/.cache/golangci-lint/custom-gcl$(if $(filter Windows_NT,$(OS)),.exe)

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# docs/internal/development.md#share-the-go-build-cache-across-worktrees.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

.PHONY: build homebrew install clean test test-v openapi generate-api generate-photo-policy frontend frontend-test frontend-dev report-export-browser-test theme-contrast-browser-test photo-map-browser-test photo-tabs-browser-test docs-screenshots fmt lint lint-ci check-timing-suppressions tidy install-hooks docs-frontmatter docs-install docs-subpath-test docs-assets-test docs-build docs-serve help

build: frontend
	CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS)" -o bin/ ./cmd/docbank

# The build Homebrew formulas run: make build plus a reproducible path and
# DISTRIBUTION=homebrew, so docbank update defers to brew upgrade.
homebrew: DISTRIBUTION := homebrew
homebrew: frontend
	@mkdir -p "$(BINDIR)"
	CGO_ENABLED=1 go build -trimpath -buildvcs=false -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS)" -o "$(BINDIR)/docbank" ./cmd/docbank

install: frontend
	@mkdir -p "$(HOME)/.local/bin"
	CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS)" -o "$(HOME)/.local/bin/docbank" ./cmd/docbank

clean:
	rm -rf bin
	find internal/web/dist -mindepth 1 ! -name .keep -exec rm -rf {} +
	rm -rf frontend/dist frontend/node_modules docs/.venv .cache/golangci-lint
	rm -f custom-gcl

TEST_PACKAGES ?= ./...
TEST_RUN_ARG = $(if $(filter undefined,$(origin TEST_RUN)),,-run '$(subst ','"'"',$(value TEST_RUN))')

test:
	scripts/with-test-tmpdir.sh go test -timeout 20m -tags "$(BUILD_TAGS)" $(TEST_RUN_ARG) $(TEST_PACKAGES)

# The vault store and the areas it is made of. Each has its own backend contracts.
STORE_PACKAGES := ./internal/store ./internal/corestore ./internal/auditstore ./internal/processingstore ./internal/photostore ./internal/querystore ./internal/peoplestore ./internal/productionstore

.PHONY: backend-coverage test-pg
backend-coverage:
	go test -v -tags "$(BUILD_TAGS)" $(STORE_PACKAGES) -run '^$$' -args -backend-coverage

# Limit package and test parallelism to leave PostgreSQL connections for
# readers, schema setup, and database cleanup. Processing has its own phase
# because its long worker scenarios compete with Store for CPU and database I/O.
PG_STEPS := pgschema store backup embedded ingest checkout mailbox
# CI sets PG_SKIP=store and runs test-pg-store in a job of its own.
PG_SKIP ?=

test-pg:
	@test -n "$${DOCBANK_TEST_POSTGRES_DSN:-}" || (echo 'Set DOCBANK_TEST_POSTGRES_DSN to a disposable PostgreSQL test server' >&2; exit 1)
	@$(MAKE) --no-print-directory -j 3 $(if $(filter output-sync,$(.FEATURES)),--output-sync=target) $(addprefix test-pg-,$(filter-out $(PG_SKIP),$(PG_STEPS)))
	@$(MAKE) --no-print-directory test-pg-processing

.PHONY: $(addprefix test-pg-,$(PG_STEPS)) test-pg-processing
test-pg-pgschema:
	$(call gotestsum,$(PG_SUITE)-pgschema,./internal/store/pgschema) -race -parallel 4 -count=1 -timeout 3m -tags "$(BUILD_TAGS)"
# The full Store contract suite includes photo edits and XMP synchronization.
# It creates a database for each of about a thousand tests and takes about
# five and a half minutes on PostgreSQL 18 in CI, so allow nearly twice that.
# The packages compile together but run one at a time. Each already spreads its
# scenarios over every CPU, and together they would use up the connections.
test-pg-store:
	go test -race -tags "$(BUILD_TAGS)" -exec true $(STORE_PACKAGES)
	$(call gotestsum,$(PG_SUITE)-store,$(STORE_PACKAGES)) -p 1 -race -parallel 12 -count=1 -timeout 10m -tags "$(BUILD_TAGS)" -run 'Postgres$$'
test-pg-backup:
	$(call gotestsum,$(PG_SUITE)-backup,./internal/backupapp) -race -parallel 4 -count=1 -timeout 3m -tags "$(BUILD_TAGS)" -run 'Postgres$$'
test-pg-embedded:
	$(call gotestsum,$(PG_SUITE)-embedded,./docbank) -race -parallel 4 -count=1 -timeout 3m -tags "$(BUILD_TAGS)" -run 'Postgres$$'
test-pg-ingest:
	$(call gotestsum,$(PG_SUITE)-ingest,./internal/ingest) -race -parallel 4 -count=1 -timeout 3m -tags "$(BUILD_TAGS)" -run 'Postgres$$'
test-pg-checkout:
	$(call gotestsum,$(PG_SUITE)-checkout,./internal/api) -race -parallel 4 -count=1 -timeout 3m -tags "$(BUILD_TAGS)" -run 'Postgres$$'
test-pg-mailbox:
	$(call gotestsum,$(PG_SUITE)-mailbox,./internal/mailbox) -race -parallel 4 -count=1 -timeout 3m -tags "$(BUILD_TAGS)" -run 'Postgres$$'
# Allow time for the large face and media search scenarios on slower runners.
# The trailing "/" keeps the tests in one process. Separate shard processes
# each load the place-name gazetteer under the race detector with one CPU,
# which doubled the package runtime.
test-pg-processing:
	$(call gotestsum,$(PG_SUITE)-processing,./internal/processing) -race -parallel 4 -count=1 -timeout 8m -tags "$(BUILD_TAGS)" -run 'Postgres$$/'

test-v:
	scripts/with-test-tmpdir.sh go test -timeout 20m -tags "$(BUILD_TAGS)" -v $(TEST_RUN_ARG) $(TEST_PACKAGES)

openapi:
	go run -tags "$(BUILD_TAGS)" ./cmd/docbank openapi > internal/api/openapi.yaml

generate-api: openapi generate-photo-policy
	go run github.com/doordash-oss/oapi-codegen-dd/v3/cmd/oapi-codegen@v3.76.5 --config scripts/oapi-codegen/config.yaml internal/api/openapi.yaml
	cd frontend && npm run generate:api

generate-photo-policy:
	go run -tags "$(BUILD_TAGS)" ./scripts/generate-photo-policy

frontend:
	cd frontend && $(DOWNLOAD_RETRY) npm ci && npm run build
	find internal/web/dist -mindepth 1 ! -name .keep -exec rm -rf {} +
	cp -R frontend/dist/. internal/web/dist/

frontend-test:
	cd frontend && $(DOWNLOAD_RETRY) npm ci
	cd frontend && npm run check:fmt-lint
	cd frontend && npm run check
	cd frontend && npm run check:kit-ui
	cd frontend && npm run screenshots:check
	cd frontend && npm test
	cd frontend && npm run build

frontend-dev:
	cd frontend && npm run dev

report-export-browser-test: frontend
	node frontend/screenshots/report-export.run.mjs

theme-contrast-browser-test: build
	DOCBANK_PLAYWRIGHT_SUITE=report-export-theme-contrast node frontend/node_modules/@playwright/test/cli.js test face-grade-contrast.screenshot.ts tag-error-contrast.screenshot.ts host-theme.screenshot.ts vault-upgrade.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium
	DOCBANK_PLAYWRIGHT_SUITE=report-export-theme-contrast-snapshot DOCBANK_SNAPSHOT_SCREENSHOT_DIR="$(CURDIR)/.superpowers" node frontend/node_modules/@playwright/test/cli.js test snapshot-workspace.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium -g 'retries an interrupted send'

.PHONY: bates-recovery-browser-test
bates-recovery-browser-test: frontend
	node frontend/screenshots/bates-recovery.run.mjs

.PHONY: redaction-review-browser-test
redaction-review-browser-test: frontend
	node frontend/screenshots/redaction-review.run.mjs

photo-map-browser-test: frontend
	go build -tags "$(BUILD_TAGS) screenshot_tiles" -o bin/docbank-map$(if $(filter Windows_NT,$(OS)),.exe) ./cmd/docbank
	DOCBANK_PLAYWRIGHT_SUITE=photo-map DOCBANK_SCREENSHOT_BINARY="$(CURDIR)/bin/docbank-map$(if $(filter Windows_NT,$(OS)),.exe)" DOCBANK_MAP_PROOF_DIR="$(CURDIR)/bin/photo-map-proof" node frontend/node_modules/@playwright/test/cli.js test photo-map.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium

.PHONY: watched-folders-browser-test
watched-folders-browser-test: build
	DOCBANK_WATCHED_FOLDERS_TEST=1 node frontend/node_modules/@playwright/test/cli.js test watched-folders.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium

.PHONY: email-search-browser-test
email-search-browser-test: build
	DOCBANK_PLAYWRIGHT_SUITE=email-search node frontend/node_modules/@playwright/test/cli.js test email-search.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium

photo-tabs-browser-test: frontend
	go build -tags "$(BUILD_TAGS)" -o bin/docbank-tabs$(if $(filter Windows_NT,$(OS)),.exe) ./cmd/docbank
	DOCBANK_PLAYWRIGHT_SUITE=photo-tabs DOCBANK_SCREENSHOT_BINARY="$(CURDIR)/bin/docbank-tabs$(if $(filter Windows_NT,$(OS)),.exe)" DOCBANK_PHOTOS_SCREENSHOT_DIR="$${DOCBANK_PHOTOS_SCREENSHOT_DIR:-$(CURDIR)/bin/photo-tabs-proof}" node frontend/node_modules/@playwright/test/cli.js test photo-tabs.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium

.PHONY: similar-documents-browser-test
similar-documents-browser-test: build
	DOCBANK_PLAYWRIGHT_SUITE=similar-documents DOCBANK_SIMILAR_SCREENSHOT_DIR="$${DOCBANK_SIMILAR_SCREENSHOT_DIR:-$(CURDIR)/bin/similar-documents-proof}" node frontend/node_modules/@playwright/test/cli.js test similar-documents.screenshot.ts --config frontend/screenshots/playwright.config.ts --project chromium

# With DOCS_SCREENSHOTS_OUTPUT set, capture the published docs-assets set into
# $(DOCS_SCREENSHOTS_OUTPUT)/assets using only Docker on the host.
docs-screenshots:
ifdef DOCS_SCREENSHOTS_OUTPUT
	bash frontend/screenshots/run-in-docker.sh "$(DOCS_SCREENSHOTS_OUTPUT)"
else
	cd frontend && npm run screenshots
endif

fmt:
	go fmt ./...

# The Makefile pins fastgcl.
$(CUSTOM_GCL): .custom-gcl.yml Makefile
	go run go.kenn.io/fastgcl@$(FASTGCL_VERSION) -destination "$(CURDIR)/.cache/golangci-lint" -name custom-gcl

.PHONY: custom-gcl
custom-gcl: $(CUSTOM_GCL)

# Lint with absolute source paths. cgo writes each source file's absolute path
# into its generated code, but -trimpath leaves the directory out of the Go
# build cache key, so every worktree reuses the first worktree's cgo output.
# Analyzers that reopen source files then follow paths into other worktrees and
# fail once one is deleted.
lint lint-ci: override GOFLAGS := $(filter-out -trimpath -trimpath=%,$(GOFLAGS)) -trimpath=false

lint: $(CUSTOM_GCL) check-install-scripts check-timing-suppressions
	"$(CUSTOM_GCL)" run --allow-serial-runners --fix ./...

# LINT_GOOS=linux,windows lints for several systems in one run.
LINT_RUN := $(if $(LINT_GOOS),platforms --goos $(LINT_GOOS) --,run)

lint-ci: $(CUSTOM_GCL) check-install-scripts lint-workflow-retries check-timing-suppressions
	"$(CUSTOM_GCL)" $(LINT_RUN) --allow-serial-runners ./...

# A driver bump would bypass the temporary backport unless the replace follows it.
.PHONY: check-sqlite-fork
lint lint-ci: check-sqlite-fork
check-sqlite-fork:
	@driver=github.com/mattn/go-sqlite3; \
	version=$$(go list -m -f '{{.Version}}' "$$driver") || exit 1; \
	awk -v driver="$$driver" -v version="$$version" '\
		{ sub(/^[[:space:]]*replace[[:space:]]+/, "") } \
		$$1 == driver && ($$2 == "=>" || ($$3 == "=>" && $$2 != version)) { \
			print "go-sqlite3 replace does not match require: update or drop the fork."; exit 1 \
		}' go.mod >&2

# Tests never wait on the real clock, so the timing analyzers allow no suppressions.
# The analyzers read only Go calls, so check-real-sleeps.sh covers the rest.
check-timing-suppressions:
	@scripts/check-real-sleeps.sh
	@if git grep -nE 'nolint:.*kennlint.*(sleeptest|deadlinetest)' -- '*.go'; then \
		echo "Do not suppress sleeptest or deadlinetest. See docs/internal/development.md#timing-checks." >&2; \
		exit 1; \
	fi

tidy:
	go mod tidy

install-hooks:
	@if ! command -v prek >/dev/null 2>&1; then \
		echo "prek not found. Install with: brew install prek" >&2; \
		exit 1; \
	fi
	prek install

docs-frontmatter:
	bash scripts/docs-frontmatter.sh

docs-install:
	cd docs && uv sync --frozen

docs-subpath-test:
	cd docs && uv run --project . --frozen --no-dev python scripts/check_zensical_subpath.py

bridge-contract:
	$(call gotestsum,docs-bridge-contract,./document/bridge) -tags fts5 -run '^TestBridgeContractNormativeDocuments'

docs-assets-test:
	bash scripts/docs-assets-sync.test.sh

docs-build: bridge-contract docs-subpath-test
	node scripts/docs/build.mjs

docs-serve:
	node scripts/docs/serve.mjs

help:
	@echo "Targets: build homebrew install clean test test-pg backend-coverage test-v openapi generate-api generate-photo-policy frontend frontend-test frontend-dev report-export-browser-test redaction-review-browser-test photo-map-browser-test photo-tabs-browser-test docs-screenshots fmt lint lint-ci tidy install-hooks docs-frontmatter docs-install docs-subpath-test docs-assets-test docs-build docs-serve"

.PHONY: install-scripts check-install-scripts
install-scripts check-install-scripts:
	GOOS= GOARCH= go tool kennlint install-scripts $(if $(filter check-install-scripts,$@),-check)

.PHONY: lint-workflow-retries
lint-workflow-retries:
	GOOS= GOARCH= go run go.kenn.io/kit/cmd/kennlint@v0.86.0 workflow-retries

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The version comes from constraints.ghActionsLock in renovate.json.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json" >&2; exit 1; }
	@if [ "$$(gh actions-lock --version 2>/dev/null)" != "actions-lock version $(GH_ACTIONS_LOCK_VERSION)" ]; then \
		gh extension remove actions-lock >/dev/null 2>&1 || true; \
		gh extension install github/gh-actions-lock --pin $(GH_ACTIONS_LOCK_VERSION); \
	fi

# Lock every workflow action after adding or bumping a `uses:` line
actions-lock: gh-actions-lock-install
	gh actions-lock --no-interactive

# Offline check that every workflow action has a lockfile entry
actions-lock-check-local: gh-actions-lock-install
	gh actions-lock --verify-local

# Network check that the lockfile is complete and every locked commit is still valid
actions-lock-check: gh-actions-lock-install
	gh actions-lock --verify
