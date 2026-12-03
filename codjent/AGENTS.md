# AGENTS.md

Root `AGENTS.md` applies. Codjent is a local ACP-first coding agent sample—not a supported product—with no auth, multi-tenant isolation, or deployment story.

## Commands

From `codjent/` (or `just --justfile codjent/justfile <recipe>` from root):
- Test / vet / lint: `just test` / `just vet` / `just lint`
- Run provider manager TUI / ACP stdio server: `just run` / `just acp`
- Regenerate embedded preset catalog: `just presets`

## Where a change goes

Dependency direction is strictly `cmd` → `acp`/`tui` → `app` → `provider`/`store` → `core` (`just arch-check`). `internal/acp` must stay stdlib-only. Concrete stores and provider catalogs may import `app` types and `app.Store`, never `tui`, `acp`, or `cmd`.

| Change | Home |
| --- | --- |
| Process startup, flags, signals | `cmd/codjent` |
| ACP v2 stdio framing and session translation | `internal/acp`; stdlib-only, calls `app` |
| Provider manager Bubble Tea TUI | `internal/tui`; Bubble Tea stack confined to `codjent` |
| Run lifecycle, approvals, thread state | `internal/app` |
| Provider catalog, presets, and live model discovery | `internal/provider`, `internal/provider/catalog`, `internal/provider/presets` |
| SQLite persistence | `internal/store/sqlite` |

## Security & invariants

- Keep workspace filesystem/command sandboxing, symlink-safe containment, timeouts, and output caps intact. `ask` is the default approval mode (`full` is explicit opt-in); never bypass approval in `ask`.
- Keep provider API keys write-only and out of JSON, logs, errors, and TUI views (`Config.Public`, `api_key_set` only). The existing Google env-key seed is a legacy compatibility exception, not a pattern for new providers; use `providers/internal/httpheader` and the generic catalog.
- Keep `codjent acp` startup offline (zero network calls); catalog refresh and live `/models` discovery run only on explicit TUI actions with bounded timeouts and size caps.
- Persist canonical `llm.Message` JSON with a format version (no app-only fields inside `llm.Message`); keep SQLite schema creation idempotent, fail clearly if an existing DB cannot migrate, and preserve historical thread rows when providers are disabled or deleted (warn in the TUI before deleting referenced providers).
- Test streaming, cancellation, approvals, persistence, presets, and TUI state transitions deterministically offline (`mockllm`, `httptest`, `t.TempDir`); update `codjent/README.md` and `docs/modules/codjent.md` when behavior or scope changes, keeping the sample framing honest.
