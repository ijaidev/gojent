# AGENTS.md

Gojent is a public Apache-2.0 Go agent runtime (`just check`, `just doc-check`, `just --justfile site/justfile check`). Automated checks enforce module boundaries, stdlib-only root, no `testify`, no logging in `core`, `snake_case` public JSON, provider/store conformance suites, doc snippet compilation/test execution, and site/SEO/design-token invariants.

Read scoped rules before editing those areas: `core/AGENTS.md` for `core/`, `codjent/AGENTS.md` for `codjent/`, and `site/AGENTS.md` for `site/` (not needed for Go-only `docs/` edits).

## Judgment rules

- **Enforce in code, not prose:** Only add a rule to `AGENTS.md` if it cannot be enforced in types, tests, `scripts/archcheck`, `scripts/doccheck`, `.golangci.yml`, or `site/scripts/audit-dist.mjs`.
- **Keep the public surface small:** Add interfaces only where implementations vary; wrap existing seams instead of adding speculative hooks.
- **Deterministic offline tests:** Use `mockllm`, `httptest`, `t.TempDir`, and injected errors—never network calls, real API keys, or `time.Sleep` timing guesses.
- **Sync docs & changelogs:** Update matching `docs/` guides and the touched module's `CHANGELOG.md` (`Unreleased`) when public APIs or behavior change; keep `README.md` concise with the key-free `mockllm` quickstart.
- **Public repo hygiene:** Never expose secrets, internal paths, vendor SDK types, or real prompts in public JSON, errors, commits, or PRs; never hand-edit `go.work` or weaken checks/containment.
- **Ask first:** New module, third-party dependency, public interface, provider, or ambiguous scope expansion.

<!-- os:begin -->
## OpenShip

Only when explicitly running `/os-*` GitHub spec, ticket, or PR workflows, read `.openship/CONTRACT.md`.

<!-- os:version 0.11.0 -->
<!-- os:end -->
