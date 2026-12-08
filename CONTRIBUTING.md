# Contributing to Gojent

Gojent is a public Apache-2.0 project. The root module is a small, standard-library-only agent runtime; `providers/*`, `stores/*`, `mcp`, `telemetry`, `codjent`, and `examples/google` are independent modules. Read `AGENTS.md` before changing code; this file covers the contribution workflow.

## Development setup

- Go 1.25.5 or newer and `just` 1.58 or newer.
- Run `just workspace` once after cloning. `go.work` and `go.work.sum` are local files and are intentionally untracked.
- Each module owns its `go.mod`, `go.sum`, and `justfile`. Add a new module to the `modules` list in the root `justfile` and give it the standard `test`, `vet`, `build`, `lint`, `tidy`, and `tidy-check` recipes.
- The root `justfile` delegates to every module. Run one module's recipe with `just --justfile <dir>/justfile <recipe>`.

## Checks

- `just check` is the full local gate: formatting, tidy, vet, build, lint, architecture checks, changelog/release metadata checks (`just release-check`), race-enabled tests, and repository script tests. CI runs the same recipes.
- For a focused change, run the narrowest recipe that covers it, then the full gate before handoff.
- PostgreSQL integration and conformance tests are opt-in:

```sh
GOJENT_POSTGRES_DSN='postgres://postgres:postgres@localhost:5432/gojent_test?sslmode=disable' \
  just --justfile stores/postgres/justfile test-integration
```

- Unit tests must stay deterministic and offline. Use `mockllm`, `httptest`, and `t.TempDir`; never call a real provider or require an API key.

## Dependencies

- Keep the dependency direction one-way: child modules may import the root module, but the root never imports a child module, and unrelated child modules should not import each other.
- The root module is standard-library only. Do not add a third-party dependency to the root `go.mod`; put vendor-specific code in an adapter module.
- Treat a new dependency as a design decision: explain why the standard library is insufficient, prefer a reputable maintained package, and keep it in the narrowest module that needs it.
- Run `just tidy-check` after dependency changes. Do not hand-edit `go.sum`, and do not vendor dependencies unless the maintainer asks.

## Commits

- Use conventional commits: `type(scope): lowercase imperative summary`.
- Common scopes are `agent`, `llm`, `tool`, `session`, `tools`, `providers`, `stores`, `codjent`, `ci`, and `docs`.
- Keep each commit focused. Separate refactors, formatting sweeps, and dependency upgrades from behavior changes unless the change cannot work without them.

## Pull requests

- Keep each pull request to one feature or fix. Do not bundle unrelated provider or UI work.
- Start the description with `## What`: a plain-language paragraph for someone who has never seen the code. Then `## Why`: the problem and who it affected. Then `## Changes`: behavior and decisions a reviewer needs, not a file tour. Add `## Risk` only when there is one (security, migrations, limits, irreversible effects). End with `## Tested`: what was run and what was not, in words rather than pasted logs. Keep it under about 350 words unless the change is security- or migration-heavy.
- If a change adds user-facing copy, quote it in the description and explain why it is necessary and why removing it or revealing it only when relevant would not work.
- Never paste secrets, full logs, analytics, customer data, or machine-identifying details into commits, pull requests, issues, or reviews.
- Before opening a PR, review the diff for unrelated changes and generated files. After opening it, stay with it until CI and review feedback are terminal. Address failing checks and actionable feedback, push the fixes, and do not merge with red checks or unresolved findings. If a review finding is out of scope or wrong, remove the speculative code or explain the evidence instead of building around it.
- When reviewing a PR, judge it against `AGENTS.md` and this file. Recommend removing code that cannot work or does not belong rather than adding more code to support it. Flag changes the description does not mention, such as new dependencies, environment variables, test runners, or shared tooling edits.

## Releases

Go modules are released by pushing semver tags; there is no build artifact to upload for the library modules. GitHub Releases are human-readable notes and a convenient landing page.

### Versioning

- The root module uses `vX.Y.Z`; submodules use `<dir>/vX.Y.Z`, for example `providers/google/vX.Y.Z`, `mcp/vX.Y.Z`, or `telemetry/vX.Y.Z`.
- Optional modules require a released root version in their `go.mod`. When the core changes, bump and tidy that requirement before tagging the dependent module.
- Until v1, minor versions may contain breaking changes; call them out in the changelog.

### Cutting a core or submodule release (automated from `CHANGELOG.md`)

1. Start from a clean `main` with green CI: `git switch main && git pull`.
2. For a submodule release, confirm every `github.com/ijaidev/gojent` (or sibling module) version required in its `go.mod` is already released.
3. Move the module's `Unreleased` entries in `CHANGELOG.md` (or `<dir>/CHANGELOG.md`) under `## [x.y.z] - YYYY-MM-DD`, add migration notes for breaking changes, and update the `[Unreleased]` compare link and `[x.y.z]` tag link at the bottom of the file.
4. Run `just release-check` (or `just check`). `scripts/releaseplan` validates semver ordering, dates, non-empty notes, reference links, and submodule `go.mod` requirements, and prints the pending tag(s).
5. Open a PR (`chore(release): prepare vX.Y.Z changelog` or `chore(release): prepare <dir>/vX.Y.Z changelog`) and merge it into `main` once CI is green.
6. After `CI` succeeds on `main`, `.github/workflows/release.yml` automatically creates the tag (`vX.Y.Z` or `<dir>/vX.Y.Z`) at the verified `main` commit, publishes the GitHub Release populated from the matching `CHANGELOG.md` section (marking only non-prerelease root releases as `Latest`), and warms `proxy.golang.org`.
7. Verify the module resolves: `go list -m github.com/ijaidev/gojent@vX.Y.Z` (or `github.com/ijaidev/gojent/<dir>@vX.Y.Z`). The module proxy may take a minute to see a new tag.

Manual fallback: pushing a signed tag directly still triggers the tag-push job in `.github/workflows/release.yml` to create a draft GitHub Release if one does not already exist (`examples/google` is a runnable example module and is not released).

Do not tag or publish a release unless asked. Keep release notes user-facing: what changed, why it matters, and any migration step. Every released module (`CHANGELOG.md`, `codjent/CHANGELOG.md`, `mcp/CHANGELOG.md`, `telemetry/CHANGELOG.md`, `providers/*/CHANGELOG.md`, `stores/*/CHANGELOG.md`) drives its GitHub Release automatically from its own changelog.
