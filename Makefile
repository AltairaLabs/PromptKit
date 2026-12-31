.DEFAULT_GOAL := help
.PHONY: conformance-fixtures conformance-fixtures-check a2a-spec a2a-spec-check mcp-schema mcp-schema-check mcp-spec-docs mcp-conformance mcp-interop
.PHONY: help build test test-race lint clean coverage install test-e2e test-e2e-mock test-e2e-coverage test-e2e-ci schemas-host bench-audio-memory

# Route unknown targets to help
.DEFAULT:
	@$(MAKE) help

help: ## Show this help message
	@echo 'Usage: make [target]'
	@echo ''
	@echo 'Available targets:'
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "  %-20s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

install: ## Install dependencies
	@echo "Installing Go dependencies..."
#   NO `go work sync` here. It writes the WORKSPACE's unified MVS picks into
#   every module's go.mod without adding the matching go.sum entries, so the
#   modules stop building standalone immediately afterwards:
#
#     gojsonreference/reference.go:35:2: gojsonpointer@v0.0.0-20190905194746-...:
#       missing go.sum entry for go.mod file
#
#   The workspace selects a NEWER gojsonpointer than any module does alone,
#   because a benchmark module requires it. Syncing pushes that pick down and
#   leaves the go.sum behind. It broke the v1.9.0 release in CI, and it is why
#   `go work sync` is not a maintenance command to run casually.
	@go -C runtime mod download
	@go -C sdk mod download
	@go -C pkg mod download || echo "No pkg dependencies yet"
	@go -C server/a2a mod download

build: ## Build current components
	@echo "Building runtime..."
	@cd runtime && go build ./...
	@echo "Building server/a2a..."
	@cd server/a2a && go build ./...
	@echo "Building SDK..."
	@cd sdk && go build ./...
	@echo "Building pkg..."
	@cd pkg && go build ./... || echo "No packages yet"

test: ## Run all tests
	@echo "Testing runtime..."
	@cd runtime && go test -v ./...
	@echo "Testing server/a2a..."
	@cd server/a2a && go test -v ./...
	@echo "Testing SDK..."
	@cd sdk && go test -v ./...
	@echo "Testing pkg..."
	@cd pkg && go test -v ./... || echo "No pkg tests yet"

bench-audio-memory: ## Report audio-path memory: retention per session + allocation churn per chunk
	@echo "Audio path memory benchmarks (no -race: it perturbs allocation)"
	@echo ""
	@echo "== Retention: heap held per session length =="
	@cd runtime && go test ./pipeline/stage/internal/voice/ -run '^$$' -bench BenchmarkAudioTurnStageRetention -benchtime 1x
	@echo ""
	@echo "== Churn: cost per audio chunk =="
	@cd runtime && go test ./audio/ -run '^$$' -bench 'BenchmarkSilenceDetectorProcessAudio|BenchmarkResamplePCM16' -benchtime 2000x

# =============================================================================
# SDK E2E Tests
# =============================================================================

test-e2e: ## Run SDK e2e tests with available providers
	@echo "🧪 Running SDK E2E Tests..."
	@./scripts/run-e2e-tests.sh --verbose

test-e2e-mock: ## Run SDK e2e tests with mock provider only (no API keys needed)
	@echo "🧪 Running SDK E2E Tests (mock only)..."
	@./scripts/run-e2e-tests.sh --mock-only --verbose

test-e2e-coverage: ## Run SDK e2e tests with coverage and HTML report
	@echo "🧪 Running SDK E2E Tests with coverage..."
	@./scripts/run-e2e-tests.sh --coverage --html --verbose
	@echo ""
	@echo "📊 Coverage report: sdk/e2e-results/coverage.html"

test-e2e-ci: ## Run SDK e2e tests for CI (JSON + JUnit output)
	@echo "🧪 Running SDK E2E Tests (CI mode)..."
	@./scripts/run-e2e-tests.sh --coverage --json --junit
	@echo ""
	@echo "📋 Results: sdk/e2e-results/"

test-e2e-suite: ## Run specific e2e test suite (usage: make test-e2e-suite SUITE=text)
	@if [ -z "$(SUITE)" ]; then \
		echo "Usage: make test-e2e-suite SUITE=<suite>"; \
		echo "Available suites: text, vision, tools, events"; \
		exit 1; \
	fi
	@echo "🧪 Running SDK E2E Tests - Suite: $(SUITE)..."
	@./scripts/run-e2e-tests.sh --suite=$(SUITE) --verbose

test-e2e-provider: ## Run e2e tests for specific provider (usage: make test-e2e-provider PROVIDER=openai)
	@if [ -z "$(PROVIDER)" ]; then \
		echo "Usage: make test-e2e-provider PROVIDER=<provider>"; \
		echo "Available providers: openai, anthropic, gemini, mock"; \
		exit 1; \
	fi
	@echo "🧪 Running SDK E2E Tests - Provider: $(PROVIDER)..."
	@./scripts/run-e2e-tests.sh --providers=$(PROVIDER) --verbose

# =============================================================================
# Other Tests
# =============================================================================

test-race: ## Run tests with race detector
	@echo "Testing runtime with race detector..."
	@cd runtime && go test -race -v ./... 2>&1 | tee race-test.log; \
	if grep -q "^FAIL" race-test.log; then \
		echo "Runtime tests failed"; \
		rm race-test.log; \
		exit 1; \
	fi
	@echo "Testing SDK with race detector..."
	@cd sdk && go test -race -v ./... 2>&1 | tee -a race-test.log; \
	if grep -q "^FAIL" race-test.log; then \
		echo "SDK tests failed"; \
		rm race-test.log; \
		exit 1; \
	fi
	@echo "Testing pkg with race detector..."
	@cd pkg && go test -race -v ./... 2>&1 | tee -a race-test.log || echo "Pkg race test completed"; \
	if grep -q "^FAIL" race-test.log; then \
		echo "Pkg tests failed"; \
		rm race-test.log; \
		exit 1; \
	fi
	@echo "Testing server/a2a with race detector..."
	@cd server/a2a && go test -race -v ./... 2>&1 | tee -a race-test.log || echo "server/a2a race test completed"; \
	if grep -q "^FAIL" race-test.log; then \
		echo "server/a2a tests failed"; \
		rm race-test.log; \
		exit 1; \
	else \
		echo "All tests passed (race detector completed)"; \
		rm race-test.log; \
		exit 0; \
	fi

coverage: ## Generate test coverage report
	@echo "Generating coverage for runtime..."
	@cd runtime && go test -coverprofile=runtime-coverage.out ./...
	@cd runtime && go tool cover -func=runtime-coverage.out | grep "^total:" || echo "No runtime coverage data"
	@echo "Generating coverage for SDK..."
	@cd sdk && go test -coverpkg=github.com/AltairaLabs/PromptKit/sdk/v2 -coverprofile=sdk-coverage.out ./...
	@cd sdk && go tool cover -func=sdk-coverage.out | grep "^total:" || echo "No SDK coverage data"
	@echo "Generating coverage for pkg..."
	@cd pkg && go test -coverprofile=pkg-coverage.out ./... || echo "No pkg test coverage"
	@cd pkg && go tool cover -func=pkg-coverage.out | grep "^total:" 2>/dev/null || echo "No pkg coverage data"
	@echo "Generating coverage for server/a2a..."
	@cd server/a2a && go test -coverprofile=server-a2a-coverage.out ./... || echo "No server/a2a test coverage"
	@cd server/a2a && go tool cover -func=server-a2a-coverage.out | grep "^total:" 2>/dev/null || echo "No server/a2a coverage data"
	@echo "Copying coverage files to root for SonarCloud..."
	@cp runtime/runtime-coverage.out runtime-coverage.out 2>/dev/null || true
	@cp sdk/sdk-coverage.out sdk-coverage.out 2>/dev/null || true
	@cp pkg/pkg-coverage.out pkg-coverage.out 2>/dev/null || true
	@cp server/a2a/server-a2a-coverage.out server-a2a-coverage.out 2>/dev/null || true
	@echo "Merging coverage files..."
	@echo "mode: set" > coverage.out
	@grep -h -v "^mode:" runtime/runtime-coverage.out sdk/sdk-coverage.out pkg/pkg-coverage.out server/a2a/server-a2a-coverage.out >> coverage.out 2>/dev/null || true
	@echo "Coverage report generated: coverage.out"

lint: ## Run linters
	@echo "Linting runtime..."
	@cd runtime && go vet ./...
	@cd runtime && go fmt ./...
	@echo "Linting SDK..."
	@cd sdk && go vet ./...
	@cd sdk && go fmt ./...
	@echo "Linting pkg..."
	@cd pkg && go vet ./...
	@cd pkg && go fmt ./...
	@echo "Linting server/a2a..."
	@cd server/a2a && go vet ./...
	@cd server/a2a && go fmt ./...
	@echo "Running golangci-lint..."
	@./scripts/check-lint-version.sh
	@cd runtime && golangci-lint run ./...
	@cd sdk && golangci-lint run ./...
	@cd pkg && golangci-lint run ./...
	@cd server/a2a && golangci-lint run ./...
	@echo "Running gosec security scanner..."
	@$(MAKE) security-scan
	@echo "Checking message content patterns..."
	@./scripts/lint-message-patterns.sh

lint-diff: ## Run linters on changed code only (fast, for pre-commit)
	@./scripts/check-lint-version.sh
	@echo "🔍 Linting changed code only..."
	@MODULES="runtime sdk pkg server/a2a"; \
	CHANGED=0; \
	FAILED=""; \
	for module in $$MODULES; do \
		if git diff --name-only HEAD | grep -q "^$$module/.*\.go$$"; then \
			echo "Linting $$module (has changes)..."; \
			if ! (cd $$module && golangci-lint run --new-from-rev=HEAD --timeout=3m ./...); then \
				FAILED="$$FAILED $$module"; \
			fi; \
			CHANGED=1; \
		fi; \
	done; \
	if [ -n "$$FAILED" ]; then \
		echo "✗ Lint FAILED in:$$FAILED"; \
		exit 1; \
	fi; \
	if [ $$CHANGED -eq 0 ]; then \
		echo "✓ No Go file changes detected"; \
	else \
		echo "✓ Lint check complete"; \
		echo "🔒 Running security scan on changed code..."; \
		$(MAKE) security-scan-diff; \
	fi

security-scan: ## Run gosec security scanner on all code
	@if command -v gosec >/dev/null 2>&1; then \
		echo "🔒 Running security scan..."; \
		gosec -quiet -fmt=text ./runtime/... ./sdk/... ./pkg/... ./server/...; \
	else \
		echo "⚠️  gosec not installed. Install with: brew install gosec"; \
		echo "   Or visit: https://github.com/securego/gosec"; \
	fi

security-scan-diff: ## Run gosec on changed code only (for pre-commit)
	@if command -v gosec >/dev/null 2>&1; then \
		MODULES="runtime sdk pkg server/a2a"; \
		for module in $$MODULES; do \
			if git diff --name-only HEAD | grep -q "^$$module/.*\.go$$"; then \
				echo "Security scan: $$module"; \
				gosec -quiet -fmt=text ./$$module/... 2>&1 | grep -v "Golang errors" || true; \
			fi; \
		done; \
	else \
		echo "⚠️  gosec not installed (optional for pre-commit)"; \
	fi

test-fast: ## Run tests for changed packages only (fast, for pre-commit)
	@echo "🧪 Testing changed packages..."
	@MODULES="runtime sdk pkg server/a2a"; \
	CHANGED=0; \
	FAILED=""; \
	for module in $$MODULES; do \
		if git diff --name-only HEAD | grep -q "^$$module/.*\.go$$"; then \
			echo "Testing $$module..."; \
			if ! (cd $$module && go test ./...); then \
				FAILED="$$FAILED $$module"; \
			fi; \
			CHANGED=1; \
		fi; \
	done; \
	if [ -n "$$FAILED" ]; then \
		echo "✗ Tests FAILED in:$$FAILED"; \
		exit 1; \
	fi; \
	if [ $$CHANGED -eq 0 ]; then \
		echo "✓ No test modules to run"; \
	else \
		echo "✓ Tests passed"; \
	fi

verify: lint-diff test-fast ## Run all verification checks (lint-diff + test-fast; the pre-commit hook also builds, checks coverage and reference drift)
	@echo "✓ All verification checks passed!"

promptpack-schema: ## Refresh the embedded PromptPack schema from the published release
	@./scripts/fetch-promptpack-schema.sh

module-dep-skew-check: ## Check the published modules agree on shared dependency versions (for CI)
	@./scripts/check-module-dep-skew.sh

modules-standalone-check: ## Build every module with GOWORK=off, as a consumer gets it
	@./scripts/check-modules-without-workspace.sh

api-compat-check: ## Check the API changes fit a claimed version (usage: make api-compat-check VERSION=v1.8.1)
	@./scripts/check-api-compatibility.sh "$(VERSION)"

stage-api-check: ## Check pipeline/stage's API against a base, as CI does on PRs (usage: make stage-api-check [BASE=origin/main])
	@./scripts/check-stage-api.sh "$(or $(BASE),origin/main)"

stage-aliases: ## Regenerate stage's re-exports of a stage/internal package (usage: make stage-aliases PKG=core [BASE=origin/main])
	@./scripts/gen-stage-aliases.sh "$(PKG)" "$(or $(BASE),origin/main)"

stage-aliases-check: ## Fail if a generated stage/*_aliases.go was edited by hand; test the generator
	@cd tools/stage-aliases-gen && GOWORK=off go test ./...
	@./scripts/check-stage-aliases.sh

spec-version-check: ## Check the README's spec badge matches the embedded schema (for CI)
	@./scripts/check-spec-version.sh

# MCP conformance. The client is dual-era: mcp.ProtocolVersion (stateless)
# and mcp.LegacyProtocolVersion (the newest handshake revision) are the
# claims. The mirrored schemas, the parity test
# (runtime/mcp/spec_parity_test.go), the generated "Spec support" section of
# the MCP how-to and the official suite all follow them.
MCP_CONFORMANCE_VERSION ?= 0.2.0-alpha.11
MCP_PROTOCOL_VERSION = $(shell sed -nE 's/^const ProtocolVersion = "([0-9-]+)"$$/\1/p' runtime/mcp/types.go)
MCP_LEGACY_PROTOCOL_VERSION = $(shell sed -nE 's/^const LegacyProtocolVersion = "([0-9-]+)"$$/\1/p' runtime/mcp/types.go)

mcp-schema: ## Refresh the mirrored MCP schemas for the claimed revisions
	@./scripts/fetch-mcp-schema.sh

mcp-schema-check: ## Check the mirrored MCP schemas ARE the published ones (for CI)
	@tmp=$$(mktemp -d); \
	./scripts/fetch-mcp-schema.sh "$$tmp" >/dev/null; \
	if diff -r "$$tmp" runtime/mcp/testdata/spec >/dev/null 2>&1; then \
		echo "✓ Mirrored MCP $(MCP_PROTOCOL_VERSION) and $(MCP_LEGACY_PROTOCOL_VERSION) schemas are the published ones"; \
		rm -rf "$$tmp"; \
	else \
		echo "::error::runtime/mcp/testdata/spec is not the published MCP schemas for the claimed revisions."; \
		echo "::error::They are verbatim mirrors and must never be hand-edited. Run 'make mcp-schema';"; \
		echo "::error::if that breaks TestMCPSpecParity, change the Go type or record a specOmission."; \
		diff -r "$$tmp" runtime/mcp/testdata/spec | head -40 || true; \
		rm -rf "$$tmp"; exit 1; \
	fi

mcp-spec-docs: ## Regenerate the MCP how-to's "Spec support" section from the parity pins
	@UPDATE_SPEC_DOCS=1 go -C runtime test ./mcp/ -run TestMCPSpecSupportDocIsCurrent -count=1 >/dev/null
	@echo "✓ docs/src/content/docs/runtime/how-to/tools/integrate-mcp.md"

mcp-conformance: ## Run the official MCP conformance suite against the client, for both claimed revisions (needs Node)
	@bin=$$(mktemp -d)/mcp-conformance-client; \
	go -C tools/mcp-conformance-client build -o "$$bin" . && \
	for rev in $(MCP_PROTOCOL_VERSION) $(MCP_LEGACY_PROTOCOL_VERSION); do \
		echo "== MCP $$rev requirements"; \
		npx -y @modelcontextprotocol/conformance@$(MCP_CONFORMANCE_VERSION) client \
			--command "$$bin" --requirements $$rev \
			--expected-failures tools/mcp-conformance-client/conformance-baseline.yml || exit 1; \
	done

mcp-interop: ## Run the MCP client against real SDK-built servers over every transport (needs Python 3, Node)
	@./tools/mcp-interop/run.sh

# A2A conformance. runtime/a2a speaks 1.0 and 0.3; scripts/fetch-a2a-spec.sh
# pins the a2aproject/A2A release each mirror is taken from, and
# runtime/a2a/spec_parity_test.go grades the wire types against the mirrors.
a2a-spec: ## Refresh the mirrored A2A 1.0 a2a.proto and 0.3 a2a.json from their pinned releases
	@./scripts/fetch-a2a-spec.sh

a2a-spec-check: ## Check the mirrored A2A spec documents ARE the published ones (for CI)
	@tmp=$$(mktemp -d); \
	if ! ./scripts/fetch-a2a-spec.sh "$$tmp" >/dev/null; then \
		echo "::error::Could not fetch the published A2A spec (network or upstream error); the mirrors were not compared."; \
		rm -rf "$$tmp"; exit 1; \
	fi; \
	if diff -r "$$tmp" runtime/a2a/testdata/spec >/dev/null 2>&1; then \
		echo "✓ Mirrored A2A 1.0 and 0.3 spec documents are the published ones"; \
		rm -rf "$$tmp"; \
	else \
		echo "::error::runtime/a2a/testdata/spec is not the published A2A spec at the pinned releases."; \
		echo "::error::They are verbatim mirrors and must never be hand-edited. Run 'make a2a-spec';"; \
		echo "::error::if that breaks TestA2ASpecParity, change the Go type or record a specOmission."; \
		diff -r "$$tmp" runtime/a2a/testdata/spec | head -40 || true; \
		rm -rf "$$tmp"; exit 1; \
	fi

promptpack-schema-check: ## Check the embedded PromptPack schema IS the published release (for CI)
	@echo "Checking embedded PromptPack schema matches the published release..."
	@tmp=$$(mktemp); \
	./scripts/fetch-promptpack-schema.sh "$$tmp" >/dev/null; \
	if diff -q "$$tmp" runtime/prompt/schema/promptpack.schema.json >/dev/null 2>&1; then \
		echo "✓ Embedded PromptPack schema is the published release"; rm -f "$$tmp"; \
	else \
		echo "::error::runtime/prompt/schema/promptpack.schema.json is not the published PromptPack release."; \
		echo "::error::The embedded copy is a verbatim mirror and must never be hand-edited."; \
		echo "::error::Run 'make promptpack-schema' and commit. If that breaks a spec-parity test,"; \
		echo "::error::change the Go type or record a deliberateOmission — never the schema."; \
		diff "$$tmp" runtime/prompt/schema/promptpack.schema.json | head -40 || true; \
		rm -f "$$tmp"; exit 1; \
	fi

conformance-fixtures: ## Refresh the mirrored PromptPack conformance fixtures from their pinned spec commit
	@./scripts/fetch-conformance-fixtures.sh

conformance-fixtures-check: ## Check the mirrored conformance fixtures ARE the spec's (for CI)
	@tmp=$$(mktemp -d); \
	if ! ./scripts/fetch-conformance-fixtures.sh "$$tmp/engine" "$$tmp/teams" >/dev/null; then \
		echo "::error::Could not fetch the spec's conformance fixtures; the mirror was not compared."; \
		rm -rf "$$tmp"; exit 1; \
	fi; \
	if diff -r "$$tmp/engine" runtime/composition/engine/testdata/conformance && \
		diff -r "$$tmp/teams" runtime/composition/team/teamtest/testdata/teams; then \
		echo "✓ Mirrored conformance fixtures are the spec's"; rm -rf "$$tmp"; \
	else \
		echo "::error::A mirror of the spec's fixtures is not the spec's copy, and must never be hand-edited."; \
		echo "::error::Run 'make conformance-fixtures'; if that breaks TestSpecConformance or TestDurableConformance, fix the runtime."; \
		rm -rf "$$tmp"; exit 1; \
	fi

packspec: ## Regenerate runtime/packspec from the embedded PromptPack schema
	@go -C tools/packspec-gen run . \
		-schema ../../runtime/prompt/schema/promptpack.schema.json \
		-out ../../runtime/packspec/types.go

packspec-check: ## Check the generated pack types are current (for CI)
	@go -C tools/packspec-gen run . \
		-schema ../../runtime/prompt/schema/promptpack.schema.json \
		-out ../../runtime/packspec/types.go -check

schemas-host: ## Fetch promptarena's config schemas into docs/public, which hosts them (+ latest refs)
	@./scripts/fetch-schemas.sh docs/public/schemas/v1alpha1
	@./scripts/gen-schema-latest-refs.sh docs/public/schemas/v1alpha1 docs/public/schemas/latest
	@echo "✓ Schemas hosted at https://promptkit.altairalabs.ai/schemas/{v1alpha1,latest}/"

clean: ## Clean build artifacts
	@rm -rf bin/
	@rm -f runtime/coverage.out
	@rm -f sdk/coverage.out
	@rm -f coverage.out
	@rm -f *-coverage.out
	@rm -rf sdk/e2e-results/
	@echo "Cleaned build artifacts"

# Documentation targets (Astro-based)
docs-install: ## Install documentation dependencies
	@echo "📦 Installing documentation dependencies..."
	@command -v gomarkdoc >/dev/null 2>&1 || { \
		echo "Installing gomarkdoc..."; \
		go install github.com/princjef/gomarkdoc/cmd/gomarkdoc@v1.1.0; \
	}
	@echo "Installing Astro dependencies..."
	@cd docs && npm ci
	@echo "✅ Documentation dependencies installed"

docs-api: ## Generate API documentation from Go code
	@echo "🔧 Generating API documentation..."
	@mkdir -p docs/src/content/docs/api
	@echo "Generating SDK API docs..."
	@cd sdk && gomarkdoc --output ../docs/src/content/docs/api/sdk-temp.md .
	@echo "---" > docs/src/content/docs/api/sdk.md
	@echo "title: SDK API Reference" >> docs/src/content/docs/api/sdk.md
	@echo "description: Complete API reference for the PromptKit Go SDK" >> docs/src/content/docs/api/sdk.md
	@echo "sidebar:" >> docs/src/content/docs/api/sdk.md
	@echo "  order: 1" >> docs/src/content/docs/api/sdk.md
	@echo "---" >> docs/src/content/docs/api/sdk.md
	@cat docs/src/content/docs/api/sdk-temp.md >> docs/src/content/docs/api/sdk.md
	@rm docs/src/content/docs/api/sdk-temp.md
	@echo "Generating Runtime API docs..."
	@cd runtime && gomarkdoc --output ../docs/src/content/docs/api/runtime-temp.md ./...
	@echo "---" > docs/src/content/docs/api/runtime.md
	@echo "title: Runtime API Reference" >> docs/src/content/docs/api/runtime.md
	@echo "description: Complete API reference for the PromptKit Runtime" >> docs/src/content/docs/api/runtime.md
	@echo "sidebar:" >> docs/src/content/docs/api/runtime.md
	@echo "  order: 2" >> docs/src/content/docs/api/runtime.md
	@echo "---" >> docs/src/content/docs/api/runtime.md
	@cat docs/src/content/docs/api/runtime-temp.md >> docs/src/content/docs/api/runtime.md
	@rm docs/src/content/docs/api/runtime-temp.md
	@$(MAKE) docs-reference
	@$(MAKE) docs-sdk-reference
	@echo "✅ API documentation generated"

docs-reference: ## Generate per-package runtime reference pages from Go source
	@echo "📖 Generating runtime reference..."
	@chmod +x docs/scripts/gen-reference.sh
	@docs/scripts/gen-reference.sh
	@echo "✅ Runtime reference generated"

docs-reference-check: ## Fail if committed runtime reference pages drift from source
	@chmod +x docs/scripts/check-reference.sh
	@docs/scripts/check-reference.sh

docs-sdk-reference: ## Generate the SDK-owned reference pages from Go source
	@echo "📖 Generating SDK reference..."
	@chmod +x docs/scripts/gen-sdk-reference.sh
	@docs/scripts/gen-sdk-reference.sh
	@echo "✅ SDK reference generated"

docs-sdk-reference-check: ## Fail if committed SDK-owned reference pages drift from source
	@chmod +x docs/scripts/check-sdk-reference.sh
	@docs/scripts/check-sdk-reference.sh

docs-validate: ## Validate and auto-fix documentation formatting
	@echo "🔍 Validating and fixing documentation..."
	@find docs/src/content/docs -name "*.md" -type f | while read file; do \
		echo "Checking $$file..."; \
		if command -v markdownlint >/dev/null 2>&1; then \
			markdownlint --fix "$$file" 2>/dev/null || true; \
		fi; \
	done
	@echo "✅ Documentation validation complete (auto-fixed)"

docs-check-links: docs-build ## Check for broken links in built documentation
	@echo "🔗 Checking for broken links..."
	@cd docs && npm run check-links
	@echo "✅ Link check complete"

docs-serve: ## Serve documentation locally for development
	@echo "🌐 Starting Astro development server..."
	@cd docs && npm run dev
docs-build: ## Build complete documentation site
	@echo "🏗️ Building documentation site..."
	@$(MAKE) docs-api
	@$(MAKE) schemas-host
	@echo "📝 Preparing example documentation..."
	@./scripts/prepare-examples-docs.sh
	@echo "🔨 Building Astro site..."
	@cd docs && npm run build
	@echo "✅ Documentation site built in docs/dist/"

docs-preview: ## Preview built documentation
	@echo "👀 Previewing documentation..."
	@cd docs && npm run preview

docs-clean: ## Clean generated documentation
	@echo "🧹 Cleaning generated documentation..."
	@rm -rf docs/dist/
	@rm -rf docs/.astro/
	@rm -rf docs/src/content/docs/api/
	@rm -rf docs/src/content/docs/sdk/examples/
	@echo "✅ Generated documentation cleaned"

docs: docs-build ## Generate all documentation (alias for docs-build)

# The docs checks are the docs-kit tool from the docs-review plugin
# (AltairaLabs/skills), configured by docs-kit.toml and run with uvx. Bump this
# pin, the one in both docs workflows and the ref in .claude/settings.json together.
DOCS_KIT ?= git+https://github.com/AltairaLabs/skills@docs-review/v1.0.1\#subdirectory=plugins/docs-review/tool

docs-voice: ## Check docs prose against docs/STYLE.md (fails only in enforced dirs)
	@uvx -q --from "$(DOCS_KIT)" docs-voice

docs-stale: ## List docs pages whose verified sources changed (warn-only)
	@uvx -q --from "$(DOCS_KIT)" docs-stale

docs-coverage: ## List public-surface files no docs page cites (warn-only)
	@uvx -q --with pyyaml --from "$(DOCS_KIT)" docs-coverage

docs-sources-check: ## Fail if a docs page's verified sources or provenance cite a file that does not exist
	@./scripts/test-check-docs-sources.sh
	@./scripts/check-docs-sources.sh

# Code Quality targets
sonar-install: ## Install SonarScanner locally
	@echo "📊 Installing SonarScanner..."
	@if command -v brew >/dev/null 2>&1; then \
		brew install sonar-scanner; \
	elif command -v npm >/dev/null 2>&1; then \
		npm install -g sonarqube-scanner; \
	else \
		echo "Please install SonarScanner manually: https://docs.sonarqube.org/latest/analysis/scan/sonarscanner/"; \
	fi

sonar-deps: ## Install dependencies for SonarQube analysis (jq for parsing results)
	@echo "📦 Checking SonarQube dependencies..."
	@if ! command -v jq >/dev/null 2>&1; then \
		echo "Installing jq for parsing SonarQube results..."; \
		if command -v brew >/dev/null 2>&1; then \
			brew install jq; \
		elif command -v apt-get >/dev/null 2>&1; then \
			sudo apt-get install -y jq; \
		elif command -v yum >/dev/null 2>&1; then \
			sudo yum install -y jq; \
		else \
			echo "⚠️  Could not install jq automatically. Please install it manually:"; \
			echo "  macOS: brew install jq"; \
			echo "  Linux: sudo apt-get install jq  OR  sudo yum install jq"; \
			exit 1; \
		fi; \
	else \
		echo "✅ jq is already installed"; \
	fi

sonar-scan: sonar-deps ## Run SonarScanner locally (requires SONAR_TOKEN env var for CLI authentication)
	@echo "📊 Running SonarScanner analysis..."
	@if [ -z "$(SONAR_TOKEN)" ]; then \
		echo "❌ SONAR_TOKEN environment variable is required for local CLI scanning"; \
		echo "💡 Get your token from: https://sonarcloud.io/account/security/"; \
		echo "ℹ️  Note: CI/CD via GitHub Actions doesn't need a token for public repos"; \
		exit 1; \
	fi
	@BRANCH=$$(git rev-parse --abbrev-ref HEAD); \
	echo "📍 Current branch: $$BRANCH"; \
	sonar-scanner \
		-Dsonar.projectKey=AltairaLabs_PromptKit \
		-Dsonar.organization=altairalabs \
		-Dsonar.sources=. \
		-Dsonar.host.url=https://sonarcloud.io \
		-Dsonar.token=$(SONAR_TOKEN) \
		-Dsonar.go.coverage.reportPaths=coverage.out \
		-Dsonar.exclusions="**/*_test.go,**/vendor/**,**/bin/**,**/docs/**" \
		-Dsonar.scanner.dumpToFile=sonar-report.json
	@echo ""
	@echo "📋 Fetching issues from SonarCloud (main branch)..."
	@sleep 5
	@curl -s -u $(SONAR_TOKEN): \
		"https://sonarcloud.io/api/issues/search?componentKeys=AltairaLabs_PromptKit&resolved=false&severities=CRITICAL,MAJOR" \
		| jq -r '.issues[] | "\(.component):\(.line // 1):1: [\(.severity)] \(.message) (\(.rule))"' \
		> sonar-issues.txt 2>/dev/null || echo "⚠️  Could not fetch issues"
	@if [ -f sonar-issues.txt ] && [ -s sonar-issues.txt ]; then \
		echo ""; \
		echo "🔍 SonarQube Issues (CRITICAL & MAJOR):"; \
		echo ""; \
		cat sonar-issues.txt; \
		echo ""; \
		echo "💡 Issues saved to sonar-issues.txt (compatible with VS Code Problems panel)"; \
	else \
		echo "✅ No critical or major issues found!"; \
	fi

sonar-quick: coverage sonar-scan ## Generate coverage and run Sonar analysis in one command

check-weak-assertions: ## Fail on new tests whose assertions cannot fail
	@./scripts/check-weak-assertions.sh

MUTATION_BASE ?= origin/main
check-mutation: ## Mutation-test lines changed since MUTATION_BASE (default origin/main); fails under 75% caught
	@./scripts/check-mutation-diff.sh $(MUTATION_BASE)
.PHONY: check-weak-assertions check-mutation
