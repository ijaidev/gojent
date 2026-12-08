---
title: Development & Releases
description: Set up a local Gojent workspace, run per-module and cross-repo checks, enforce architecture boundaries, and tag independent module releases.
section: guides
order: 2
---

Gojent is structured as a multi-module Go repository with a standard-library-only root module and independent child modules for providers, durable stores, MCP, telemetry, and `codjent`. Development relies on `just` recipes that delegate across every module and enforce formatting, tidiness, linting, dependency boundaries, and compiled documentation snippets.

## Local workspace setup

Go **1.25.5** or newer and `just` **1.58** or newer are required. `go.work` and `go.work.sum` are intentionally untracked; initialize your local workspace once after cloning:

```bash
just workspace
```

## Repository checks and module recipes

Run root recipes to check the entire workspace, or target a single module with `just --justfile <dir>/justfile <recipe>`:

```bash
just test            # unit tests with -race across all modules
just vet             # go vet across all modules
just build           # go build across all modules
just lint            # golangci-lint across all modules
just arch-check      # verify root stdlib-only and one-way module boundaries
just release-check   # validate module changelogs and pending release metadata
just doc-check       # compile all Go snippets in docs/ and README.md
just tidy            # go mod tidy across all modules
just check           # fmt-check, tidy-check, vet, build, lint, arch-check, release-check, test, scripts-test
```

Run a single module's test suite during focused work:

```bash
just --justfile providers/google/justfile test
just --justfile mcp/justfile test
```

The PostgreSQL conformance and integration suite is opt-in against a running PostgreSQL instance:

```bash
GOJENT_POSTGRES_DSN='postgres://postgres:postgres@localhost:5432/gojent_test?sslmode=disable' \
  just --justfile stores/postgres/justfile test-integration
```

For the documentation website under `site/`, run `just --justfile site/justfile install` and `just --justfile site/justfile check`.

## Versioning and submodule tags

The root module and every child module are versioned independently:

- Tag the root module as `vX.Y.Z`.
- Tag child modules with their directory prefix so `go get` resolves them cleanly:
  - `mcp/vX.Y.Z`
  - `telemetry/vX.Y.Z`
  - `providers/google/vX.Y.Z`, `providers/openai/vX.Y.Z`, `providers/anthropic/vX.Y.Z`
  - `stores/sqlite/vX.Y.Z`, `stores/postgres/vX.Y.Z`
  - `codjent/vX.Y.Z`

Optional modules declare a released root module version in their `go.mod`. Whenever the root core API changes, bump that `go.mod` requirement and tidy dependent modules before tagging them so downstream consumers do not resolve an older core. Gojent is currently in **beta (`v0.x`)**: until `v1.0.0`, minor versions may introduce breaking changes, called out explicitly in each module's `CHANGELOG.md`.

## Changelog and release automation

- Maintain user-facing release notes under `## [Unreleased]` in the touched module's `CHANGELOG.md` (`CHANGELOG.md` for root, `mcp/CHANGELOG.md`, `telemetry/CHANGELOG.md`, `providers/*/CHANGELOG.md`, `stores/*/CHANGELOG.md`, `codjent/CHANGELOG.md`).
- To cut a release, move `## [Unreleased]` entries under `## [x.y.z] - YYYY-MM-DD`, update the compare and tag links at the bottom of that changelog, and merge the PR. CI validates release metadata with `just release-check`, and once `CI` passes on `main`, `.github/workflows/release.yml` automatically creates the module tag and publishes the GitHub Release—see [`CONTRIBUTING.md`](https://github.com/ijaidev/gojent/blob/main/CONTRIBUTING.md) for the complete release checklist.
