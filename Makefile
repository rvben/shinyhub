.PHONY: bootstrap build check clean test test-go test-race test-race-non-api test-race-api vuln scan-image node-deps lint-js ui-minify ui-minify-check test-js test-worker test-onboarding-e2e test-browser-onboarding-e2e test-browser-logs-e2e test-browser-app-nav-e2e test-browser-lifecycle-e2e test-cli-compatibility-e2e test-shell-completion-e2e test-cli-release-contract test-remote-e2e test-fargate-it test-provider-logs-it test-handoff test-postgres test-ha test-provisioning lint fmt fmt-check run dev dev-reset goreleaser-check release-notes release-patch release-minor release-major build-runner-image skill-lint skill-smoke load-test load-test-isolation iac-validate clispec-check clispec-score test-identity test-py-identity test-py-bookmarks test-py-agent test-r-identity test-identity-conformance bootstrap-r-identity check-r-identity docs-r-identity render-rig-up render-rig-down load-test-render test-render-rig

AIR_VERSION ?= v1.67.4
AIR_BIN := $(CURDIR)/tmp/tools/air
CLISPEC ?= clispec
CLISPEC_MIN_VERSION := 0.3.1
RACE_TIMEOUT ?= 20m
TEST_SHARD ?= all
PYTHON_VERSION ?= 3.14+gil
ENTRA_OIDC_PYTHON ?= python3.14
BOOKMARKS_SHINY ?= shiny>=1.8,<2
AGENT_SHINY ?= shiny>=1.8.0
AGENT_WHEEL_DIR ?=
BOOKMARKS_BROWSERS ?= --browser chromium
BOOKMARKS_BROWSER_ENV = uv run --python '$(PYTHON_VERSION)' --with-editable . --with pytest --with pytest-asyncio --with pytest-playwright --with pytest-timeout --with '$(BOOKMARKS_SHINY)' --no-project

# Go commands build this module on its own. A go.work in a parent directory
# (the main checkout's, when working in a nested worktree) would otherwise put
# every go build, vet and test into workspace mode and reject this module as
# not listed. A GOWORK already set in the environment wins; CI checks out no
# go.work, so there this changes nothing.
export GOWORK ?= off

# bootstrap installs the exact project dependencies and a repo-local, pinned
# live-reload binary. Nothing is written to a developer's global Go bin.
bootstrap:
	@command -v go >/dev/null 2>&1 || { echo "Go 1.26.12+ is required"; exit 1; }
	@command -v node >/dev/null 2>&1 || { echo "Node 20+ is required for dashboard tests"; exit 1; }
	go mod download
	npm ci --no-audit --no-fund
	@mkdir -p tmp/tools
	GOBIN=$(CURDIR)/tmp/tools go install github.com/air-verse/air@$(AIR_VERSION)
	@echo "Ready. Start the server with: make dev"

.PHONY: build-native-broker
build-native-broker:
	GOOS=linux CGO_ENABLED=0 go build -o bin/shinyhub-native-broker ./cmd/shinyhub-native-broker

build:
	go build -o bin/shinyhub ./cmd/shinyhub

.PHONY: trusted-publishing-live
trusted-publishing-live: build
	SHINYHUB_TEST_CLI="$(CURDIR)/bin/shinyhub" python3 scripts/trusted-publishing-live.py

# Keep the archive out of source control. A plain go build embeds static/
# directly so editing the dashboard never requires a generation step.
.PHONY: pack-ui
pack-ui:
	cd internal/ui && GOTOOLCHAIN=go$(GO_MOD_VERSION) go run pack.go

# check-artifact builds the server with the release flags and holds the result
# to its budgets: stripped size, package init time before main, and the AWS
# operations linked in. The script documents the budgets and how to raise one.
.PHONY: check-artifact
check-artifact:
	./scripts/check-artifact.sh

# This rollback release must serve internal/appnav/assets/nav.rollback.min.js.gz.
APP_NAV_ROLLBACK_VERSION ?= 0.25.6
.PHONY: check-app-nav-rollback
check-app-nav-rollback:
ifdef APP_NAV_ROLLBACK_BIN
	python3 scripts/check-app-nav-rollback.py "$(APP_NAV_ROLLBACK_BIN)"
else
	uv run --no-project --with "shinyhub==$(APP_NAV_ROLLBACK_VERSION)" python scripts/check-app-nav-rollback.py
endif

clean:
	rm -rf bin tmp

test: test-go test-js test-worker

# Native loopback-only OIDC compatibility; no Docker or Microsoft account needed.
# The runner reports the exact upstream source tree, patch and binary hashes.
.PHONY: test-entra-oidc
test-entra-oidc:
	$(ENTRA_OIDC_PYTHON) -I scripts/entra-oidc-e2e.py $(if $(ENTRA_OIDC_OUTPUT),--output "$(ENTRA_OIDC_OUTPUT)")

.PHONY: test-entra-oidc-browser
test-entra-oidc-browser:
	uv run --project scripts/acceptance/entra-browser --frozen --python '$(PYTHON_VERSION)' python -I scripts/entra-oidc-browser-e2e.py $(if $(ENTRA_OIDC_OUTPUT),--output "$(ENTRA_OIDC_OUTPUT)")

# check is the fast, deterministic pre-PR gate contributors should run.
check: fmt-check lint lint-js ui-minify-check skill-lint test

# Run the client suites in order alongside Go. Keep artifact timing outside
# this group so that it measures startup after both test suites have exited.
.PHONY: ci-test ci-go-tests ci-client-tests
ci-test:
	$(MAKE) -j2 ci-go-tests ci-client-tests

ci-go-tests:
	$(MAKE) test-go

ci-client-tests:
	$(MAKE) test-js
	$(MAKE) test-py-bookmarks
	$(MAKE) fuzz-py-bookmarks
	$(MAKE) test-py-agent

# An absent plan always runs the entire suite.
test-go:
	go test $${CI_GO_PACKAGES:-./...} -count=1

.PHONY: ci-go-changes ci-go-plan test-go-selection test-go-affected
ci-go-changes:
	python3 scripts/go_selection.py check

ci-go-plan:
	python3 scripts/go_selection.py plan

test-go-selection:
	python3 -B scripts/test_go_selection.py

# Compare tracked and untracked changes against BASE (default HEAD).
test-go-affected:
	@packages=$$(python3 scripts/go_selection.py local) && \
		test -n "$$packages" && go test $$packages -count=1

# test-race runs the full Go suite under the race detector. Slower (~3-5x) than
# test-go, so it is its own target/CI job rather than folded into test-go. The
# control plane crosses many goroutine boundaries (watcher, proxy poolsync,
# autoscale, worker agent), so this is the primary guard against data races.
# The per-package timeout is overridable; 20m gives internal/api and
# internal/db, the two longest packages under -race, a margin over go test's
# default 10m on slow hosts.
test-race:
	go test -race ./... -count=1 -timeout $(RACE_TIMEOUT)

# CI splits internal/api across two runners. The remaining packages run
# together. Local test targets run their entire suite unless a shard is named.
test-race-non-api:
	@all=$$(go list -race $${CI_GO_PACKAGES:-./...}) && \
		packages=$$(printf '%s\n' "$$all" | grep -v '/internal/api$$') && \
		test -n "$$packages" && go test -race $$packages -count=1 -timeout $(RACE_TIMEOUT)

test-race-api:
	bash scripts/go-test-shard.sh "$(TEST_SHARD)" -race ./internal/api -count=1 -timeout $(RACE_TIMEOUT)

.PHONY: test-go-shards require-shards
test-go-shards:
	bash scripts/test-go-shards.sh

require-shards:
	@test "$$SHARD_RESULT" = success || { echo "Test shards did not all succeed" >&2; exit 1; }

# vuln scans the module (and its dependencies) against the Go vulnerability
# database. govulncheck is a tool dependency in go.mod, so every run, locally,
# in CI and at release time, uses the same go.sum-verified version, and the
# dependency updater bumps it with the other Go modules. Standard-library
# findings depend on the Go that runs the scan, so it runs under the go.mod
# version, the one CI's setup-go installs and releases build with; a newer
# local Go would otherwise report its own advisories, or hide the build's.
# GO_MOD_VERSION is defined with check-artifact below.
vuln:
	GOTOOLCHAIN=go$(GO_MOD_VERSION) go tool govulncheck ./...

# scan-image builds the image a release ships and scans it for known
# HIGH/CRITICAL CVEs with Trivy (base image layers + the Go binary's stdlib and
# dependencies). govulncheck (make vuln) covers Go source; this covers what
# actually ships. The image is built the way GoReleaser builds it: a binary
# from go.mod's exact toolchain with the release flags, packaged by
# Dockerfile.goreleaser. go.mod's go line is only a minimum, so a newer local or
# builder-image toolchain would scan a stdlib the release does not carry. Uses a
# local trivy if present, else the pinned Trivy container, so it runs the same
# locally and in CI. Skips (exit 0) when docker is unavailable so a workstation
# without docker stays green; --ignore-unfixed avoids failing on base-image
# CVEs with no upstream fix yet.
SCAN_DIR := $(CURDIR)/tmp/scan-image
GO_MOD_VERSION = $(shell awk '$$1 == "go" { print $$2; exit }' go.mod)
TRIVY_IMAGE ?= aquasec/trivy:0.76.2@sha256:8f6bb947dbc528902e11f2f5be52f7b519f6a39d5d148f41166f2040499768fb

scan-image: pack-ui
	@if ! command -v docker >/dev/null 2>&1; then \
		echo "docker not found; skipping image scan"; exit 0; \
	fi; \
	set -e; \
	arch="$$(docker version -f '{{.Server.Arch}}')"; \
	rm -rf "$(SCAN_DIR)"; mkdir -p "$(SCAN_DIR)"; \
	GOTOOLCHAIN="go$(GO_MOD_VERSION)" CGO_ENABLED=0 GOOS=linux GOARCH="$$arch" \
		go build -trimpath -tags=packedui -ldflags "-s -w -X main.version=scan" \
		-o "$(SCAN_DIR)/shinyhub" ./cmd/shinyhub; \
	cp Dockerfile.goreleaser shinyhub.yaml.example "$(SCAN_DIR)/"; \
	docker build -f "$(SCAN_DIR)/Dockerfile.goreleaser" -t shinyhub-scan:latest "$(SCAN_DIR)"; \
	if command -v trivy >/dev/null 2>&1; then \
		trivy image --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 shinyhub-scan:latest; \
	else \
		docker run --rm -v /var/run/docker.sock:/var/run/docker.sock "$(TRIVY_IMAGE)" \
			image --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 shinyhub-scan:latest; \
	fi

# node-deps makes sure the pinned devDependencies (jsdom, axe-core, terser,
# oxlint) are installed. Requires Node 20+. Installs them the first time a
# Node-backed target runs; afterwards it's a no-op.
node-deps:
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	@if [ ! -d node_modules/jsdom ] || [ ! -d node_modules/axe-core ] || [ ! -d node_modules/terser ] || [ ! -d node_modules/oxlint ]; then npm install --no-audit --no-fund --silent; fi

# lint-js runs oxlint over every JavaScript and TypeScript file in the repo:
# the dashboard, the injected scripts, the SDK clients, the tests and the
# harnesses. The rule set is oxlint's default correctness category plus the
# settings in .oxlintrc.json, which also names what is generated or vendored
# and therefore skipped. Warnings fail the target so a finding cannot linger.
lint-js: node-deps
	./node_modules/.bin/oxlint --deny-warnings

# ui-minify regenerates the minified siblings of the scripts the proxy inlines
# into app pages (the app switcher, the status overlay, the announcement banner,
# the support rail, the environment badge). The Go packages embed the sibling,
# so run this after editing one of those sources and commit the result: the
# module must build from a clean clone without Node. scripts/minify-injected.mjs
# lists the sources.
ui-minify: node-deps
	node scripts/minify-injected.mjs

# ui-minify-check fails, naming the files, when a committed minified sibling no
# longer matches its source. Part of check and CI so an edited source cannot
# ship with the previous script still embedded.
ui-minify-check: node-deps
	node scripts/minify-injected.mjs --check

# test-js runs the JSDOM tests for UI assets, then runs the tests that evaluate
# an injected script a second time with SHINYHUB_INJECTED_SCRIPTS=min, so the
# minified bytes the proxy actually embeds are proven to behave like the source.
# The glob is left unquoted so the shell expands it to the matching files;
# node --test does not expand glob patterns itself before Node 21, so quoting
# would break on Node 20.
test-js: node-deps
	node --test internal/ui/jstests/*.test.js
	SHINYHUB_INJECTED_SCRIPTS=min node --test $$(grep -l injected-script.js internal/ui/jstests/*.test.js)

# worker-deps installs the demo Worker's own dependencies when they are missing.
# The startup tests exercise the actual Containers SDK, so the Worker tests
# need them the way the dashboard tests need jsdom; npm ci installs exactly
# what the Worker's lock file names.
.PHONY: worker-deps
worker-deps:
	@command -v npm >/dev/null 2>&1 || { echo "npm not found (Node 22.18+ required for Worker tests)"; exit 1; }
	@if [ ! -d deploy/cloudflare-demo/node_modules/@cloudflare/containers ]; then npm --prefix deploy/cloudflare-demo ci --no-audit --no-fund --silent; fi

# test-worker runs the unit tests for the Cloudflare demo Worker. The Worker
# decides what reaches the demo container, and a request that reaches a sleeping
# container wakes it, so its admission policy is a cost boundary and is tested
# rather than only deployed. Node runs the TypeScript directly (type stripping,
# unflagged since 22.18). The glob is left unquoted for the shell to expand, as
# in test-js.
test-worker: worker-deps
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 22.18+ required for Worker tests)"; exit 1; }
	@node -e 'const [maj,min]=process.versions.node.split(".").map(Number); if (maj<22 || (maj===22 && min<18)) { console.error(`Node $${process.versions.node} cannot run TypeScript tests directly (22.18+ required)`); process.exit(1); }'
	node --test deploy/cloudflare-demo/src/*.test.ts

# check-worker type-checks the demo Worker with its own tsc.
.PHONY: check-worker test-worker-runtime test-worker-python
check-worker: worker-deps
	cd deploy/cloudflare-demo && npm run check

# test-worker-runtime exercises WebSocket forwarding in the Workers runtime.
test-worker-runtime: worker-deps
	cd deploy/cloudflare-demo && WRANGLER_SEND_METRICS=false npm run test:runtime

# test-worker-python runs the Worker's application startup readiness and error
# alert tests.
test-worker-python:
	cd deploy/cloudflare-demo && python3 -m unittest test_startup_readiness.py test_worker_errors_alert.py

# test-identity runs the client-helper suites plus the cross-language
# conformance check. Kept out of the default `test` target so the core Go/JS
# gate does not require uv or R; wire it into CI as its own step.
test-identity: test-py-identity test-identity-conformance test-r-identity

# test-py-identity runs the shinyhub-identity Python helper's unit tests via uv.
test-py-identity:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the Python identity helper tests)"; exit 1; }
	cd packaging/python-identity && PYTHONPATH=src uv run --python '$(PYTHON_VERSION)' --with pytest --with pyjwt --no-project python -m pytest tests/ -q

# test-py-bookmarks validates the independently versioned Python Shiny adapter.
test-py-bookmarks:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the Python bookmark helper tests)"; exit 1; }
	cd packaging/python-bookmarks && PYTHONPATH=src uv run --python '$(PYTHON_VERSION)' --with pytest --with pytest-asyncio --with '$(BOOKMARKS_SHINY)' --no-project python -m pytest tests/ -q

.PHONY: fuzz-py-bookmarks audit-py-bookmarks audit-py-bookmarks-browser install-py-bookmarks-browser test-py-bookmarks-browser
BOOKMARKS_FUZZ_EXAMPLES ?= 500
# Resolve the Hypothesis pin from the Python bookmark SDK's fuzz extra.
BOOKMARKS_FUZZ_ENV = PYTHONPATH=src uv run --python '$(PYTHON_VERSION)' --with pytest --with pytest-asyncio --with '.[fuzz]' --with '$(BOOKMARKS_SHINY)' --no-project
fuzz-py-bookmarks:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for bookmark fuzzing)"; exit 1; }
	cd packaging/python-bookmarks && BOOKMARKS_FUZZ_EXAMPLES='$(BOOKMARKS_FUZZ_EXAMPLES)' $(BOOKMARKS_FUZZ_ENV) python -m pytest fuzz-tests/ -q --hypothesis-show-statistics $(FUZZ_ARGS)

audit-py-bookmarks:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the bookmark audit)"; exit 1; }
	cd packaging/python-bookmarks && $(BOOKMARKS_FUZZ_ENV) python fuzz-tests/audit_restore.py $(AUDIT_ARGS)

audit-py-bookmarks-browser:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the bookmark browser audit)"; exit 1; }
	cd packaging/python-bookmarks && $(BOOKMARKS_BROWSER_ENV) python fuzz-tests/audit_browser.py $(AUDIT_ARGS)

install-py-bookmarks-browser:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the Python bookmark browser tests)"; exit 1; }
	cd packaging/python-bookmarks && $(BOOKMARKS_BROWSER_ENV) playwright install --with-deps chromium

test-py-bookmarks-browser:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the Python bookmark browser tests)"; exit 1; }
	cd packaging/python-bookmarks && $(BOOKMARKS_BROWSER_ENV) python -m pytest browser-tests/ -q --timeout=120 --timeout-method=thread $(BOOKMARKS_BROWSERS)

.PHONY: test-py-agent-sdk test-py-agent-compat test-agent-reference

test-py-agent-sdk:
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the Python agent helper tests)"; exit 1; }
	cd packaging/python-agent && PYTHONPATH=src uv run --python '$(PYTHON_VERSION)' --with pytest --with 'mcp>=1.30,<2' --with . --with '$(AGENT_SHINY)' --no-project python -m pytest tests/ -q

# Exercise both reactive scheduler versions with the real Shiny package.
test-py-agent-compat:
	$(MAKE) test-py-agent-sdk AGENT_SHINY='shiny==1.8.0'
	$(MAKE) test-py-agent-sdk AGENT_SHINY='shiny==1.9.0'

test-agent-reference:
	uv run --no-project --python '$(PYTHON_VERSION)' --with pytest python -m pytest examples/agent-shiny-demo/test_metrics.py -q


.PHONY: test-proactive-analytics
test-proactive-analytics:
	uv run --no-project --python '$(PYTHON_VERSION)' --with pytest --with-requirements examples/proactive-analytics/requirements.txt python -m pytest examples/proactive-analytics/test_reports.py -q

.PHONY: test-mcp test-mcp-oauth-browser benchmark-mcp eval-mcp-reports eval-mcp-catalog eval-mcp-snapshots
test-mcp:
	go test ./internal/api -run 'TestMCP' -count=1
	$(MAKE) test-proactive-analytics

test-mcp-oauth-browser:
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm ci --no-audit --no-fund --silent; fi
	MCP_BROWSER_E2E=1 go test ./internal/api -run '^TestMCPOAuthClient$$' -count=1

.PHONY: test-r-agent
test-r-agent:
	uv run --no-project --python '$(PYTHON_VERSION)' --with 'mcp>=1.30,<2' python scripts/test-r-agent.py

MCP_REQUESTS ?= 100
MCP_CONCURRENCY ?= 1
benchmark-mcp: build
	uv run --no-project --python '$(PYTHON_VERSION)' --with httpx python scripts/benchmark-mcp.py --requests $(MCP_REQUESTS) --concurrency $(MCP_CONCURRENCY)

MCP_EVAL_MODEL ?= qwen3.5:9b
eval-mcp-catalog: build
	uv run --no-project --python '$(PYTHON_VERSION)' --with httpx python scripts/benchmark-mcp.py --requests $(MCP_REQUESTS) --concurrency $(MCP_CONCURRENCY) --eval-model $(MCP_EVAL_MODEL)

eval-mcp-reports: build
	uv run --no-project --python '$(PYTHON_VERSION)' --with httpx python scripts/benchmark-mcp.py --report-eval $(MCP_EVAL_MODEL)

MCP_SNAPSHOT_PROFILE ?= paired
eval-mcp-snapshots: build
	uv run --no-project --python '$(PYTHON_VERSION)' --with httpx python scripts/benchmark-mcp.py --snapshot-eval $(MCP_EVAL_MODEL) --snapshot-profile $(MCP_SNAPSHOT_PROFILE)

# test-py-agent validates the session-bound adapter and browser protocol.
test-py-agent: test-py-agent-sdk test-agent-reference test-proactive-analytics
	node packaging/python-agent/tests/bridge.test.cjs
	@if [ ! -d node_modules/jsdom ]; then npm install --no-audit --no-fund --silent; fi
	node --test packaging/python-agent/tests/chat.test.cjs packaging/python-agent/tests/charts.test.cjs packaging/python-agent/tests/views.test.cjs packaging/python-agent/tests/bridge-approval.test.cjs

.PHONY: test-py-runtime benchmark-python-runtime

# Exercises the shared tracing bootstrap, the wheel launcher and a real native
# app through the production launch/proxy path using the requested interpreter.
test-py-runtime:
	mkdir -p tmp/python-compat
	go build -o tmp/python-compat/shinyhub ./cmd/shinyhub
	uv run --python '$(PYTHON_VERSION)' --no-project --with 'shiny>=1.8,<2' --with pydantic --with opentelemetry-sdk --with opentelemetry-instrumentation-asgi python scripts/test-python-runtime.py --binary tmp/python-compat/shinyhub

# Downloads/builds happen before timing. Results stay in ignored local material.
benchmark-python-runtime:
	mkdir -p tmp/python-compat
	go build -o tmp/python-compat/shinyhub ./cmd/shinyhub
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm ci --no-audit --no-fund; fi
	node loadtest/python-runtime/benchmark.mjs --binary tmp/python-compat/shinyhub

# test-r-identity runs the shinyhubidentity R helper's testthat suite. Needs R
# with jose, sodium and testthat (see bootstrap-r-identity). Skips when Rscript
# is absent so a developer without an R toolchain can still run the rest;
# SHINYHUB_IDENTITY_STRICT=1 turns that absence into a failure, which is what CI
# sets. Without it a broken R setup would make the whole R half of the identity
# contract a silent no-op while the job still reported green.
test-r-identity:
	@if command -v Rscript >/dev/null 2>&1; then \
		Rscript -e 'testthat::test_local("packaging/r-identity")'; \
	elif [ "$$SHINYHUB_IDENTITY_STRICT" = "1" ]; then \
		echo "Rscript not found and SHINYHUB_IDENTITY_STRICT=1: refusing to skip the R identity tests"; \
		exit 1; \
	else \
		echo "Rscript not found; skipping R identity helper tests"; \
	fi

# bootstrap-r-identity installs the R packages the helper suite needs, so CI
# provisions exactly what a developer does. On Linux, sodium also needs the
# libsodium system headers (libsodium-dev on Debian/Ubuntu).
#
# It installs from every repository R is already configured with, in R's own
# order, falling back to CRAN only when there is none. A binary mirror is
# configured as an extra repository ahead of CRAN, not as CRAN itself: the
# setup-r action names the public Posit mirror "RSPM" and keeps "CRAN" for the
# source archive, so picking the CRAN entry alone compiles every dependency from
# source and a missing system header anywhere in the tree fails the install.
#
# install.packages reports a failed install as a warning, not an error, so the
# command exits 0 with the package absent and the suite dies later complaining
# about something unrelated. Loading each package afterwards is what turns that
# into a failure here, naming what is missing.
bootstrap-r-identity:
	@command -v Rscript >/dev/null 2>&1 || { echo "Rscript not found"; exit 1; }
	Rscript \
	  -e 'p <- c("jose", "sodium", "testthat", "roxygen2")' \
	  -e 'repos <- getOption("repos")' \
	  -e 'repos <- repos[!is.na(repos) & nzchar(repos) & repos != "@CRAN@"]' \
	  -e 'if (!length(repos)) repos <- c(CRAN = "https://cloud.r-project.org")' \
	  -e 'cat("installing from:", repos, "\n")' \
	  -e 'm <- p[!p %in% rownames(installed.packages())]' \
	  -e 'if (length(m)) install.packages(m, repos = repos)' \
	  -e 'bad <- p[!vapply(p, requireNamespace, logical(1), quietly = TRUE)]' \
	  -e 'if (length(bad)) stop("R packages missing after install: ", paste(bad, collapse = ", "), call. = FALSE)'

# check-r-identity runs R CMD check over the helper package. testthat exercises
# the code; check is what validates everything around it: that the docs match
# the functions they document, that NAMESPACE is consistent, and that the
# documented examples still run. Builds into tmp/ so no tarball is left behind.
#
# R CMD check exits 0 on WARNING and NOTE, so its own status is not a usable
# gate: an undocumented argument reports "1 WARNING" and a green build. The
# final status line is the real verdict, so require it to be exactly OK.
check-r-identity:
	@command -v R >/dev/null 2>&1 || { echo "R not found (needed for R CMD check)"; exit 1; }
	rm -rf tmp/r-identity-check && mkdir -p tmp/r-identity-check
	cd tmp/r-identity-check && R CMD build ../../packaging/r-identity && R CMD check --no-manual shinyhubidentity_*.tar.gz
	@status=$$(grep '^Status:' tmp/r-identity-check/shinyhubidentity.Rcheck/00check.log); \
	echo "$$status"; \
	if [ "$$status" != "Status: OK" ]; then \
		echo "R CMD check did not end clean; see tmp/r-identity-check/shinyhubidentity.Rcheck/00check.log"; \
		exit 1; \
	fi

# docs-r-identity regenerates man/ and NAMESPACE from the roxygen comments.
# Both are generated artifacts: edit the comments in R/identity.R, never the
# .Rd files. check-r-identity fails if they drift out of sync.
docs-r-identity:
	@command -v Rscript >/dev/null 2>&1 || { echo "Rscript not found"; exit 1; }
	Rscript -e 'roxygen2::roxygenise("packaging/r-identity")'

# test-identity-conformance verifies the shipped Python and R helpers against a
# token minted by the real production MintToken. Each language subtest skips
# when its toolchain (uv / Rscript) is absent, unless SHINYHUB_IDENTITY_STRICT=1
# makes the absence a failure.
test-identity-conformance:
	SHINYHUB_CONFORMANCE=1 go test ./internal/identity/ -run TestConformance -count=1 -v

# test-onboarding-e2e dogfoods the complete first-app path against a fresh real
# server: init, local preflight + boot, token-file connect, doctor, read-only
# create/unchanged plans with detailed exit codes, first deploy, readiness,
# exact update permission, redeploy, and inline diagnosis of a deliberate
# startup failure. Requires uv; kept outside `check` because a clean run
# downloads Python dependencies.
test-onboarding-e2e:
	./scripts/onboarding-e2e.sh

# test-browser-onboarding-e2e exercises what is actually shipped and what a
# workstation user actually sees: build + uv-tool-install the wheel, start its
# embedded server, sign in and pair through Chrome, deploy, verify its live logs
# in the dashboard, revoke the token, then recover through the existing browser
# session. Requires uv, Node 20+, and Chrome/Chromium; set SHINYHUB_E2E_BROWSER
# when auto-detection cannot find the browser.
test-browser-onboarding-e2e:
	./scripts/browser-onboarding-e2e.sh

# test-browser-logs-e2e serves the production app-detail logs module and CSS to
# system Chrome, then exercises native EventSource reconnects, ended-run keyboard
# selection, mobile layout, reduced motion, and rendered dark/light contrast.
# Playwright is exact-pinned in the existing render-rig driver package so the
# dashboard's fast jsdom suite does not acquire a browser dependency.
test-browser-logs-e2e:
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	@if [ ! -d node_modules/axe-core ]; then npm install --no-audit --no-fund --silent; fi
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm install --no-audit --no-fund --silent; fi
	SHINYHUB_E2E_BROWSER_CHANNEL="$${SHINYHUB_E2E_BROWSER_CHANNEL:-chrome}" node scripts/logs-browser-e2e.mjs

# test-browser-app-nav-e2e serves the injected app switcher to system Chrome and
# asserts that each of its dialogs takes keyboard focus the moment it opens and
# returns it on Escape. jsdom applies no CSS transitions, so it cannot see a
# panel that is still fading in from visibility:hidden refuse focus.
test-browser-app-nav-e2e:
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm install --no-audit --no-fund --silent; fi
	SHINYHUB_E2E_BROWSER_CHANNEL="$${SHINYHUB_E2E_BROWSER_CHANNEL:-chrome}" node scripts/app-nav-browser-e2e.mjs

# Actual agent assets in both the native toolbar slot and fallback panel.
# Checks streamed table layout, scroll state, keyboard access, copying and XSS.
test-browser-agent-chat-e2e:
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	@if [ ! -d node_modules/axe-core ]; then npm install --no-audit --no-fund --silent; fi
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm install --no-audit --no-fund --silent; fi
	SHINYHUB_E2E_BROWSER_CHANNEL="$${SHINYHUB_E2E_BROWSER_CHANNEL:-chrome}" node scripts/agent-chat-browser-e2e.mjs

.PHONY: test-browser-agent-chat-e2e test-browser-agent-shiny-e2e test-browser-agent-shiny-compat test-browser-agent-reference

# Run the browser flow against the same wheel on both reactive schedulers.
# Set AGENT_WHEEL_DIR to reuse a directory containing one release wheel.
test-browser-agent-shiny-compat: AGENT_BROWSER_SHINY = 'shiny==1.8.0' 'shiny==1.9.0'
test-browser-agent-shiny-e2e: AGENT_BROWSER_SHINY = '$(AGENT_SHINY)'
test-browser-agent-shiny-e2e: test-browser-agent-reference

test-browser-agent-reference:
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then npm --prefix loadtest/render/driver ci --ignore-scripts --no-audit --no-fund; fi
	uv run --no-project --python '$(PYTHON_VERSION)' --with-requirements examples/agent-shiny-demo/requirements.txt node scripts/agent-reference-browser-e2e.mjs

test-browser-agent-shiny-e2e test-browser-agent-shiny-compat:
	@command -v uv >/dev/null 2>&1 || { echo "uv is required"; exit 1; }
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then npm --prefix loadtest/render/driver ci --ignore-scripts --no-audit --no-fund; fi
	@set -eu; \
	wheel_dir='$(AGENT_WHEEL_DIR)'; \
	if [ -z "$$wheel_dir" ]; then \
		wheel_dir=$$(mktemp -d); \
		trap 'rm -rf "$$wheel_dir"' EXIT; \
		uv build --no-sources --out-dir "$$wheel_dir" packaging/python-agent; \
	fi; \
	set -- "$$wheel_dir"/*.whl; \
	if [ "$$#" -ne 1 ] || [ ! -f "$$1" ]; then \
		echo "Expected one wheel in $$wheel_dir" >&2; exit 1; \
	fi; \
	for shiny in $(AGENT_BROWSER_SHINY); do \
		echo "Browser-testing $$(basename "$$1") with $$shiny"; \
		SHINYHUB_AGENT_TEST_PYTHON=python3 uv run --isolated --no-project --python '$(PYTHON_VERSION)' \
			--with "$$1" --with "$$shiny" node scripts/agent-shiny-browser-e2e.mjs; \
	done

# Real Python Shiny lifecycle contract in a disposable, extension-free Chromium.
# Requires uv and system Python; uses the render driver's locked Playwright.
test-browser-lifecycle-e2e:
	@command -v uv >/dev/null 2>&1 || { echo "uv is required"; exit 1; }
	cd loadtest/render/driver && npm ci --no-audit --no-fund --silent
	cd loadtest/render/driver && npx --no-install playwright install chromium
	PYTHON_VERSION='$(PYTHON_VERSION)' node scripts/browser-lifecycle-e2e.mjs

.PHONY: test-acceptance

# Real native backend, public API journeys and responsive dashboard checks.
# Always creates its own hub; never points at an existing development server.
test-acceptance:
	@command -v uv >/dev/null 2>&1 || { echo "uv is required"; exit 1; }
	@if [ ! -d node_modules/axe-core ]; then npm ci --ignore-scripts --no-audit --no-fund; fi
	cd loadtest/render/driver && npm ci --ignore-scripts --no-audit --no-fund
	cd loadtest/render/driver && npx --no-install playwright install chromium
	PYTHON_VERSION='$(PYTHON_VERSION)' npm run test:acceptance

.PHONY: test-recovery test-live-upgrade test-systemd-upgrade test-systemd-upgrade-negative

# Backup, restore and upgrade acceptance. The recovery source is built from the
# v0.22.0 tag, so the tag is fetched first.
test-recovery:
	git fetch --no-tags origin refs/tags/v0.22.0:refs/tags/v0.22.0
	npm run test:recovery

# Live upgrade with real Shiny sessions.
test-live-upgrade:
	npm run test:live-upgrade

# Linux + passwordless sudo, nginx and systemd; disposable state only.
test-systemd-upgrade:
	flock --no-fork --timeout 600 /tmp/shinyhub-systemd-upgrade.lock node scripts/browser-lifecycle-e2e.mjs --systemd-upgrade

test-systemd-upgrade-negative:
	node scripts/systemd-upgrade-negative-control.mjs

.PHONY: test-browser-session-relays-e2e test-browser-reload-producers-e2e test-browser-update-capacity-e2e

# Real Shiny reload relay, admission, revocation and bookmark restore contract.
test-browser-session-relays-e2e:
	@command -v uv >/dev/null 2>&1 || { echo "uv is required"; exit 1; }
	cd loadtest/render/driver && npm ci --no-audit --no-fund --silent
	cd loadtest/render/driver && npx --no-install playwright install chromium
	SHINYHUB_E2E_SESSION_RELAYS=1 PYTHON_VERSION='$(PYTHON_VERSION)' node scripts/browser-lifecycle-e2e.mjs

# Real cron producer overlapping a scheduled roll and acknowledged reload.
test-browser-reload-producers-e2e:
	@command -v uv >/dev/null 2>&1 || { echo "uv is required"; exit 1; }
	cd loadtest/render/driver && npm ci --no-audit --no-fund --silent
	cd loadtest/render/driver && npx --no-install playwright install chromium
	SHINYHUB_E2E_RELOAD_PRODUCERS=1 PYTHON_VERSION='$(PYTHON_VERSION)' node scripts/browser-lifecycle-e2e.mjs

# Real native Shiny sessions and concurrent traffic during CPU-blocked updates.
test-browser-update-capacity-e2e:
	@command -v uv >/dev/null 2>&1 || { echo "uv is required"; exit 1; }
	cd loadtest/render/driver && npm ci --no-audit --no-fund --silent
	cd loadtest/render/driver && npx --no-install playwright install chromium
	SHINYHUB_E2E_UPDATE_CAPACITY=1 PYTHON_VERSION='$(PYTHON_VERSION)' node scripts/browser-lifecycle-e2e.mjs

.PHONY: test-cgroup-admission-e2e
test-cgroup-admission-e2e:
	bash scripts/test-cgroup-admission.sh

# test-cli-compatibility-e2e downloads the checksum-pinned previous release and
# proves both supported upgrade directions with real servers: current CLI ->
# released server (connect, doctor, deploy, credential recovery) and released
# CLI -> current server (login, whoami, deploy). The focused tests also enforce
# intentional protocol rejection before an authenticated request is sent.
test-cli-compatibility-e2e:
	go test ./internal/api -run TestServerInfoMatchesVersionedProtocolContract -count=1
	go test ./internal/cli -run 'TestConnectRejectsNewerProtocolBeforeRequestingAuthorization|TestDoctorReportsAndStopsOnIncompatibleProtocol' -count=1
	./scripts/cli-compatibility-e2e.sh

# test-shell-completion-e2e installs, loads, reinstalls, and uninstalls the
# generated completion in real bash, zsh, fish, and PowerShell processes. CI
# provisions all four; local callers may narrow with SHINYHUB_COMPLETION_SHELLS.
test-shell-completion-e2e:
	./scripts/completion-e2e.sh

# test-install-e2e runs scripts/install.sh, the curl | sh installer, against a
# local release laid out like a GitHub one, and requires it to refuse a tarball
# whose checksum does not match or is not listed. Needs python3 and curl.
.PHONY: test-install-e2e
test-install-e2e:
	./scripts/install-e2e.sh

# verify-release-asset refuses a downloaded release asset unless checksums.txt
# carries this repo's release-workflow signature for TAG and lists ASSET with a
# matching hash. DIR holds ASSET, checksums.txt and checksums.txt.bundle. The
# wheels job runs it before repackaging a binary for PyPI. Needs cosign.
.PHONY: verify-release-asset
verify-release-asset:
	@test -n "$(DIR)" -a -n "$(ASSET)" -a -n "$(TAG)" \
		|| { echo "usage: make verify-release-asset DIR=<dir> ASSET=<file> TAG=<vX.Y.Z>" >&2; exit 2; }
	./scripts/verify-release-asset.sh "$(DIR)" "$(ASSET)" "$(TAG)"

# test-release-asset-e2e runs verify-release-asset against a published release
# (SHINYHUB_VERIFY_TAG, default the latest) and requires it to refuse a tampered
# tarball, a re-signed-looking checksums.txt, the wrong tag and a missing
# bundle or cosign. Needs gh, cosign and network access.
.PHONY: test-release-asset-e2e
test-release-asset-e2e:
	./scripts/verify-release-asset-e2e.sh

# wait-pypi blocks until PyPI's simple index, the API pip and uv resolve
# against, lists every wheel and the sdist for VERSION. PyPI's JSON API can show
# a version before the simple index serves it, so a release is installable from
# PyPI only once this returns. WAIT_PYPI_TIMEOUT bounds the wait (default 900s).
.PHONY: wait-pypi
wait-pypi:
	@test -n "$(VERSION)" || { echo "usage: make wait-pypi VERSION=<X.Y.Z>" >&2; exit 2; }
	./scripts/wait-pypi.sh "$(VERSION)"

# Release packaging and verification steps. The release workflow only calls
# these targets; each can be run locally against a built tree or a published
# tag. build-wheel expects the platform binary under
# packaging/python/src/shinyhub/_binary/ and SHINYHUB_WHEEL_PLATFORM in the
# environment; VERSION defaults to package.json's.
.PHONY: build-wheel build-sdist smoke-wheel verify-pypi-install build-identity verify-identity-wheel verify-release-notes resolve-image-digest

build-wheel:
	python -m pip install --upgrade pip build hatchling
	SHINYHUB_WHEEL_VERSION="$(VERSION)" python -m build --wheel packaging/python/

build-sdist:
	python -m pip install --upgrade pip build hatchling
	SHINYHUB_WHEEL_VERSION="$(VERSION)" python -m build --sdist packaging/python/

# smoke-wheel installs the wheel built by build-wheel into a fresh venv and
# requires its binary to report VERSION.
smoke-wheel:
	./scripts/smoke-wheel.sh "$(VERSION)"

# verify-pypi-install installs exactly shinyhub==VERSION from PyPI into a fresh
# venv and requires its binary to report VERSION.
verify-pypi-install:
	./scripts/verify-pypi-install.sh "$(VERSION)"

build-identity:
	python -m pip install --upgrade pip build
	python -m build packaging/python-identity/

verify-identity-wheel:
	./scripts/verify-identity-wheel.sh

# verify-release-notes compares the body GitHub published for TAG with
# tmp/release-notes.md (see release-notes) and rewrites it on drift, appending
# drift=true to GITHUB_OUTPUT (stdout when unset). Mutates the release: needs gh
# authenticated with write access.
verify-release-notes:
	@test -n "$(TAG)" || { echo "usage: make verify-release-notes TAG=<vX.Y.Z>" >&2; exit 2; }
	GITHUB_REF_NAME="$(TAG)" GITHUB_OUTPUT="$${GITHUB_OUTPUT:-/dev/stdout}" ./scripts/verify-release-notes.sh

# resolve-image-digest appends digest=<manifest digest> of the published image
# for TAG to GITHUB_OUTPUT (stdout when unset).
resolve-image-digest:
	@test -n "$(TAG)" || { echo "usage: make resolve-image-digest TAG=<vX.Y.Z>" >&2; exit 2; }
	GITHUB_REF_NAME="$(TAG)" GITHUB_OUTPUT="$${GITHUB_OUTPUT:-/dev/stdout}" ./scripts/resolve-image-digest.sh

# Documentation build checks, shared by the docs workflow.
.PHONY: docs-build docs-check-tracked docs-verify-payload docs-theme-test

docs-build:
	./scripts/docs-build.sh

# brand-assets re-renders the logo PNGs published on the documentation site
# from internal/ui/static/brand/. Run it after changing a logo SVG; docs-build
# refuses PNGs rendered from an older source. Needs rsvg-convert.
.PHONY: brand-assets
brand-assets:
	python3 scripts/brand-assets.py render

# server-social-card redraws the link-preview card the dashboard names in its
# Open Graph tags. Run it after changing the card text or design in
# scripts/social-cards.py; the PNG is committed because the Go build has no
# Pillow. The card is embedded in the binary, so pngquant reduces it to a
# palette image: 40 KB instead of 107 KB, with no visible difference. Pillow's
# own quantizer shifts the brand colours at a comparable size. Needs pngquant.
.PHONY: server-social-card
server-social-card:
	@command -v pngquant >/dev/null 2>&1 || { echo "pngquant not found (brew install pngquant)"; exit 1; }
	@mkdir -p tmp
	uv run --no-project --with "$$(grep -i '^pillow==' scripts/docs-requirements.txt)" \
		python3 scripts/social-cards.py server tmp/social-card-full.png
	pngquant --quality=80-95 --speed 1 --strip --skip-if-larger \
		--output internal/ui/static/brand/social-card.png --force tmp/social-card-full.png

# docs-check-tracked fails when internal planning or report files are tracked.
docs-check-tracked:
	./scripts/docs-check-tracked.sh

# docs-verify-payload checks the built site/ directory (make docs-build) holds
# the expected public files and no internal material.
docs-verify-payload:
	./scripts/docs-verify-payload.sh

# DOCS_URL points at a local server serving the generated public site.
docs-theme-test:
	@test -n "$(DOCS_URL)" || { echo "usage: make docs-theme-test DOCS_URL=http://127.0.0.1:PORT" >&2; exit 2; }
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then npm --prefix loadtest/render/driver ci --ignore-scripts --no-audit --no-fund; fi
	node scripts/docs-theme-browser-test.mjs "$(DOCS_URL)"

# test-wait-pypi-e2e runs wait-pypi against local fixture indexes: complete,
# missing a wheel, not JSON, and absent. Needs python3 and curl, no network.
.PHONY: test-wait-pypi-e2e
test-wait-pypi-e2e:
	./scripts/wait-pypi-e2e.sh

# Complete long-lived CLI contract gate. Requires uv, curl, and all four shells.
test-cli-release-contract: test-cli-compatibility-e2e test-shell-completion-e2e

# test-remote-e2e launches a control plane and a real `shinyhub worker` against
# the local Docker daemon, deploys an app onto the remote tier with two
# replicas, and asserts the full data path plus recovery behaviors (bundle
# dedup, agent-tunnel routing, control-plane-restart re-adoption, worker-down
# lost-replica handling). Requires a local daemon without ShinyHub workloads.
test-remote-e2e:
	./scripts/test-remote-e2e-cleanup.sh
	./scripts/remote-e2e.sh

# test-handoff builds the binary and verifies a SIGHUP upgrade hands off both
# the main and metrics listeners with no connection-refused gap and a new
# process taking over (zero-downtime upgrade). No Docker required.
test-handoff:
	./scripts/handoff-e2e.sh

# test-postgres spins up a throwaway Postgres 16 in Docker and runs Go tests
# against it (SHINYHUB_TEST_POSTGRES_DSN). Each test gets an isolated
# database. Requires Docker and uses PostgreSQL 16 pg_dump and pg_restore on
# PATH for the backup tests. SQLite remains the default backend for `make test`.
test-postgres:
	./scripts/postgres-test.sh "$(TEST_SHARD)"

# test-ha builds the binary, spins up a throwaway Postgres, starts TWO shinyhub
# instances against it, kills the active with SIGKILL, and asserts the standby
# keeps serving the same live replica and acquires the control-plane lease.
# Requires Docker. Gated behind the `integration` build tag, so `make test` and
# `make test-postgres` never run it.
test-ha:
	./scripts/ha-failover-e2e.sh

# test-fargate-it runs the Fargate runtime's real-cluster smoke test (launch a
# task, assert routing + inventory + durable AWS Logs handoff, stop it, and
# prove the stopped task keeps the same immutable handoff). It is gated behind
# the `integration` build tag and skips unless SHINYHUB_FARGATE_IT_CLUSTER (and
# the related SHINYHUB_FARGATE_IT_* vars documented in integration_test.go)
# are set. There is no open-source ECS emulator that supports the Fargate awsvpc
# RunTask path, so this requires a real ECS cluster and AWS credentials; running
# it launches a billed Fargate task and then stops it.
test-fargate-it:
	GOWORK=off go test -tags=integration -run TestIntegration -count=1 -v -timeout 12m ./internal/fargate/...

# test-provider-logs-it reuses any retained CloudWatch stream to prove that
# adjacent API viewers share one real provider read and export bounded metrics.
# It creates no AWS resources. Set the SHINYHUB_PROVIDER_LOG_IT_* variables
# documented in internal/api/provider_logs_integration_test.go.
test-provider-logs-it:
	GOWORK=off go test -tags=integration -run TestIntegrationProviderLogsMultiViewer -count=1 -v -timeout 2m ./internal/api

# test-provisioning runs the build-provisioning gate: a real `uv sync` through
# the production Landlock-sandboxed build path, covering the corp shape that
# broke native deploys twice (managed-Python provisioning into the per-app
# UV_PYTHON_INSTALL_DIR, and private-index env vars surviving the build env
# allowlist - the #40/#41 regression class, invisible on dev boxes with a
# matching system Python and PyPI-only deps). Needs Linux (Landlock), uv on
# PATH, and network (uv downloads a managed CPython once). On non-Linux hosts
# it runs inside a Linux container when Docker is available and skips cleanly
# otherwise. CI and the release workflow run it for real.
test-provisioning:
	@if [ "$$(uname -s)" = "Linux" ]; then \
		command -v uv >/dev/null 2>&1 || { echo "test-provisioning: uv not on PATH"; exit 1; }; \
		SHINYHUB_LIVE_UV=1 go test ./internal/deploy/ -run 'E2E_Live' -count=1 -v -timeout 15m; \
	elif command -v docker >/dev/null 2>&1; then \
		docker run --rm --security-opt seccomp=unconfined -e SHINYHUB_LIVE_UV=1 \
		  -v "$$PWD":/src -w /src golang:1.26 \
		  bash -c 'curl -LsSf https://astral.sh/uv/install.sh | sh >/dev/null 2>&1 && \
		           PATH=$$HOME/.local/bin:$$PATH GOFLAGS=-buildvcs=false GOWORK=off \
		           go test ./internal/deploy/ -run E2E_Live -count=1 -v -timeout 15m'; \
	else \
		echo "test-provisioning: skipping (needs Linux with Landlock, or Docker)"; \
	fi

# lint vets the tree as built, then once more with the build tags of the tests
# that the default suite never compiles (integration = real AWS ECS, e2e =
# proxy distribution). Without the second pass those tests rot silently when
# the code they call is renamed. check-ci-apt keeps every CI apt refresh behind
# scripts/ci-apt-sources.sh.
lint:
	./scripts/check-ci-apt.sh
	go vet ./...
	go vet -tags "integration e2e" ./...

# skill-lint runs static checks on the deploy-shinyhub skill: frontmatter,
# example bundle present, referenced docs exist, no em/en dashes. No network or
# build, so it is safe to run anywhere; CI runs it on every push.
skill-lint:
	./scripts/skill-lint.sh

# skill-smoke stands up a server and deploys the skill's example app exactly as
# skills/deploy-shinyhub/SKILL.md documents, asserting the proxy serves it (200).
# The example app installs `shiny` via uv on first start, so this needs uv plus
# network; it SKIPS (exit 0) when uv is absent so offline runs stay green. CI
# installs uv and runs it for real.
skill-smoke:
	./scripts/skill-smoke.sh

# fmt rewrites all tracked Go files with gofmt (go 1.26 canonical formatting).
# Scoped to tracked files via git ls-files so nested worktrees under .claude/
# or .claire/ are never reformatted. Run as a standalone maintenance commit.
fmt:
	gofmt -w $$(git ls-files '*.go')

# fmt-check fails if any tracked Go file is not gofmt-clean. Wire into lint/CI
# once the repo has been swept clean with `make fmt`.
fmt-check:
	@unformatted=$$(gofmt -l $$(git ls-files '*.go')); \
	if [ -n "$$unformatted" ]; then echo "gofmt needed (run make fmt):"; echo "$$unformatted"; exit 1; fi

run: build
	SHINYHUB_DEV_STATIC=./internal/ui/static \
	SHINYHUB_AUTH_SECRET=dev-secret-do-not-use-in-production \
	SHINYHUB_LOG_FORMAT=text \
	SHINYHUB_ADMIN_USER=admin \
	SHINYHUB_ADMIN_PASSWORD=admin \
	./bin/shinyhub serve

# dev runs the server with live reload via air. Go changes trigger a rebuild;
# edits to internal/ui/static/ are served from disk (no rebuild) thanks to
# SHINYHUB_DEV_STATIC. `make bootstrap` installs the pinned Air binary locally.
dev:
	@test -x $(AIR_BIN) || { echo "Development tools are missing. Run: make bootstrap"; exit 1; }
	SHINYHUB_DEV_STATIC=./internal/ui/static \
	SHINYHUB_AUTH_SECRET=dev-secret-do-not-use-in-production \
	SHINYHUB_LOG_FORMAT=text \
	SHINYHUB_ADMIN_USER=admin \
	SHINYHUB_ADMIN_PASSWORD=admin \
	$(AIR_BIN)

# dev-reset archives the local control-plane state instead of deleting it. The
# timestamped backup under tmp/ can be moved back until `make clean` removes it.
dev-reset:
	@mkdir -p tmp
	@if [ -e data ]; then \
		backup="tmp/dev-data-backup-$$(date +%Y%m%d-%H%M%S)"; \
		mv data "$$backup"; \
		echo "Archived local state to $$backup"; \
	else \
		echo "No local data directory to reset"; \
	fi
	@mkdir -p data
	@echo "Fresh local state is ready; log in with admin / admin after make dev"

goreleaser-check:
	goreleaser check

# release-notes extracts one version's section from CHANGELOG.md into
# tmp/release-notes.md, which the release workflow hands to GoReleaser as
# `release --release-notes`. CHANGELOG.md is the single authored source for
# release notes: vership generates it at bump time and it stays editable until
# the tag lands, so the GitHub release body and the file in the repo cannot
# drift. GoReleaser's own changelog generation is off (.goreleaser.yaml).
#
# VERSION defaults to package.json, which vership bumps in the same commit as
# CHANGELOG.md; the workflow passes the tag instead. The section is matched
# literally rather than by regex so a version's dots cannot match other
# characters. An empty extraction fails the build: blank release notes would
# publish as a normal-looking release and nothing downstream would flag it.
#
# The output lives under tmp/ rather than dist/ because `goreleaser --clean`
# wipes dist/ before it reads the file.
RELEASE_NOTES_FILE ?= tmp/release-notes.md
VERSION ?= $(shell sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' package.json | head -1)

release-notes:
	@mkdir -p $(dir $(RELEASE_NOTES_FILE))
	@awk -v ver="$(VERSION)" ' \
		index($$0, "## [" ver "]") == 1 { inblock = 1; print; next } \
		inblock && index($$0, "## ") == 1 { exit } \
		inblock { print } \
	' CHANGELOG.md > $(RELEASE_NOTES_FILE)
	@test -s $(RELEASE_NOTES_FILE) || { \
		rm -f $(RELEASE_NOTES_FILE); \
		echo "release-notes: CHANGELOG.md has no '## [$(VERSION)]' section"; \
		exit 1; \
	}
	@echo "release-notes: $(VERSION) -> $(RELEASE_NOTES_FILE) ($$(wc -l < $(RELEASE_NOTES_FILE) | tr -d ' ') lines)"

# build-runner-image builds the reference Python Fargate runner image. The
# image is not required for local development but is needed for ECS-based
# deployments. Requires Docker.
build-runner-image:
	docker build -t shinyhub-fargate-runner:latest build/fargate-runner/

# load-test runs k6 scenarios against a running ShinyHub server.
# LT_SLUG is required. LT_SCENARIO controls which scenario runs:
#   sessions    (default) - ramp to LT_SESSIONS concurrent WebSocket sessions
#   cold-start            - measure wake latency for a hibernated app
#   both                  - run cold-start then sessions
# Set ASSERT=1 to enable k6 thresholds (cold start p95<15s, session rate>99%).
# See docs/load-testing.md for the full parameter reference.
load-test: ## Run k6 load tests (LT_SLUG required; see docs/load-testing.md)
	@command -v k6 >/dev/null 2>&1 || { echo "k6 not found. Install: brew install k6 (https://k6.io/docs/get-started/installation/)"; exit 1; }
	@test -n "$(LT_SLUG)" || { echo "LT_SLUG is required, e.g. make load-test LT_SLUG=myapp"; exit 1; }
	@mkdir -p loadtest/results
	@K6_FLAGS="-e LT_HOST=$(or $(LT_HOST),http://127.0.0.1:8080)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_SLUG=$(LT_SLUG)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_SESSIONS=$(or $(LT_SESSIONS),100)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_RAMP=$(or $(LT_RAMP),30s)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_HOLD=$(or $(LT_HOLD),30)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_WS_PATH=$(or $(LT_WS_PATH),/websocket/)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_FIRST_MSG_TIMEOUT=$(or $(LT_FIRST_MSG_TIMEOUT),5)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_COLDSTART_TIMEOUT=$(or $(LT_COLDSTART_TIMEOUT),120)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_AUTH_COOKIE=$(or $(LT_AUTH_COOKIE),)"; \
	K6_FLAGS="$$K6_FLAGS -e ASSERT=$(or $(ASSERT),0)"; \
	scenario="$(or $(LT_SCENARIO),sessions)"; \
	if [ "$$scenario" = "cold-start" ] || [ "$$scenario" = "both" ]; then \
	  echo "==> cold-start scenario (slug=$(LT_SLUG))"; \
	  k6 run $$K6_FLAGS loadtest/coldstart.js; \
	fi; \
	if [ "$$scenario" = "sessions" ] || [ "$$scenario" = "both" ]; then \
	  echo "==> sessions scenario (slug=$(LT_SLUG), VUs=$(or $(LT_SESSIONS),100))"; \
	  k6 run $$K6_FLAGS loadtest/sessions.js; \
	fi

# load-test-isolation runs the HOL-elimination scenario (loadtest/hol.js) to
# prove that per_session isolation eliminates head-of-line blocking.
# At least one of LT_SLUG_MUX or LT_SLUG_ISO must be set. Provide both to
# record a side-by-side comparison in a single k6 run.
#   LT_SLUG_MUX  - slug of an app configured with worker_isolation=multiplex
#   LT_SLUG_ISO  - slug of an app configured with worker_isolation=per_session
#   ASSERT=1     - enable the threshold: hol_light_ms{mode:iso} p(95) < 3 s
# See docs/isolation.md for setup instructions and result interpretation.
load-test-isolation: ## HOL-elimination acceptance scenario (LT_SLUG_MUX and/or LT_SLUG_ISO required)
	@command -v k6 >/dev/null 2>&1 || { echo "k6 not found. Install: brew install k6 (https://k6.io/docs/get-started/installation/)"; exit 1; }
	@test -n "$(LT_SLUG_MUX)$(LT_SLUG_ISO)" || { echo "Set LT_SLUG_MUX and/or LT_SLUG_ISO, e.g. make load-test-isolation LT_SLUG_ISO=demo-iso"; exit 1; }
	@mkdir -p loadtest/results
	@K6_FLAGS="-e LT_HOST=$(or $(LT_HOST),http://127.0.0.1:8080)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_SLUG_MUX=$(or $(LT_SLUG_MUX),)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_SLUG_ISO=$(or $(LT_SLUG_ISO),)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_SESSIONS=$(or $(LT_SESSIONS),50)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_RAMP=$(or $(LT_RAMP),30s)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_HOLD=$(or $(LT_HOLD),60)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_WS_PATH=$(or $(LT_WS_PATH),/websocket/)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_FIRST_MSG_TIMEOUT=$(or $(LT_FIRST_MSG_TIMEOUT),5)"; \
	K6_FLAGS="$$K6_FLAGS -e LT_AUTH_COOKIE=$(or $(LT_AUTH_COOKIE),)"; \
	K6_FLAGS="$$K6_FLAGS -e ASSERT=$(or $(ASSERT),0)"; \
	echo "==> HOL isolation scenario (mux=$(or $(LT_SLUG_MUX),(none)), iso=$(or $(LT_SLUG_ISO),(none)), sessions=$(or $(LT_SESSIONS),50))"; \
	k6 run $$K6_FLAGS loadtest/hol.js

# render-rig-up boots the 2-vCPU husker microVM running ShinyHub plus the
# synthetic render-cost app, and prints the reachable base URL.
# RIG_DAEMON_HOST is required: the address this machine uses to reach the
# husker daemon. It is never committed.
render-rig-up: ## Boot the render-saturation rig VM (RIG_DAEMON_HOST required)
	@test -n "$(RIG_DAEMON_HOST)" || { echo "RIG_DAEMON_HOST is required, e.g. make render-rig-up RIG_DAEMON_HOST=203.0.113.10"; exit 1; }
	@./loadtest/render/rig.sh up

render-rig-down: ## Destroy the render-saturation rig VM
	@./loadtest/render/rig.sh down

# test-render-rig runs the rig's own unit suites: the Python burn calibration
# and the Node verdict helpers. Neither needs a VM or a browser, so this is
# safe in CI. Kept out of the default `test` target because it needs uv.
# burn_test.py imports app.py, which imports `shiny` (requirements.txt), so
# the ambient python3 is not enough; uv run --with-requirements resolves and
# runs against requirements.txt in one step, matching test-py-identity's
# convention for the same reason.
test-render-rig: ## Unit tests for the render rig (burn calibration + verdict helpers)
	@command -v uv >/dev/null 2>&1 || { echo "uv not found (needed for the Python burn calibration tests)"; exit 1; }
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	cd loadtest/render/app && uv run --with-requirements requirements.txt --no-project python3 -m unittest burn_test -v
	node --test loadtest/render/driver/detect.test.js

# load-test-render drives the rig with real headless browsers.
#   RIG_SESSIONS   number of concurrent browser sessions (default 5)
#   RIG_CADENCE_MS interaction interval per session (default 2000 = aggressive)
#   RIG_DURATION_S run length (default 120)
# See loadtest/render/README.md for the control matrix and how to read results.
load-test-render: ## Drive the render rig with headless browsers (RIG_DAEMON_HOST required)
	@test -n "$(RIG_DAEMON_HOST)" || { echo "RIG_DAEMON_HOST is required"; exit 1; }
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	@if [ ! -d loadtest/render/driver/node_modules ]; then \
	  ( cd loadtest/render/driver && npm install --no-audit --no-fund --silent && npx playwright install chromium ); \
	fi
	@mkdir -p loadtest/results
	@cd loadtest/render/driver && \
	  RIG_URL="$$(../rig.sh url)" \
	  RIG_SLUG="$(or $(RIG_SLUG),rig)" \
	  RIG_SESSIONS="$(or $(RIG_SESSIONS),5)" \
	  RIG_CADENCE_MS="$(or $(RIG_CADENCE_MS),2000)" \
	  RIG_DURATION_S="$(or $(RIG_DURATION_S),120)" \
	  RIG_AUTH_COOKIE="$(or $(RIG_AUTH_COOKIE),)" \
	  node drive.mjs

# iac-validate runs terraform fmt -check, init -backend=false, and validate on
# the aws-ecs module and its minimal example. No AWS credentials are required.
# All steps are also valid locally (make philosophy: CI runs make targets).
iac-validate:
	terraform -chdir=deploy/terraform/aws-ecs fmt -check -recursive
	terraform -chdir=deploy/terraform/aws-ecs init -backend=false
	terraform -chdir=deploy/terraform/aws-ecs validate
	terraform -chdir=deploy/terraform/aws-ecs/examples/minimal init -backend=false
	terraform -chdir=deploy/terraform/aws-ecs/examples/minimal validate

# Release workflow:
#   make release-patch   (or release-minor / release-major)
#   vership.toml pins the repository's own lint/test gates, updates package.json,
#   and regenerates package-lock.json before vership commits, tags, and pushes.
#   GitHub Actions picks up the v* tag and runs GoReleaser.
#   Binaries are attached to the GitHub release automatically.
#   The install script at scripts/install.sh always pulls the latest release.

release-patch:
	vership bump patch

release-minor:
	vership bump minor

release-major:
	vership bump major

# clispec-score builds the binary and scores it against The CLI Spec v0.3.
# Requires clispec v0.3.1+ for output.ci and
# error.exit_code_passthrough support.
# Exits 0 only when score == max. Runtime probes use `hosts`, which reads only
# the local credentials file and succeeds without a server or authentication.
# The authoritative conformance gate is the local test suite
# (internal/cli/schema_test.go, cmd/shinyhub/schema_conformance_test.go);
# this target is an outside-in floor. Pass the probe subcommand explicitly
# because nested subcommand discovery varies by clispec version.
clispec-check:
	@command -v $(CLISPEC) >/dev/null 2>&1 || { echo "clispec $(CLISPEC_MIN_VERSION)+ is required; install it with: cargo install clispec --version '^$(CLISPEC_MIN_VERSION)' --locked"; exit 1; }
	@$(CLISPEC) --version | awk -v minimum="$(CLISPEC_MIN_VERSION)" '{ split($$2, found, "."); split(minimum, need, "."); if (found[1] > need[1] || (found[1] == need[1] && found[2] > need[2]) || (found[1] == need[1] && found[2] == need[2] && found[3] >= need[3])) exit 0; printf "clispec %s+ is required (found %s)\n", minimum, $$2 > "/dev/stderr"; exit 1 }'

clispec-score: clispec-check build ## Score the binary against clispec v0.3
	@$(CLISPEC) --output json score ./bin/shinyhub hosts > /tmp/clispec-score.json
	@python3 -c "import json; d=json.load(open('/tmp/clispec-score.json')); s,m=d['score'],d['max']; print(f'clispec score: {s}/{m}'); raise SystemExit(0 if s==m else 1)"

.PHONY: load-test-mixed test-load-mixed
load-test-mixed: ## Profile a disposable Linux server with mixed HTTP, WebSocket, reporting and wake traffic
	python3 loadtest/mixed/run.py

test-load-mixed: ## Validate the mixed-load verdicts and database telemetry without Docker
	python3 -m unittest discover -s loadtest/mixed -p 'test_*.py'
	go test ./internal/metrics ./loadtest/mixed/fixture -run 'TestDatabasePoolTelemetryTracksCurrentStats|TestTargetResources'

.PHONY: test-browser-announcements-e2e
# Production-server announcement checks use a disposable local database and TLS
# proxy. Set SHINYHUB_ANNOUNCEMENT_FRAMEWORKS=1 for the real framework matrix.
test-browser-announcements-e2e: build
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm ci --no-audit --no-fund; fi
	SHINYHUB_E2E_BINARY=$(CURDIR)/bin/shinyhub node scripts/announcements-browser-e2e.mjs

# The matching Playwright image includes WebKit and the system libraries it
# needs. Only the loopback fixture server is reachable during the browser test.
.PHONY: test-browser-agent-charts-webkit
test-browser-agent-charts-webkit:
	npm ci --ignore-scripts --no-audit --no-fund
	npm --prefix loadtest/render/driver ci --ignore-scripts --no-audit --no-fund
	docker run --rm --init --network none --platform linux/amd64 \
		--mount "type=bind,src=$(CURDIR),dst=/work,readonly" -w /work \
		-e SHINYHUB_E2E_BROWSER=webkit \
		mcr.microsoft.com/playwright:v1.66.1-resolute-amd64@sha256:344d40c9d1fbbe2d17ca69c7fa63e679718d2736f5c566fa9707e34e9a2e1c1e \
		timeout 300 node scripts/agent-charts-browser-e2e.mjs

.PHONY: test-browser-agent-charts-e2e

# Locally bundled renderer, keyboard actions, failures and accessibility.
test-browser-agent-charts-e2e:
	@command -v node >/dev/null 2>&1 || { echo "node not found (Node 20+ required)"; exit 1; }
	@if [ ! -d node_modules/axe-core ]; then npm install --no-audit --no-fund --silent; fi
	@if [ ! -d loadtest/render/driver/node_modules/playwright ]; then cd loadtest/render/driver && npm install --no-audit --no-fund --silent; fi
	node scripts/agent-charts-browser-e2e.mjs

.PHONY: test-browser-shell-e2e
# Production shell and router with deterministic API fixtures; compares pages
# in both themes, desktop/compact/mobile, and expanded/collapsed/drawer states.
test-browser-shell-e2e:
	SHINYHUB_E2E_SHELL_ONLY=1 node scripts/dashboard-ui-browser-e2e.mjs
	node scripts/dashboard-recovery-browser-e2e.mjs

# Validate optional Prometheus alerts, including firing, recovery and idle cases.
# A local promtool takes precedence; CI uses the pinned official image.
PROMETHEUS_IMAGE ?= prom/prometheus:v3.16.0@sha256:e04987641b57704f408e31f6373ba4138ecf27cb4a165d24aabb6c38fddd0f06
.PHONY: test-tracing-alerts
test-tracing-alerts:
	@if command -v promtool >/dev/null 2>&1; then \
		promtool test rules deploy/prometheus/tracing-alerts.test.yml; \
	else \
		docker run --rm --entrypoint /bin/promtool \
			-v "$(CURDIR)/deploy/prometheus:/rules:ro" -w /rules \
			$(PROMETHEUS_IMAGE) test rules tracing-alerts.test.yml; \
	fi
