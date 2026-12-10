# core/AGENTS.md

- Keep core contracts provider-neutral: carry vendor state in provider-data/replay fields and `llm.Info.Features`, never new core fields.
- Keep workflow engines, graph DSLs, vector DBs, and UI out of `core`.
- Extend via existing seams (`llm.Model`/`llm.Streamer`, `tool.Tool`, `session.Store`, `agent.Policy`/`Approver`/`Sink`/`Tracer`/`Compactor`) instead of adding core hooks.
- Preserve fail-closed semantics: unrecognized decisions deny, `Ask` without an approver denies, and unhonorable options return `llm.ErrUnsupported`.
