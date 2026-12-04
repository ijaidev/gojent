# codjent/AGENTS.md

- Codjent is a local ACP-first coding agent sample—not a supported multi-tenant product—with no auth or deployment story. Keep that framing honest in docs.
- Keep workspace filesystem/command sandboxing, symlink-safe containment, timeouts, and output caps intact. `ask` is the default approval mode (`full` is explicit opt-in); never bypass approval in `ask`.
- Keep provider API keys write-only (`Config.Public`, `api_key_set` only); never emit secrets in JSON, logs, errors, or TUI views.
- Keep `codjent acp` startup offline (zero network calls); live catalog/model discovery runs only on explicit TUI actions with bounded timeouts and size caps.
- Keep SQLite migrations idempotent, preserve historical thread rows when providers are disabled or deleted, and warn in the TUI before deleting referenced providers.
