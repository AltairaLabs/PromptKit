---
title: CI/CD diagrams
description: Mermaid diagrams of PromptKit's GitHub Actions workflows, job dependencies, required checks and release flow.
verified:
  commit: 1bf5ce0d2ad96fc951d14202df00a379d5f52065
  sources:
    - .github/workflows/ci.yml
    - .github/workflows/cla.yml
    - .github/workflows/dependabot-gate.yml
    - .github/workflows/deprecation-gate.yml
    - .github/workflows/docs.yml
    - .github/workflows/release.yml
    - .github/workflows/test-gates.yml
---
Diagrams of how the workflows in `.github/workflows/` relate. The [pipelines reference](/devops/ci-cd-pipelines/) has the details behind each node.

## Events and workflows

This diagram shows which event starts which workflow.

```mermaid
flowchart LR
    PR[Pull request to main]
    PUSH[Push to main]
    REL[Release published]
    CRON[Schedule]
    DISP[Manual dispatch]

    PR --> ci[ci.yml]
    PR --> gate[dependabot-gate.yml]
    PR --> tgates[test-gates.yml]
    PR --> cla[cla.yml]
    PR --> dep[deprecation-gate.yml]
    PR --> dchecks[docs-checks.yml]
    PR --> docs[docs.yml: build only]
    PR --> drift[reference-drift.yml]
    PR --> schemas[schemas.yml]
    PR --> mcp[mcp-conformance.yml]
    PR --> a2a[a2a-conformance.yml]
    PR --> a2am[a2a-spec-mirror.yml]
    PR --> canary[downstream-canary.yml]

    PUSH --> ci
    PUSH --> drift
    PUSH --> schemas
    PUSH --> mcp
    PUSH --> a2a
    PUSH --> a2am

    REL --> docsdeploy[docs.yml: build and deploy]

    CRON --> schemas
    CRON --> sync[promptpack-schema-sync.yml]
    CRON --> fresh[docs-freshness.yml]
    CRON --> a2am

    DISP --> release[release.yml]
    DISP --> docsdeploy
    DISP --> dchecks
    DISP --> fresh
    DISP --> schemas
    DISP --> sync
    DISP --> mcp
    DISP --> a2a
    DISP --> a2am
    DISP --> canary
```

`ci.yml`, `docs.yml`, `reference-drift.yml`, `schemas.yml`, `mcp-conformance.yml`, `a2a-conformance.yml`, `a2a-spec-mirror.yml` and `downstream-canary.yml` filter by changed paths. `release.yml` also calls `downstream-canary.yml`. `cla.yml` also reacts to issue comments, and `promptpack-schema-sync.yml` also reacts to a `promptpack-release` repository dispatch.

## CI job dependencies

This diagram shows how the jobs in `ci.yml` depend on each other. Only `sonarcloud` waits for other jobs.

```mermaid
flowchart TD
    test["test: Test & Coverage"]
    lint["lint: Lint (4 modules)"]
    sonar["sonarcloud: SonarCloud Analysis"]
    integ["integration-tests: SDK Integration Tests"]
    e2e["e2e-mock: SDK E2E Tests (mock)"]
    build["build: Build"]
    stage["stage-api: Stage API Compatibility"]
    perf["perf-regression: Performance Regression Check"]

    test --> sonar
    lint --> sonar
```

`integration-tests`, `e2e-mock`, `build`, `stage-api` and `perf-regression` have no dependencies. `stage-api` runs on pull requests only. `lint`, `sonarcloud` and `perf-regression` skip Dependabot pull requests.

## Coverage and lint data flow

This diagram shows how test coverage and lint results reach SonarCloud.

```mermaid
flowchart LR
    gotest["gotestsum -race per module"] --> profiles["per-module coverage profiles"]
    profiles --> merged["coverage.out, repo-relative paths"]
    merged --> artifact1[coverage-report artifact]
    golangci["golangci-lint per module"] --> artifact2[golangci-lint-module artifacts]
    artifact1 --> scan["sonarcloud job: SonarCloud scan"]
    artifact2 --> scan
    scan --> gate{Quality gate}
    gate --> check[SonarCloud Analysis status check]
```

## Required checks

This diagram shows which workflows report the three status checks that the `Protect Main` ruleset requires.

```mermaid
flowchart TD
    PR[Pull request to main] --> kind{Which files changed?}
    kind -->|Any file outside the ignored paths| ci["ci.yml: sonarcloud job"]
    kind -->|Only ignored paths| skipped["ci.yml skipped"]
    PR --> bot{Branch starts with dependabot/?}
    bot -->|Yes| gate["dependabot-gate.yml: SonarCloud Analysis succeeds"]
    bot -->|No| gateskip["dependabot-gate.yml: SonarCloud Analysis skipped"]
    PR --> cla["cla.yml: CLAAssistant"]
    PR --> dco[DCO status]
    ci --> merge[Ruleset satisfied]
    gate --> merge
    gateskip --> merge
    cla --> merge
    dco --> merge
```

A skipped job counts as passing for a required check, so a docs-only pull request merges with `SonarCloud Analysis` reported as skipped.

## Release flow

This diagram shows the job order in `release.yml` for `phase=full`.

```mermaid
flowchart TD
    validate["validate: version, previous go.mod, tests, dep skew, API compatibility"]
    canary["downstream-canary: promptarena main against this PromptKit"]
    libs["tag-dependencies: tag root, runtime, pkg"]
    tools["update-tools: tag server/a2a, sdk"]
    create["create-release: draft release, SBOM, attestation"]
    verify["verify-docs: publish release, wait for docs.yml"]
    docs["docs.yml: build and deploy"]
    notify["notify-downstream: wait for Go proxy, dispatch to adapters"]
    summary["summary"]

    validate --> libs
    canary --> libs
    canary --> summary
    libs --> tools
    libs --> create
    create --> verify
    verify -.->|release published| docs
    tools --> notify
    libs --> notify
    verify --> summary
    notify --> summary
    tools --> summary
```

`phase=libs-only` runs `validate`, `downstream-canary` and `tag-dependencies`. `phase=tools-only` runs `validate`, `downstream-canary` and `update-tools`; there `update-tools` waits for the canary directly. `summary` runs in every phase.

## Documentation deploy

This diagram shows what `docs.yml` does for each trigger.

```mermaid
flowchart LR
    trig{Trigger}
    trig -->|Pull request| build[build job]
    trig -->|Release published| build
    trig -->|Manual dispatch| build
    build --> mermaid[check:mermaid]
    mermaid --> site[make docs-build]
    site --> links[check-links and check-doc-urls]
    links --> upload[Upload Pages artifact]
    upload --> deploy{Pull request?}
    deploy -->|No| pages[deploy job: GitHub Pages]
    deploy -->|Yes| stop[No deploy]
```

## Related

- [CI/CD pipelines](/devops/ci-cd-pipelines/)
- [CI/CD quick reference](/devops/ci-cd-quickref/)
- [Branch protection](/devops/branch-protection/)
