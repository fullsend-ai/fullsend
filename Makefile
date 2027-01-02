.DEFAULT_GOAL := help
.PHONY: help bootstrap ensure-hooks lint lint-all check fmt \
       go-build go-test go-fmt go-vet go-tidy generate-compat-matrix \
       lint-md-links script-test test ci-local \
       behaviour-test playback-test behaviour-test-unit \
       forgejo-local-up forgejo-local-down forgejo-local-reset forgejo-local-behaviour-test \
       wasm-build wasm-stage wasm-stage-traced mint-cf-worker-test

# Let Go automatically download the toolchain version required by go.mod.
# This ensures local builds use the right version without manual intervention.
# goreleaser is unaffected because it does not invoke Makefile targets.
export GOTOOLCHAIN := auto

help:
	@echo "Available targets:"
	@echo "  help                 - Show this help message"
	@echo "  bootstrap            - Install all development tools"
	@echo "  lint                 - Run linting on staged changes"
	@echo "  lint-all             - Run linting on all files"
	@echo "  check                - Run ruff and ty checks on Python"
	@echo "  fmt                  - Format Python code with ruff"
	@echo "  go-build             - Build the fullsend binary"
	@echo "  go-test              - Run Go tests with race detection and coverage"
	@echo "  go-fmt               - Format Go code"
	@echo "  go-vet               - Run go vet"
	@echo "  go-tidy              - Run go mod tidy"
	@echo "  generate-compat-matrix - Regenerate the platform compatibility page from the behaviour tests"
	@echo "  lint-md-links        - Check markdown files for broken in-repo links and anchors"
	@echo "  script-test          - Run shell and Python script tests (including Semgrep ruleset drift)"
	@echo "  test                 - Run all checks: lint-all, go-test, script-test"
	@echo "  ci-local             - Run CI checks in a container matching the ubuntu-24.04 runner (T=\"targets\"; see hack/ci-local)"
	@echo "  behaviour-test       - Run Gherkin behaviour tests (installs fullsend per-repo; CI: OIDC mint)"
	@echo "  playback-test        - Run @playback behaviour scenarios on the dummy-playback runtime (CI: OIDC mint)"
	@echo "  behaviour-test-unit  - Run behaviour-tagged pkg/behaviourtest and internal/forge unit tests (mirrors lint.yml)"
	@echo "  forgejo-local-up     - Start (or restart) the persistent local Forgejo + Runner stack and wait until ready"
	@echo "  forgejo-local-down   - Stop the local Forgejo stack, keeping its state"
	@echo "  forgejo-local-reset  - Remove the local Forgejo stack's state and reseed it"
	@echo "  forgejo-local-behaviour-test - Run behaviour-test with ENVIRONMENT=forgejo-ext against the local Forgejo stack"
	@echo "  wasm-build           - Build mintcore WASM binary and report gzip size vs Workers limits"
	@echo "  wasm-stage           - Build and stage WASM + wasm_exec.js into CF Worker source tree"
	@echo "  mint-cf-worker-test  - Build WASM, install deps, and run CF Worker bridge smoke tests"

# Install all development tools needed for linting, formatting, and pre-commit hooks.
# Prerequisites: uv (https://docs.astral.sh/uv/) and go (https://go.dev/)
#
# Installs tools to ~/.local/ so no root access is required.  Ensure
# ~/.local/bin is on your PATH (most distros include this by default).
BOOTSTRAP_TOOL_DIR := $(HOME)/.local/share/uv-tools
BOOTSTRAP_BIN_DIR  := $(HOME)/.local/bin

bootstrap:
	@mkdir -p "$(BOOTSTRAP_BIN_DIR)"
	@echo "==> Installing Python 3.12 (via uv)..."
	uv python install 3.12
	@echo "==> Installing ruff (linter/formatter)..."
	UV_TOOL_DIR="$(BOOTSTRAP_TOOL_DIR)" UV_TOOL_BIN_DIR="$(BOOTSTRAP_BIN_DIR)" uv tool install ruff || \
	UV_TOOL_DIR="$(BOOTSTRAP_TOOL_DIR)" UV_TOOL_BIN_DIR="$(BOOTSTRAP_BIN_DIR)" uv tool upgrade ruff
	@echo "==> Installing ty (type checker)..."
	UV_TOOL_DIR="$(BOOTSTRAP_TOOL_DIR)" UV_TOOL_BIN_DIR="$(BOOTSTRAP_BIN_DIR)" uv tool install ty || \
	UV_TOOL_DIR="$(BOOTSTRAP_TOOL_DIR)" UV_TOOL_BIN_DIR="$(BOOTSTRAP_BIN_DIR)" uv tool upgrade ty
	@echo "==> Installing pre-commit..."
	UV_TOOL_DIR="$(BOOTSTRAP_TOOL_DIR)" UV_TOOL_BIN_DIR="$(BOOTSTRAP_BIN_DIR)" uv tool install pre-commit || \
	UV_TOOL_DIR="$(BOOTSTRAP_TOOL_DIR)" UV_TOOL_BIN_DIR="$(BOOTSTRAP_BIN_DIR)" uv tool upgrade pre-commit
	@echo "==> Installing actionlint (GitHub Actions linter)..."
	GOBIN="$(BOOTSTRAP_BIN_DIR)" go install github.com/rhysd/actionlint/cmd/actionlint@latest
	@echo "==> Installing gitleaks (secret scanner)..."
	GOBIN="$(BOOTSTRAP_BIN_DIR)" go install github.com/zricethezav/gitleaks/v8@latest
	@echo "==> Installing lychee (markdown link checker)..."
	curl -sSfL "https://github.com/lycheeverse/lychee/releases/download/lychee-v0.24.2/lychee-x86_64-unknown-linux-gnu.tar.gz" -o /tmp/lychee.tar.gz
	echo "1f4e0ef7f6554a6ed33dd7ac144fb2e1bbed98598e7af973042fc5cd43951c9a  /tmp/lychee.tar.gz" | sha256sum -c
	tar xzf /tmp/lychee.tar.gz -C "$(BOOTSTRAP_BIN_DIR)" --strip-components=1 lychee-x86_64-unknown-linux-gnu/lychee
	@echo "==> Installing pinact (GitHub Actions SHA-pin checker)..."
	curl -sSfL "https://github.com/suzuki-shunsuke/pinact/releases/download/v4.1.0/pinact_linux_amd64.tar.gz" -o /tmp/pinact.tar.gz
	echo "8fcbf1b3e95551c82fd995535e3c1defa70e23299ce36eb3afd6c98778de6ca0  /tmp/pinact.tar.gz" | sha256sum -c
	tar xzf /tmp/pinact.tar.gz -C "$(BOOTSTRAP_BIN_DIR)" pinact
	@echo "==> Installing pre-commit hooks..."
	PATH="$(BOOTSTRAP_BIN_DIR):$(PATH)" pre-commit install
	@echo ""
	@echo "==> Bootstrap complete!"
	@echo "    Make sure $(BOOTSTRAP_BIN_DIR) is on your PATH."

ensure-hooks:
	@if [ -z "$$CI" ] && [ -z "$$(git config --get core.hooksPath 2>/dev/null)" ]; then \
		hooks_dir=$$(git rev-parse --git-path hooks 2>/dev/null); \
		if [ -n "$$hooks_dir" ] && [ ! -f "$$hooks_dir/pre-commit" ]; then \
			echo "==> Installing pre-commit hooks..."; \
			pre-commit install; \
		fi; \
	fi

lint: ensure-hooks
	pre-commit run

lint-all: ensure-hooks
	pre-commit run --all-files

check:
	uvx ruff@0.15.7 check .
	uvx ty@0.0.115 check hack/

fmt:
	uvx ruff@0.15.7 format .

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")

go-build:
	go build -ldflags "-X github.com/fullsend-ai/fullsend/internal/buildinfo.version=$(VERSION)" -o bin/fullsend ./cmd/fullsend/

go-test:
	GH_TOKEN= GITHUB_TOKEN= \
	GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=commit.gpgsign GIT_CONFIG_VALUE_0=false \
	go test -race -timeout 20m -coverprofile=cover-default.out ./...
	cd internal/mintcore && \
	GH_TOKEN= GITHUB_TOKEN= \
	GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=commit.gpgsign GIT_CONFIG_VALUE_0=false \
	go test -race -timeout 20m -tags github -coverprofile=../../cover-github.out ./...
	@# Merge coverage profiles from both test runs into coverage.out.
	@head -1 cover-default.out > coverage.out
	@tail -n +2 cover-default.out >> coverage.out
	@tail -n +2 cover-github.out >> coverage.out
	@go tool cover -func=coverage.out | tail -1
	@rm -f cover-default.out cover-github.out

go-fmt:
	gofmt -l -w .

go-vet:
	go vet ./...

go-tidy:
	go mod tidy

# Regenerate docs/reference/platform-compatibility.md from the behaviour
# feature files and pkg/behaviourtest/platforms.go.
# TestPlatformCompatibilityDocUpToDate fails when the committed page is stale.
generate-compat-matrix:
	go run ./pkg/behaviourtest/compatmatrix/cmd/generate-compat-matrix

wasm-build:
	@echo "==> Building mintcore WASM binary (GOOS=js GOARCH=wasm)..."
	cd cmd/mint-wasm && GOOS=js GOARCH=wasm go build -ldflags "-s -w" -o mint.wasm .
	@raw_size=$$(wc -c < cmd/mint-wasm/mint.wasm); \
	gz_size=$$(gzip -c cmd/mint-wasm/mint.wasm | wc -c); \
	raw_mb=$$(echo "scale=2; $$raw_size / 1048576" | bc); \
	gz_mb=$$(echo "scale=2; $$gz_size / 1048576" | bc); \
	echo "==> WASM artifact: cmd/mint-wasm/mint.wasm"; \
	echo "    Raw size: $$raw_mb MB ($$raw_size bytes)"; \
	echo "    Gzip size: $$gz_mb MB ($$gz_size bytes)"; \
	if [ "$$gz_size" -le 3145728 ]; then \
		echo "    ✓ Within Workers Free tier limit (3 MB gzip)"; \
	elif [ "$$gz_size" -le 10485760 ]; then \
		echo "    ⚠ Exceeds Free tier (3 MB); within Workers Paid tier limit (10 MB gzip)"; \
	else \
		echo "    ✗ Exceeds Workers Paid tier limit (10 MB gzip)"; \
		exit 1; \
	fi
	@echo "==> WASM build OK"

# Stage WASM binary and wasm_exec.js into the CF Worker source tree.
# Run after wasm-build to prepare for `wrangler dev` or `wrangler deploy`.
WORKERSRC_DIR := internal/dispatch/cf/workersrc
wasm-stage: wasm-build
	@echo "==> Staging WASM artifacts into $(WORKERSRC_DIR)..."
	cp cmd/mint-wasm/mint.wasm $(WORKERSRC_DIR)/mintcore.wasm
	cp "$$(go env GOROOT)/lib/wasm/wasm_exec.js" $(WORKERSRC_DIR)/wasm_exec.js
	@echo "==> Staged: $(WORKERSRC_DIR)/mintcore.wasm, $(WORKERSRC_DIR)/wasm_exec.js"

# Stage a second WASM binary with a test OTLP traces endpoint stamped in
# (the same -ldflags mechanism `fullsend mint deploy` uses). Only the Worker
# tracing bridge tests (src/index.tracing.test.ts) import it; never deploy it.
# Keep the endpoint in sync with TEST_COLLECTOR_URL in that test file.
wasm-stage-traced:
	@echo "==> Building traced mintcore WASM binary for Worker bridge tests..."
	cd cmd/mint-wasm && GOOS=js GOARCH=wasm go build \
		-ldflags "-s -w -X main.otlpTracesEndpoint=https://collector.test/v1/traces -X main.traceDeployment=worker-bridge-test" \
		-o ../../$(WORKERSRC_DIR)/mintcore-traced.wasm .

# Run CF Worker bridge smoke tests.
# Works on a clean checkout: stages WASM, installs locked npm deps, runs vitest.
# Do not rename: .github/workflows/mint-cf-worker-test.yml calls this target.
mint-cf-worker-test: wasm-stage wasm-stage-traced
	@echo "==> Installing CF Worker npm dependencies..."
	cd $(WORKERSRC_DIR) && npm ci --no-audit --no-fund
	@echo "==> Type-checking CF Worker source (production + test files)..."
	cd $(WORKERSRC_DIR) && npm run typecheck && npm run typecheck:tests
	@echo "==> Running CF Worker bridge smoke tests..."
	cd $(WORKERSRC_DIR) && npm test
	@echo "==> Worker smoke tests passed"

lint-md-links:
	lychee --offline --no-progress --include-fragments --exclude-path node_modules --exclude-path experiments --exclude-path docs/archived-roadmaps/2026-07.md '**/*.md'

define run-timed
	@start=$$(date +%s); \
	rc=0; $(1) || rc=$$?; \
	elapsed=$$(($$(date +%s) - $$start)); \
	printf '::debug::script-test timing: %s completed in %ds\n' '$(1)' "$$elapsed"; \
	exit $$rc
endef

script-test:
	$(call run-timed,bash scripts/check-live-test-relevance-test.sh)
	$(call run-timed,bash scripts/check-e2e-authorization-test.sh)
	$(call run-timed,bash scripts/vouch-sweep-test.sh)
	$(call run-timed,bash scripts/notify-adr-merge-test.sh)
	$(call run-timed,bash scripts/redact-behaviour-artifacts-test.sh)
	$(call run-timed,bash scripts/run-with-infra-retry-test.sh)
	$(call run-timed,bash .github/scripts/check-fix-eligibility-test.sh)
	$(call run-timed,bash .github/scripts/configure-podman-dns-test.sh)
	$(call run-timed,bash .github/scripts/count-fix-commits-test.sh)
	$(call run-timed,bash .github/scripts/jira-poll-record-digest-test.sh)
	$(call run-timed,bash .github/scripts/pre-fetch-review-body-test.sh)
	$(call run-timed,bash .github/scripts/report-agent-startup-failure-test.sh)
	$(call run-timed,bash .github/scripts/retry-with-backoff-test.sh)
	$(call run-timed,bash scripts/check-agents-gate-pin-test.sh)
	$(call run-timed,bash scripts/semgrep-scan-test.sh)
	$(call run-timed,bash scripts/verify-release-tag-test.sh)
	$(call run-timed,bash scripts/verify-published-images-test.sh)
	$(call run-timed,bash skills/cutting-releases/scripts/prepend-release-highlights-test.sh)
	$(call run-timed,bash skills/e2e-health/scripts/scan-ratelimit-evidence_test.sh)
	$(call run-timed,bash scripts/renovate/update-go-checksums-test.sh)
	$(call run-timed,bash scripts/renovate/update-pin-checksums-test.sh)
	$(call run-timed,bash internal/scaffold/fullsend-repo/scripts/pre-fetch-prior-review-test.sh)
	$(call run-timed,bash internal/scaffold/fullsend-repo/.github/scripts/setup-agent-env-test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/prepare_validation_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/gateway_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/cleanup_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/run_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/lib_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/setup_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/vm_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/create-openshift-vm_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/create-gcp-vm_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/podman-prune_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/os-update_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/grow-root-fs_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/health-probe_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/health-check_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/virtctl-repair-podman-secret-store_test.sh)
	$(call run-timed,bash hack/setup-e2e-inference-gateway_test.sh)
	$(call run-timed,bash e2e/org-pool/setup-org_test.sh)
	$(call run-timed,bash hack/pad-e2e-org-repos_test.sh)
	$(call run-timed,bash internal/runtime/kill_stray_processes_test.sh)
	$(call run-timed,bash hack/ci-local/ci-local_test.sh)
	$(call run-timed,python3 skills/topissues/scripts/topissues_test.py)
	$(call run-timed,python3 skills/nextwork/scripts/nextwork_test.py)
	$(call run-timed,python3 skills/adr-corner/scripts/adr_corner_test.py)
	$(call run-timed,python3 skills/analyze-transcript/analyze_transcript_test.py)
	$(call run-timed,python3 skills/user-forum-whats-new/scripts/gather_test.py)
	$(call run-timed,python3 -m pytest .github/scripts/semgrep_ruleset_drift_test.py -q)
	$(call run-timed,python3 -m pytest gitlint_rules_test.py -v)
	$(call run-timed,python3 -m pytest hack/check_gateway_doc_configs_test.py -q)
	$(call run-timed,python3 -m pytest hack/tool_fetch_pins_test.py -q)
	$(call run-timed,python3 -m pytest hack/workflow_triggers_test.py -q)
	$(call run-timed,python3 -m pytest internal/security/hooks/ -q)
	$(call run-timed,node --test internal/runtime/pi_extension/*.test.mjs)

test: lint-all go-test script-test

# Run CI checks in a container matching the ubuntu-24.04 runner, for macOS and
# non-Ubuntu Linux (#8479). Default: everything PR CI runs.
#   make ci-local T="go-test lint-all"
ci-local:
	hack/ci-local/ci-local $(or $(T),ci)

# Capabilities the runner declares for @requires:capability:<name> scenarios.
# Declared here rather than in the e2e workflow so a PR that adds a gated
# scenario exercises it on its own CI run: the Makefile always comes from the
# PR head, while a fork PR's /ok-to-test run takes e2e.yml from main
# (same-repo PRs run on pull_request, which takes e2e.yml from the PR merge
# ref). runtime-pi:
# fullsend-sandbox:latest ships pi since v0.37.0; each pi scenario costs one
# small haiku run on the pool repo's Vertex WIF. Override to skip them:
#   BEHAVIOUR_CAPABILITIES= make behaviour-test
# inference-gateway and inference-gateway-api-key
# (features/runtime/inference-gateway*.feature) reach no real model: the
# dummy runtime calls the E2E test gateway's echo models. They skip when
# E2E_INFERENCE_GATEWAY_URL (and, for the api-key scenario,
# E2E_INFERENCE_GATEWAY_TEST_KEY) is unset. e2e.yml passes both to authorized
# PRs, including forks (docs/guides/dev/e2e-testing.md).
# runtime-pi-gateway, runtime-codex-gateway and runtime-claude-gateway (real
# model runs) and inference-gateway-reseed (holds the sandbox for a 330 s
# wait) are deliberately not declared; run them on demand with the full list
# (docs/guides/dev/e2e-testing.md), e.g.
#   BEHAVIOUR_CAPABILITIES=runtime-pi,inference-gateway,inference-gateway-api-key,runner-secret-overlay-guard,runtime-pi-gateway,runtime-codex-gateway,runtime-claude-gateway,inference-gateway-reseed
# runtime-pi-openai (features/runtime/pi-openai.feature) is deliberately not
# declared: it needs an OpenAI organization mapped to the pool repositories
# (docs/guides/infrastructure/openai-workload-identity.md). Add it here once
# that exists.
# runtime-codex-openai (features/runtime/codex-openai.feature) is undeclared
# for the same reason, and codex has no direct Vertex path — so unlike pi it
# has no default behaviour coverage at all until that organization exists.
# runtime-opencode (features/runtime/opencode.feature) is not declared until
# fullsend-sandbox:latest ships OpenCode, i.e. after the image change is
# published from main; then add it here (one small haiku run on Vertex).
# runner-secret-overlay-guard
# (features/dispatch/runner-secret-overlay-guard.feature) is declared so
# both scenarios run in the default suite and a guard regression fails it
# instead of passing unnoticed. The eight live runs behind
# harnessLogPollWindow's 5s measurement exercised the allowed scenario
# only. The gate stays so BEHAVIOUR_CAPABILITIES= can still skip the
# refused scenario on demand.
# fetch-allowlist-gate (features/dispatch/fetch-allowlist-gate.feature) is
# not declared until its scenario has passed one live run. A dev run (an
# authorized PR or the merge queue) installs the PR head's fullsend
# binary; a stage run (push to main) takes main's. Run make behaviour-test
# on demand with fetch-allowlist-gate added to BEHAVIOUR_CAPABILITIES, on
# dev against the fix or on stage once it is on main; when that passes,
# declare it here (#9291).
# fork-pr-workflow-run (features/dispatch/fork-bash-routing.feature) needs
# GitHub's workflow_run event, which the GitHub emulator does not send. Like
# fetch-allowlist-gate it is not declared until its scenario has passed one
# live run; run it on demand with fork-pr-workflow-run added.
BEHAVIOUR_CAPABILITIES ?= runtime-pi,inference-gateway,inference-gateway-api-key,runner-secret-overlay-guard

# Runs through scripts/run-with-infra-retry.sh: a failed attempt whose
# failure-class report classifies the run as infrastructure is re-run
# exactly once; scenario-classified failures and missing reports fail
# immediately without a retry. The retry reruns only the scenarios that
# failed, and each go test attempt keeps its own -timeout 45m — see the
# timeout budgeting discussion in docs/guides/dev/behaviour-testing.md.
behaviour-test:
	BEHAVIOUR_CAPABILITIES="$(BEHAVIOUR_CAPABILITIES)" ./scripts/run-with-infra-retry.sh go test -tags behaviour -race -v -count=1 -timeout 45m ./e2e/behaviour/

# Dummy-playback behaviour suite (e2e/behaviour/playback_suite_test.go ->
# behaviourtest.RunPlaybackSuite). Built with -tags playback only, never
# together with "behaviour": that would compile TestBehaviourSuite in too and
# run both suites. RunPlaybackSuite fixes the @playback tag filter (GODOG_TAGS
# is ignored), sets PLAYBACK_RUNTIME=dummy-playback, and otherwise reads the
# same env as behaviour-test (ENVIRONMENT, BEHAVIOUR_*, E2E_*, GODOG_CONCURRENCY,
# BEHAVIOUR_ARTIFACT_DIR) and leases repo slots across the pool orgs through
# the same shared install driver.
# The timeout matches behaviour-test; a CI job running this target must use
# the same timeout-minutes. Like behaviour-test, this target routes through
# scripts/run-with-infra-retry.sh: an infrastructure-classified failed run
# is re-run exactly once, for its failed scenarios only, and each go test
# attempt keeps its own -timeout 45m — see the timeout budgeting
# discussion in docs/guides/dev/behaviour-testing.md.
playback-test:
	./scripts/run-with-infra-retry.sh go test -tags playback -race -v -count=1 -timeout 45m ./e2e/behaviour/

# Unit tests behind the behaviour build tag - the same tagged
# invocation lint.yml's test job runs in CI (Run behaviour-tagged unit
# tests step). Covers the tagged pkg/behaviourtest tests (report,
# template) that the untagged go-test target skips, plus internal/forge
# in the same invocation.
behaviour-test-unit:
	GH_TOKEN= GITHUB_TOKEN= \
	GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=commit.gpgsign GIT_CONFIG_VALUE_0=false \
	go test -race -tags behaviour ./pkg/behaviourtest/... ./internal/forge/...

# Persistent local Forgejo + Forgejo Runner stack for ENVIRONMENT=forgejo-ext
# runs (hack/forgejo-local; pinned versions and engine handling come from
# pkg/behaviourtest/drivers/install/forgejostack). It runs on the Docker or
# Podman engine selected by DOCKER_HOST, CONTAINER_HOST, or the default
# sockets. Its data lives in named engine volumes and its generated local
# credentials in FORGEJO_LOCAL_STATE_DIR (git-ignored): up keeps both, down
# keeps both, and only reset removes them and reseeds. The behaviour suite
# itself never starts, stops, or resets a forgejo-ext instance. See
# docs/guides/dev/behaviour-drivers.md#local-forgejo-ext-stack.
FORGEJO_LOCAL_STATE_DIR ?= .forgejo-local
FORGEJO_LOCAL_PORT ?= 3917
FORGEJO_LOCAL = go run ./hack/forgejo-local --state-dir "$(FORGEJO_LOCAL_STATE_DIR)" --port "$(FORGEJO_LOCAL_PORT)"

forgejo-local-up:
	$(FORGEJO_LOCAL) up

forgejo-local-down:
	$(FORGEJO_LOCAL) down

forgejo-local-reset:
	$(FORGEJO_LOCAL) reset

# Brings the local stack up (restarting it on its kept state), then runs
# the standard behaviour-test target with the stack's forgejo-ext settings
# (ENVIRONMENT, BEHAVIOUR_FORGEJO_URL, BEHAVIOUR_FORGEJO_TOKEN). GODOG_TAGS
# defaults to @forgejo, the scenarios the Forgejo drivers support.
forgejo-local-behaviour-test: forgejo-local-up
	set -a && . "$(abspath $(FORGEJO_LOCAL_STATE_DIR))/env" && set +a && \
	GODOG_TAGS="$${GODOG_TAGS:-@forgejo}" $(MAKE) behaviour-test
