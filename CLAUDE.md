# PromptKit - Claude Code Project Instructions

## Git Workflow

- **Never push directly to main** — main has branch protection enabled.
- Always use feature branches: `feat/<description>` or `feature/<issue-number>-<description>`.
- Standard flow: branch → commit → push with `-u` → create PR via `gh pr create` → monitor CI → merge via `gh pr merge --squash`.
- When continuing a previous session, check `git status`, `git log --oneline -5`, and any existing plan files before taking action.
- **No Claude attribution, anywhere.** No `Co-Authored-By: Claude`, `Claude-Session:` or "Generated with Claude Code" lines in commits, PR titles or bodies. The CLA check reads commit authors and Claude has not signed the CLA; commits are authored by the person, with their sign-off. `.claude/settings.json` turns Claude Code's own attribution off.
- **All commits must be signed off (DCO).** Every commit needs a `Signed-off-by: Name <email>` trailer matching the author — always commit with `git commit -s`. The `commit-msg` hook rejects commits without it. To fix the last commit: `git commit --amend -s --no-edit`. When committing via `git commit -F -`, add `-s` as well.

## Git Hooks

Install hooks once after cloning: `./scripts/install-hooks.sh` (sources are tracked under `scripts/`; the installed copies in `.git/hooks/` are not).

**Pre-commit hook** (`scripts/pre-commit.sh` → `.git/hooks/pre-commit`) runs on every commit:
- Require the golangci-lint version CI pins in `ci.yml` (`scripts/check-lint-version.sh`, also run by `make lint`/`make lint-diff`) — versions disagree about findings, so another version's "0 issues" does not predict CI
- Lint changed files (`golangci-lint --new-from-rev=HEAD`)
- Build changed modules
- Run tests with coverage on changed packages (80% threshold on non-test files)
- Check new tests can actually fail (`scripts/check-weak-assertions.sh`, staged `_test.go` only) — mirrors CI's Weak Assertion Guard, but based on `HEAD` so it flags only what this commit adds
- Check generated API reference drift when staged source feeds it (runtime `types/providers/tools/...` or the `sdk` root / `sdk/agui` / `server/a2a` packages) — mirrors CI's Reference Drift check; fix with `make docs-reference` / `make docs-sdk-reference`

**Commit-msg hook** (`scripts/commit-msg.sh` → `.git/hooks/commit-msg`) enforces DCO:
- Rejects any commit lacking a `Signed-off-by:` trailer matching the author. Commit with `git commit -s`.

**NEVER use `--no-verify` or skip the hooks.** The pre-commit checks mirror what SonarCloud enforces in CI — if the hook fails, the PR will also fail. Fix all issues before committing, including pre-existing issues in files you've touched.

### Before committing
1. Run **`make verify`** — it runs `lint-diff` + `test-fast`, a subset of the pre-commit hook (which also builds, checks per-file coverage, weak assertions and reference drift); CI does not run it. Do not reach for `golangci-lint run ./...` or `go test ./... -count=1` at the repo root; there is no root module and both fail.
2. Fix ALL failures before attempting `git commit`
3. If the pre-commit hook reports lint or coverage failures on pre-existing code in files you changed, fix those too — SonarCloud will flag them

## Project Structure

Go workspace with multiple modules (see `go.work`):

| Path | Purpose |
|------|---------|
| `runtime/` | Core runtime: providers, pipeline, tools, types, a2a protocol, workflow engine |
| `sdk/` | Developer SDK: `Open()`, `OpenDuplex()`, `OpenWorkflow()`, capabilities, options |
| `pkg/` | Shared packages: config types and loading |
| `server/a2a/` | A2A protocol server module |
| `examples/` | Example projects and SDK usage |
| `docs/` | Starlight documentation site |

The **PromptArena** and **PackC** CLIs live in a separate repository,
`github.com/AltairaLabs/promptarena`, which also **generates and owns** the config-file
JSON schemas (from its `arena/arenaconfig` + this repo's `pkg/config` types). PromptKit
ships the Go SDK/runtime libraries and does not use those schemas — see [Schemas](#schemas).

## Build & Test Commands

**Use the Makefile. `make help` lists every target.** There is no root `go.mod` — `go.work`
lists the modules — so `go build ./...` and `go test ./...` from the repo root fail with
*"directory prefix . does not contain modules listed in go.work"*. The make targets
iterate the modules for you.

| Target | What it does |
|---|---|
| `make build` / `make test` | Build / test all four modules |
| `make test-race` / `make coverage` | Race detector; coverage report |
| `make verify` | `lint-diff` + `test-fast` — what pre-commit and CI run |
| `make lint` | `go vet` + `go fmt`. **Not golangci-lint** — that's `make lint-diff` |
| `make lint-diff` | golangci-lint on changed code only (`--new-from-rev=HEAD`) |
| `make check-mutation` | Mutation-test the lines changed since `origin/main` (see [Tests](#tests)) |
| `make modules-standalone-check` | Build each module with `GOWORK=off`, as a consumer resolves it — catches dep skew the workspace hides (#1920) |
| `make api-compat-check VERSION=vX.Y.Z` | Check the API changes fit the claimed version |
| `make mcp-conformance` / `make mcp-interop` | MCP client against the official conformance suite / against real SDK-built servers (need Node; interop also Python) |

For a single package, use `go -C <module>` rather than a root-relative path:

```bash
go -C runtime test ./evals/... -count=1
```

### Regenerating

| Target | Regenerates | Check target |
|---|---|---|
| `make packspec` | `runtime/packspec` pack types from the embedded schema | `make packspec-check` |
| `make promptpack-schema` | the embedded PromptPack schema from its release | `make promptpack-schema-check` |
| `make docs-reference` / `make docs-sdk-reference` | generated API reference pages | `…-check` variants |

### What the targets don't cover

- **Nested example modules have their own `go.mod`.** `make build` covers the four
  published modules; it does not compile `sdk/examples/*`, and neither does
  `go -C sdk build ./...`. CI catches breakage there, so check them before claiming green.

## Tests

PromptKit is a library: a behavior change that breaks a client is our bug, and our tests
have to catch it before a consumer's do. Test behavior, not code.

- **Assert what a caller observes, as an exact value**: the returned value, the rendered
  prompt, the provider request, the emitted events, the persisted state, or the error's
  type and message.
- **Write the test first (TDD).** For a bug fix, write the test that reproduces it and see
  it fail on the current code before changing the code. For a feature, write the behavior
  test against the public API first and see it fail (compile errors don't count: stub the
  API so the assertion is what fails). Then write the code that makes it pass. A test
  written after the code is still mutation-checked, but it is no substitute.
- **Use real collaborators at the seam.** Drive the public entry point (`sdk.Open`,
  `Registry.Load`, `PackCompiler.Compile`, ...) with real repositories and the real mock
  provider. Never mock either side of the contract the test is about.
- **Mutation-check every new test.** Break the code it protects (return the zero value,
  skip the side effect, invert the condition), watch the test go red, then restore it. Use
  file copies, never `git stash` (it is shared across worktrees).
- **Not acceptable:** a test that asserts only `NoError`/`NotNil`, re-asserts a field the
  test itself set, asserts a constant (`assert.True(t, true)`), or checks only how often a
  mock was called.

Two gates enforce this on PRs. The **Weak Assertion Guard** (`make check-weak-assertions`,
also in pre-commit) fails a new test whose assertions cannot fail. The **Mutation Gate**
(`make check-mutation`) mutates the conditions and arithmetic on the lines the PR changes,
reruns those packages' tests, and fails when fewer than 75% of the mutants are caught. It
lists each surviving mutant as `file:line:col`; write the test that kills it. The
`audit-test-seams` skill finds weak tests and untested seams in existing code.

In the SDK, a new option, conversation method or entry point also needs its place in the
**feature × entry-point matrix**: `TestMatrixCoverage` fails until it is classified. See
`sdk/CLAUDE.md` ("The feature × entry-point matrix").

## SDK Architecture

### Capability System
- `Capability` interface: `Name()`, `Init(CapabilityContext)`, `RegisterTools(*tools.Registry)`, `Close()`
- `WorkflowCapability` — auto-inferred from `pack.Workflow`
- `A2ACapability` — auto-inferred from `pack.Agents`, or created via `WithA2ATools()` bridge
- `inferCapabilities()` in `sdk/capability.go` auto-detects from pack structure
- Capabilities register tools during pipeline construction in `buildPipelineWithParams()` / `buildStreamPipelineWithParams()`

### Key SDK patterns
- `Conversation` struct in `sdk/conversation.go` is the central type
- `Open()` / `OpenDuplex()` in `sdk/sdk.go` are the entry points
- Options pattern via `sdk/options.go`
- A2A agent tools and pack-based agent tools are unified under `A2ACapability`
- `packToRuntimePack()` converts SDK internal pack types to runtime prompt.Pack

### Circular dependency: `runtime/a2a` cannot import `sdk`
Interfaces like `Conversation` and `StreamingConversation` are defined in `a2a`; `sdk` callers wrap their implementations.

## Schemas

A config-file schema belongs to the tool that publishes it. The config-file JSON schemas
(arena, scenario, provider, ...) are **generated, embedded and validated in the promptarena
repo**; Omnia maps the same Go types onto its CRDs. PromptKit's contract is its Go types.

- **PromptKit validates config against the Go types, never a JSON schema.** `pkg/config`'s
  loaders decode strictly (unknown keys are errors) and run Go checks (`ValidateRole`,
  `RuntimeConfigSpec.Validate`, `ApplyProviderTuning`). A new config field works in the
  release that adds it; promptarena regenerates its schema on its own schedule.
- **No schema copies are committed here.** `pkg/config`'s `Validate*`/`UseSchemaFS` API is
  deprecated and validates only against schemas the caller supplies; don't build on it.
- The docs site still **hosts** promptarena's schemas at
  `https://promptkit.altairalabs.ai/schemas/{v1alpha1,latest}/`: `make schemas-host` (run by
  `make docs-build`) fetches them into `docs/public` at build time.
- `PROMPTKIT_SCHEMA_SOURCE` still selects the **PromptPack** schema source
  (`runtime/prompt/schema`); `=local` is a development-only setting that must not appear in
  shipped docs or example READMEs.

### Generated artifacts — never hand-edit

Several things here are generated, each with a `make` target to regenerate and a `-check`
target CI runs. Editing the output instead of the source is reverted on the next
regeneration and fails that check.

| Artifact | Source of truth | Regenerate |
|---|---|---|
| `runtime/prompt/schema/promptpack.schema.json` | the PromptPack spec release — a **verbatim mirror**; runtime divergence belongs in `deliberateOmission`, never in the file | `make promptpack-schema` |
| `runtime/packspec/*.go` | the embedded schema above | `make packspec` |
| `runtime/composition/engine/testdata/conformance/` | the PromptPack spec's behavioral fixtures at the commit pinned in `scripts/fetch-conformance-fixtures.sh` — **verbatim mirrors**, `foreach` run by `TestSpecConformance`, and `durable-compositions`, `step-prompts` and `exit-gates` by the SDK's `TestDurableConformance`, `TestStepPromptConformance` and `TestExitGateConformance`; if one fails, fix the runtime | `make conformance-fixtures` (check: `make conformance-fixtures-check`) |
| `runtime/composition/team/teamtest/testdata/teams/` | the same spec's `teams` fixtures, from the same pin — **verbatim mirrors**, embedded in the kit that checks a `team.Board` (`teamtest.Run`) | as above |
| `runtime/mcp/testdata/spec/<rev>/schema.json` | the official MCP schemas for `mcp.ProtocolVersion` and `mcp.LegacyProtocolVersion` — **verbatim mirrors**; a field the client doesn't carry is a `specOmission` in `runtime/mcp/spec_parity_test.go` | `make mcp-schema` |
| the "Spec support" section of `docs/.../how-to/tools/integrate-mcp.md` | the pins in `runtime/mcp/spec_parity_test.go` | `make mcp-spec-docs` |
| `runtime/a2a/testdata/spec/1.0/a2a.proto`, `runtime/a2a/testdata/spec/0.3/a2a.json` | the A2A spec at the release tags pinned in `scripts/fetch-a2a-spec.sh` (1.0: `v1.0.1`, 0.3: `v0.3.0`) — **verbatim mirrors**; a field the wire types don't carry is a `specOmission` in `runtime/a2a/spec_parity_test.go` | `make a2a-spec` (check: `make a2a-spec-check`) |

A generated schema can be **stricter than the spec it came from** — `schema-gen` closes
every `$def` it emits, so where the spec says `additionalProperties: true` the generated
copy may say `false`. Before concluding a rejected field was deliberately removed, check
the spec:

```bash
jq '.properties.metadata.additionalProperties' runtime/prompt/schema/promptpack.schema.json
```

Spec open + generated closed is a generator bug (promptarena#134/#169), not spec alignment.

## Documentation

`docs/STYLE.md` governs every page under `docs/src/content/docs/` (voice, Diátaxis quadrants,
Mermaid-only diagrams, no issue links). The `docs-review` plugin's skill (`/docs-review:docs-review`,
with PromptKit's notes in `docs/REVIEW.md`) applies it and records what each page was verified
against; `make docs-voice` runs the mechanical subset (the plugin's `docs-kit` tool, via `uvx`). When a PR changes code a
page cites, update the page in the same PR (Docs Checks lists them in its job summary).

## Concurrent Agents and Worktrees

When running in a worktree or when concurrent agents may operate on the repo, **always use `git -C <path>` instead of `cd <path> && git ...`**. Compound `cd && git` commands require extra approval to prevent bare repository attacks, whereas `git -C` is safe and non-interactive.

```bash
# Good — works in worktrees and concurrent agents
git -C /Users/chaholl/repos/altairalabs/promptkit push
git -C /Users/chaholl/repos/altairalabs/promptkit log --oneline -5

# Bad — requires approval, breaks in some worktree contexts
cd /Users/chaholl/repos/altairalabs/promptkit && git push
```

## Go Code Standards

- **golangci-lint** config in `.golangci.yml` — line length 120, linters include errcheck, gocritic, gosec, govet, revive, staticcheck, unused
- **Test naming**: Always check for name collisions across `_test.go` files in the same package before naming types/functions
- **Formatting**: `gofmt` and `goimports` are enforced

## SonarCloud Quality Gate (CI)

SonarCloud runs on every PR and enforces quality on new code:
- Coverage >= 80% on new/changed lines
- Duplicated lines <= 3%
- Reliability, Security, Maintainability ratings: A

## Releases

**Never create releases manually** (no `gh release create`). Use the release pipeline:

```bash
# Trigger a full release (tags all library modules, creates a GitHub release)
gh workflow run release.yml -f version=v1.3.9 -f phase=full

# Re-run just the SDK/server module tagging (if runtime/pkg were already tagged)
gh workflow run release.yml -f version=v1.3.9 -f phase=tools-only

# Skip tests (use only if CI already passed on main)
gh workflow run release.yml -f version=v1.3.9 -f phase=full -f skip_tests=true
```

PromptKit ships Go library modules only — the PromptArena/PackC CLIs (and their
binaries, npm packages and Homebrew casks) release from the separate
`github.com/AltairaLabs/promptarena` repo. The release workflow
(`.github/workflows/release.yml`) handles:
1. **Validate** — semver format, version ordering, optional test suite, and a check that the **previous** release's published `go.mod` files are clean (the post-tag check can only see modules the Go proxy has picked up, and `sdk`/`server/a2a` routinely take longer than the retry budget). If it fails, the old tag cannot be repaired — re-run with `-f ignore_previous_release_check=true` when this release is the roll-forward fix.
   Alongside it, the **downstream canary** (`downstream-canary.yml`, `scripts/downstream-canary.sh`) builds and tests promptarena `main` against this PromptKit; nothing is tagged if it fails. When promptarena `main` is red for a reason the release does not need to wait on, re-run with `-f ignore_downstream_canary=true`: the canary still runs and reports a warning. The same canary runs, not required, on PRs that change Go code or `go.mod`.
2. **Tag libraries** — tags root `vX.Y.Z` and `runtime/` from main (runtime is a leaf — it must not depend on a sibling module, enforced by `scripts/check-runtime-is-leaf.sh`), then bumps `pkg`'s `require` on runtime to `vX.Y.Z` and drops its local `replace` on a `release/libs/` branch before tagging `pkg/` from it
3. **Update & tag SDK modules** — removes `replace` directives, tags `sdk/`, `server/a2a/`
4. **Create GitHub release** — `gh release create` (no binaries); publishing it triggers the docs/schema deployment
5. **Notify downstream** — dispatches `promptkit-release` to the deploy repos

Phases: `full` (all steps), `libs-only` (steps 1-2), `tools-only` (steps 1,3).
