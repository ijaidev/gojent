---
title: Codjent Sample App
description: Explore Codjent, the reference ACP v2 stdio coding agent and Bubble Tea provider manager built on Gojent.
section: modules
order: 6
pkg: codjent
---

Codjent (`github.com/ijaidev/gojent/codjent`) is an ACP-first local coding agent built on the Gojent runtime to exercise the loop, typed tools, MCP client, policies, managed subagents, and persistence end to end. **Codjent is a sample application, not a supported product**—it omits authentication, multi-tenant isolation, and hosted deployment features, and exists as a concrete reference you can inspect or copy from.

## Install and run

Codjent lives in its own Go module (`codjent/`) and requires Go 1.25 or newer:

```bash
go install github.com/ijaidev/gojent/codjent/cmd/codjent@latest
codjent          # open the Bubble Tea provider, model & MCP manager TUI
codjent acp      # serve ACP v2 over stdio for external clients such as T3 Code
codjent mcp list # manage user-level MCP servers, workspace trust, and OAuth login
```

Or run directly from a repository checkout:

```bash
just --justfile codjent/justfile run   # interactive provider manager TUI
just --justfile codjent/justfile acp   # ACP v2 stdio server
```

On first run, press `a` in the TUI to configure a provider preset (or `c` for a custom OpenAI/Anthropic-compatible endpoint), paste an API key, review pre-selected models, and press `Ctrl+S` to save to SQLite. For backwards compatibility, setting `GEMINI_API_KEY` or `GOOGLE_API_KEY` seeds a Google provider automatically.

## Key capabilities

- **Bubble Tea provider, model & MCP manager (`codjent`):** Embedded preset and model catalog from `models.dev` and OpenRouter (OpenAI Responses/Chat Completions, Anthropic, Google Gemini, OpenRouter, OpenCode, DeepSeek, Groq, xAI, Mistral, Ollama, LM Studio), live `/models` discovery (`Ctrl+F`), manual model entry (`Ctrl+A`), masked write-only keys, static/dynamic custom headers, cross-process SQLite catalog sync (`PRAGMA data_version`), and user/project MCP server management (`M`) with write-only secrets, workspace trust toggles, and interactive OAuth 2.1 login (`l`).
- **ACP v2 stdio server (`codjent acp`):** Newline-delimited JSON-RPC 2.0 over stdin/stdout (diagnostics on stderr) supporting `initialize`, `session/new`, `session/set_config_option`, `session/prompt` (text, PNG/JPEG/WebP images, resources), `session/cancel`, `terminal/cancel`, `session/list`, `session/resume`, `session/fork`, `session/delete`, and `session/close`.
- **Merged MCP config, trust gate, OAuth 2.1, live refresh & deferred tool search:** Merges ACP `session/new` `mcpServers`, enabled user SQLite MCP servers (managed via `codjent mcp` or TUI `M`), and workspace-root `.mcp.json` (`mcpServers` map with `${VAR}` / `${VAR:-default}` interpolation) using strict `ACP > user SQLite > project .mcp.json` precedence while keeping `codjent acp` startup offline. Project `.mcp.json` entries require per-workspace canonical content-hash trust approval via ACP `session/request_permission` or `codjent mcp trust` (re-prompting whenever `.mcp.json` changes). HTTP MCP servers support SDK-free OAuth 2.1 (`github.com/ijaidev/gojent/mcp v0.4.0`) with write-only SQLite token/DCR persistence, silent reuse/refresh, CLI/TUI `codjent mcp login`, and in-session ACP `url` elicitation over an ephemeral loopback callback. Connected servers refresh their tool catalog live via `tools/list_changed` for subsequent turns, and sessions exceeding `--mcp-defer-threshold` (default `16`) switch to cache-stable deferred MCP tool search (`mcp_tool_search` and `mcp_tool_call`) preserving per-target read-only checks, Plan-mode blocks, and native ACP MCP metadata.
- **Prompt caching and token reporting:** Automatically enables capability-gated prompt caching on parent and subagent runs (attaching session-scoped routing keys where supported), preserves deterministic cross-step prefix stability, and reports `cachedReadTokens` and `cachedWriteTokens` in ACP usage objects without altering `usage_update` context-window math.
- **Workspace tools, `AGENTS.md`, skills, compaction & approvals:** Sandboxed filesystem read/write/edit/list/glob/grep tools, foreground-to-background `execute_command` with live output streaming (`terminal_update` / `terminal_output_chunk`) and client-initiated `terminal/cancel`, per-session `task_*` plan tools rehydrated from persisted history on `session/resume` and `session/fork` (with `plan_update` replay), client-supplied stdio/HTTP MCP servers with form and URL elicitation bridging, open-standard `AGENTS.md` / `AGENTS.override.md` discovery (user `~/.agents/`, git-root-to-`cwd`, sorted additional roots, 32 KiB cap, cache-safe lazy nested loading on file touch), full `agentskills.io` progressive-disclosure skills (workspace `.agents/skills` and user `~/.agents/skills`, Tier-1 prompt catalog, read-only `load_skill` tool, and explicit `$skill` ACP prompt expansion), default-on automatic mid-run context compaction (`ToolPruner` → `Summarizer` → `SlidingWindow`) and `/compact` summarization backed by non-destructive SQLite checkpoints (keeping full raw history for `session/resume`), and `session/request_permission` approval gates with inline `git_patch` diffs and `requires_action` state updates.

## Subagents, thread lineage, and ACP v2 sessions

Every root session in `codjent acp` wires a session-scoped `tools/subagent` host backed by SQLite thread persistence:

- **Persisted thread lineage:** An additive, idempotent SQLite migration adds `parent_thread_id`, `subagent_profile`, `subagent_description`, and `subagent_branch` (indexed by `idx_threads_parent`) to `threads`. Child threads are omitted by default from top-level listings (`session/list`, `ListThreads`), and `session/delete` (`DeleteThread`) recursively deletes all descendant threads and messages in SQLite.
- **Built-in profiles and dynamic definition:** Codjent defines two built-in Go profiles—`explorer` (read-only `read_file`, `list_files`, `glob_files`, `grep_files`, `load_skill`, `AllowNested: false`) and `worker` (filesystem, search, `load_skill`, and managed `exec` tools, `AllowNested: true`)—plus capability-attenuated runtime `subagent_define` capped at `worker` tools and 16 dynamic profiles per session. Subagents inherit `AGENTS.md` / `AGENTS.override.md` instructions resolved for their effective workspace or git worktree. Workspace or home-directory agent profile files are **not** loaded.
- **Git worktree isolation:** Subagents using `workspace: "worktree"` run inside isolated git worktrees and temporary branches via `subagent.GitWorktreeProvider` (keeping `additionalDirectories` isolated), with per-worktree `exec` managers closed on session shutdown and `subagent_cleanup` gated via `session/request_permission`.
- **Native ACP v2 subagent sessions:**
  - Child sessions are announced to their immediate parent via `subagent_update` before child updates or tool links, receive prompts via `session_message`, and are linked from `subagent_spawn`/`subagent_send`/`subagent_wait`/`subagent_status`/`subagent_cancel` tool results via `type: "session"` content items (both live and during `session/resume` `replayFrom: "start"`).
  - Clients can cancel an active child session directly with `session/cancel`, while client-initiated `session/prompt`, `session/resume`, `session/fork`, `session/delete`, `session/close`, and `session/set_config_option` targeting a child session are rejected with JSON-RPC `-32602`.
  - Mutating tool calls inside child and nested grandchild runs trigger `session/request_permission` (with `requires_action` state transitions) on the child's `sessionId` while inheriting parent/ancestor `plan` mode blocks and session-memory rejections, and child `execute_command` runs stream live `terminal_update` / `terminal_output_chunk` frames with `terminal/cancel` support.

## Internal layout and configuration

Codjent follows the same one-way dependency rules as the rest of Gojent:

- `codjent/internal/app`: Thread/run lifecycle, approval gate, subagent host (`NewSessionSubagents`), event log, and transcript persistence contract.
- `codjent/internal/store/sqlite`: `app.Store` and provider catalog persistence (using `modernc.org/sqlite`).
- `codjent/internal/provider`: Provider seam, SQLite-backed dynamic catalog, and embedded/cached presets.
- `codjent/internal/mcpcfg`: Open-standard workspace `.mcp.json` parsing (`${VAR}` / `${VAR:-default}`), canonical trust hashing, merge precedence, write-only `PublicServer` projection, and ephemeral loopback OAuth 2.1 helpers.
- `codjent/internal/acp`: Stdlib-only ACP v2 stdio server calling `app`, never imported by `app` or `tui`.
- `codjent/internal/tui`: Bubble Tea UI, never imported by `app` or `acp`.

Environment variables such as `CODJENT_DATA_DIR`, `CODJENT_WORKSPACE`, `CODJENT_PROVIDER`, `CODJENT_MODEL`, `CODJENT_MAX_STEPS`, `CODJENT_AUTO_COMPACT`, `CODJENT_PROJECT_DOC_MAX_BYTES`, and `CODJENT_MCP_DEFER_THRESHOLD` configure defaults; see [`codjent/README.md`](https://github.com/ijaidev/gojent/blob/main/codjent/README.md) for the full variable table and ACP command flags.
