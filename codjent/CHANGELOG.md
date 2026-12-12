# Changelog

All notable changes to the Codjent sample application module are documented
here. The root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

### Added

- Open-standard `AGENTS.md` / `AGENTS.override.md` instruction discovery (`~/.agents/` global, git-root-to-`cwd` ancestor walk, and sorted additional workspace roots) with a configurable combined 32 KiB byte cap (`--project-doc-max-bytes` / `CODJENT_PROJECT_DOC_MAX_BYTES`), cache-safe lazy loading of deeper subdirectory instruction files on first file touch via tool-result attachment, and subagent inheritance for each subagent's effective workspace or git worktree.
- Full `agentskills.io` progressive-disclosure skill support across workspace `.agents/skills` and user-global `~/.agents/skills` (workspace overriding user on name collision): strict frontmatter/directory validation, deterministic Tier-1 skill catalog in startup system instructions, read-only `load_skill` tool (supporting `SKILL.md` plus `references/` and `assets/` with strict per-skill symlink containment without widening workspace file sandboxing), and explicit `$<skill-name>` prompt expansion in ACP turns.
- Project `.mcp.json` discovery (`mcpServers` map with `stdio`/`http`, `${VAR}` / `${VAR:-default}` interpolation, optional `oauth` hints), write-only SQLite persistence for user MCP servers, per-workspace canonical content-hash `.mcp.json` trust records, and OAuth 2.1 tokens/DCR credentials (via idempotent SQLite migrations preserving existing threads and providers), merged with strict `ACP > user SQLite > project .mcp.json` precedence while keeping `codjent acp` startup offline.
- Per-workspace content-hash trust gating for `.mcp.json` servers via ACP `session/request_permission` or `codjent mcp trust` (re-prompting on edit and skipping declined/untrusted servers with warning notices).
- User MCP server management and interactive OAuth 2.1 loopback login via both `codjent mcp` CLI (`list`, `add`, `edit`, `enable`, `disable`, `delete`, `trust`, `login`, `logout`) and Bubble Tea TUI (`M` view), plus in-session ACP `url` elicitation OAuth login with silent token reuse/refresh and fail-closed warning notice fallback.
- Live MCP tool catalog refresh via `mcp.WithCatalogChangeHandler` for subsequent turns without mutating in-flight runs.
- Threshold-gated deferred MCP tool search (`--mcp-defer-threshold` / `CODJENT_MCP_DEFER_THRESHOLD`, default `16`) exposing `mcp_tool_search` and `mcp_tool_call` with deterministically sorted `<deferred_mcp_tools>` startup summaries, cross-step prompt-cache prefix stability, fail-closed target resolution, per-target `ReadOnly` checks in Default and Plan modes, and native ACP MCP tool-call metadata.

### Changed

- Upgraded `github.com/ijaidev/gojent/mcp` from `v0.3.0` to `v0.4.0`.

## [0.7.0] - 2026-12-12

### Added

- Emit ACP v2 `state_update: requires_action` transitions while root or child subagent sessions wait on `session/request_permission` or `elicitation/create` (returning to `running` on resume, or going directly to `idle` on cancellation), and populate `ElicitationSessionScope.toolCallId` for both `ask_user` and MCP tool elicitations.
- Bridge MCP URL-mode elicitations (`mode: "url"`) to ACP `elicitation/create` when the client advertises `capabilities.elicitation.url` (validating HTTP/HTTPS URIs and declining cleanly when unsupported).
- Stream live ACP `terminal_update` and `terminal_output_chunk` frames (plus `type: "terminal"` tool-call anchors) for `execute_command` calls executed inside child subagents via `app.SessionSubagentConfig.ProcessObserver`.
- Support client-initiated `terminal/cancel` over ACP for live root and child subagent terminals, advertising `capabilities.cancel` on running `terminal_update` frames, clearing it on exit, and enforcing per-session ownership (`-32602` for unknown, cross-session, or exited terminals).
- Rehydrate `tools/task` state from persisted thread history on `session/resume` and `session/fork` (preserving sequential task IDs and statuses across restarts and compaction) and emit the current `plan_update` during `session/resume` replay.

### Changed

- Upgraded `github.com/ijaidev/gojent` to `v0.7.0` and `github.com/ijaidev/gojent/mcp` to `v0.3.0`, replacing local ACP task-status validation, task-list JSON decoding, and call-ID context wrappers with `task.Tracker.List`, `tool.CallIDFromContext`, and capability-accurate `mcp.WithElicitationModes` advertisement.
- Align `codjent acp` with ACP v2 (`schema/v2`, `2.0.0-beta.7`):
  - Emit `tool_call_update` exclusively (removing legacy v1 `tool_call` session updates across live runs, subagents, and replay).
  - Send ACP v2 `session/request_permission` requests with top-level `title` and `subject: {type: "tool_call", toolCall: ...}` instead of legacy top-level `toolCall`.
  - Emit ACP v2 `diff` tool call content blocks using structured `changes` (`operation`, `path`, `fileType`) and `patch` (`format: "git_patch"` with native absolute paths and no `a/`/`b/` prefixes) instead of legacy `path`/`oldText`/`newText`.
  - Emit MCP `notice` session updates unconditionally without gating on removed `capabilities.session.notices`.
  - Include `SessionNotFoundErrorData` (`{"sessionId": ...}`) on `-32002` unknown-session errors and map service shutdown (`app.ErrClosed`) to `-32800` instead of `-32000`.

### Removed

- **Breaking:** Removed non-ACP runtime leftovers: `--access-mode` / `CODJENT_ACCESS_MODE` (`app.AccessMode`), the legacy in-process approval channel (`PendingApproval`, `RunWaitingApproval`, `EventApprovalRequired`/`EventApprovalResolved`, `ResolveApproval`), unused web frontend JSON projections (`MessageView`, `PartView`, `ToolCallView`, `Message.MarshalJSON`, `ThreadDetail.MarshalJSON`), and unused `Store.ReplaceMessages`. Mutating tool calls now always fail closed when no transport approval hook is installed.

## [0.6.0] - 2026-12-11

### Added

- Default-on automatic mid-run context compaction and single-attempt reactive
  `llm.KindContextOverflow` recovery on main-thread runs using Gojent `v0.6.0`'s
  `compaction.Chain` (`ToolPruner` → active-model `Summarizer` →
  `SlidingWindow`), rolling compaction token usage into run usage reporting and
  emitting ACP `compaction_update` notifications only when compaction executes
  or fails (staying silent on routine no-op steps).
- Non-destructive SQLite compaction checkpoints (`compaction_checkpoints` table
  via idempotent schema migration implementing `compaction.CheckpointStore`),
  preserving full append-only raw history in `messages` for `session/resume`
  replay, copying active checkpoints on `CloneThread`, cascade-deleting them on
  `DeleteThread`, and validating `PrefixHash` staleness on load.
- `--auto-compact` / `CODJENT_AUTO_COMPACT` configuration kill-switch (default
  `true`, flag overrides environment variable).

### Changed

- Upgraded `github.com/ijaidev/gojent` dependency from `v0.4.0` to `v0.6.0`.
- Migrated manual `/compact` from destructive `ReplaceMessages` history
  deletion to non-destructive SQLite checkpoint persistence while preserving
  `compaction_summary_chunk` streaming, cancellation safety, and thread
  busy-state serialization.

## [0.5.0] - 2026-12-08

### Added

- Automatic capability-gated prompt caching (`promptCacheForModel`) across parent runs and child subagents (binding the thread or child session ID as `PromptCacheConfig.Key` when `Features.PromptCacheKey` is supported, and omitting unsupported options), deterministic sorted MCP server instruction and tool ordering for cross-step prefix stability, and `cachedWriteTokens` reporting in ACP terminal `usage` payloads without inflating `usage_update` context counts.
- Default-effort `IncludeThoughts` enablement for reasoning-capable OpenAI Responses and Google Gemini models across parent runs and subagent runs, while leaving non-reasoning models and Anthropic default-effort runs without unsolicited reasoning parameters and automatically stripping unsupported thought/level combinations in `catalog`'s reasoning compatibility wrapper.
- Slow-subscriber reconnect in ACP `streamRun` (`lastEventID` deduplication and backlog replay when the per-subscriber live channel overflows and closes).
- Preset catalog `context_window` resolution in `catalog` (`llm.Info.Limits.ContextWindow`) so ACP `usage_update` reports estimated model context sizes from resolved catalog presets for both parent runs and child subagents (falling back to the step's token count as `size` when unknown or ambiguous).
- Persisted parent-child thread lineage in SQLite (`parent_thread_id`,
  `subagent_profile`, `subagent_description`, `subagent_branch`, and
  `idx_threads_parent` via additive, idempotent migration), omitting child
  threads from top-level listings by default and recursively deleting
  descendant threads and messages when a parent thread is deleted.
- Session-scoped subagent hosting (`app.Service.NewSessionSubagents`) with
  built-in code-defined `explorer` (read-only) and `worker` profiles plus
  opt-in capability-attenuated runtime `subagent_define` (capped at `worker`
  tools and 16 dynamic profiles; workspace/home agent files are not loaded).
- Git worktree isolation for `workspace: "worktree"` subagents via
  `subagent.GitWorktreeProvider`, isolated `additionalDirs`, per-worktree `exec`
  tool cleanup on session close, and permission-gated `subagent_cleanup` in
  `ask` mode.
- Native ACP v2 Subagent Sessions:
  - Causal `subagent_update` announcements on the immediate parent session,
    `session_message` deliveries for parent-to-child prompts, and
    `type: "session"` content items on `subagent_spawn`/`subagent_send`/
    `subagent_wait`/`subagent_status`/`subagent_cancel` tool calls (both live
    and on `session/resume` `replayFrom: "start"`).
  - Direct `session/cancel` support on child session IDs, `-32602` rejection on
    client-initiated `session/prompt`, `session/resume`, `session/fork`,
    `session/delete`, `session/close`, and `session/set_config_option` for
    child sessions, child `session/request_permission` gating under `ask` mode
    (respecting ancestor `plan` mode and session-memory rejections), and
    nested subagent lineage.

## [0.4.0] - 2026-12-02

### Added

- Embedded provider preset and model catalog (`internal/provider/presets`, `CatalogVersion = 2`) generated from `models.dev` and OpenRouter—including OpenCode and OpenCode Go presets with prebuilt session/client/user-agent headers—with version-aware canonical model ranking, per-model reasoning levels (`reasoning_options` / `reasoning.supported_efforts`), on-demand cached refresh, and paginated live model discovery for custom or local endpoints.
- Interactive Bubble Tea terminal UI (`codjent`) dedicated to provider and model management: presets, custom providers, masked write-only API keys and persisted secret headers, searchable multi-select model picker with `Ctrl+T` select/clear all, custom model IDs (`Ctrl+A`), static/dynamic headers, enable/disable toggles, in-use delete warnings, catalog refresh (`r`), and live discovery (`Ctrl+F`).
- Persisted per-model reasoning levels (`provider_models.reasoning_levels`) and dynamic per-model ACP `thought_level` `configOptions` (automatically resetting to `default` when switching to a model that does not support the previous level), plus readable slugified provider IDs (`opencode`, `opencode-go`, `openai-responses`, with numeric suffixes on collision).
- Cross-process SQLite catalog synchronization so running `codjent acp` sessions reflect provider and model changes saved from the TUI without restarting.

### Changed

- Allow deleting and disabling providers referenced by historical threads (showing a warning confirmation in the TUI) while keeping historical thread transcripts readable in SQLite.

### Removed

- **Breaking:** Removed the Next.js web frontend (`codjent/frontend`), the HTTP/SSE server (`codjent/internal/httpapi`), HTTP/frontend CLI flags (`--addr`, `--allowed-origins`, `--frontend-dir`, `--no-frontend`), and ACP `providers/*` methods (`capabilities.providers`, `providers/list`, `providers/set`, `providers/disable`). ACP `configOptions` model listing and `session/set_config_option` model switching remain intact.

## [0.3.0] - 2026-12-02

### Added

- ACP v2 stdio server (`codjent acp`) supporting session lifecycle
  (`session/new`, `session/list`, `session/resume` with transcript replay,
  `session/fork`, `session/delete`, and `session/close`), per-session workspace
  roots, `thought_level` and `collaboration_mode` config options, and slash
  command discovery (`/compact`).
- Mutating-tool permission gating over ACP (`session/request_permission`) with
  pre- and post-execution file diffs and affected workspace locations.
- Per-session MCP client injection over ACP with native MCP server and tool
  identity reporting.
- Plan collaboration mode enforcement, live task checklist updates, and
  `ask_user` form elicitation over ACP.
- ACP provider management (`providers/list`, `providers/set`,
  `providers/delete`) with persisted disabled-provider state.
- Live terminal output streaming for `execute_command` over ACP, continuing
  until background or promoted processes exit.
- Context compaction via `/compact` backed by atomic transcript replacement.
- Per-thread workspace configuration, reasoning level, collaboration mode,
  `glob_files`/`grep_files` search tools, and per-step token usage reporting.

### Fixed

- Allow ACP `session/new` to succeed before any model provider is configured so
  clients can read `capabilities.providers` and surface in-UI provider setup,
  deferring default provider/model resolution to turn start.
- Accept Google API keys supplied via provider headers over ACP, keep live
  terminal streams open until process exit, and avoid title-sync races during
  session setup.
- Scope Tailwind CSS scanning to `codjent/frontend/src` and rebuild the
  embedded static frontend export with Node 24.

## [0.2.0] - 2026-11-11

### Added

- Managed background process tools (`execute_command` with foreground
  auto-promotion and explicit `background` mode, `process_status`,
  `read_process_output`, `wait_process`, and `kill_process`).

## [0.1.3] - 2026-11-01

### Added

- Redesigned new-thread workbench, provider editor, and refined frontend design
  system and agent interactions.

### Fixed

- Tightened the composer layout and removed the artificial agent step cap.

## [0.1.2] - 2026-10-31

### Changed

- Frontend workbench and CI verification updates (superseded by `0.1.3`).

## [0.1.1] - 2026-10-30

### Added

- Embedded production frontend static export served directly by the `codjent`
  binary.

## [0.1.0] - 2026-10-30

### Added

- Initial public release of the Codjent sample coding agent with SQLite
  persistence, runtime provider settings catalog, HTTP/SSE API, image
  attachments, and workspace tools.

[Unreleased]: https://github.com/ijaidev/gojent/compare/codjent/v0.7.0...HEAD
[0.7.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.7.0
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.6.0
[0.5.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.5.0
[0.4.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.4.0
[0.3.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.3.0
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.2.0
[0.1.3]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.1.3
[0.1.2]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.1.2
[0.1.1]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.1.1
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/codjent/v0.1.0
