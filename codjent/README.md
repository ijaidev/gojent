# Codjent

Codjent is an ACP-first local coding agent built on the [gojent](../README.md)
agent loop. It is a sample application that exercises the runtime end to end,
not a supported product. All chat sessions run over ACP v2 stdio (`codjent acp`)
for external clients such as [T3 Code](https://t3.codes), while `codjent` opens
an interactive terminal UI solely for managing model providers and enabled
models.

## Current scope

- Multiple persistent threads backed by SQLite.
- Interactive Bubble Tea terminal UI (`codjent`) for provider and model
  management:
  - Embedded preset and model catalog generated from `models.dev` and OpenRouter
    with version-aware canonical model preselection and per-model reasoning
    levels (OpenAI Responses, OpenAI Chat Completions, Anthropic, Google Gemini,
    OpenRouter, OpenCode, OpenCode Go, DeepSeek, Groq, xAI, Mistral, Ollama, and
    LM Studio).
  - On-demand cached catalog refresh (`r`) with safe fallback to the previous
    valid cache or embedded snapshot.
  - Live `/models` discovery (`Ctrl+F`) for custom or local endpoints with
    manual model ID entry (`Ctrl+A`).
  - Searchable multi-select model picker (`Ctrl+T` select/clear all), default
    model selection, readable slugified provider IDs, masked write-only API keys
    and secret headers, static and dynamic (`{{session.id}}`,
    `{{session.resource_id}}`) custom headers (prebuilt for OpenCode presets),
    and enable/disable/delete controls with historical-thread warnings.
- ACP v2 stdio server (`codjent acp`) with live cross-process SQLite catalog
  synchronization so provider edits made in the TUI appear immediately on
  subsequent ACP sessions without restarting.
- File read/write/edit/list and glob/grep search tools sandboxed to the
  session's workspace roots, plus managed exec tools with the same containment.
- Image attachments (PNG, JPEG, WebP) in ACP prompts, persisted and replayed
  with the thread.
- `execute_command` supports background execution: long-running foreground
  commands are promoted to the background, and `background: true` starts
  immediately.
- Per-thread provider, model, workspace, reasoning level, and collaboration
  mode.
- Canceled and failed runs persist partial assistant text and tool results, and
  unfinished tool calls are closed with an interrupted result.

## Run

Go 1.25 or newer is required.

Install the released binary:

```sh
go install github.com/ijaidev/gojent/codjent/cmd/codjent@latest
codjent
```

Or run from the repository:

```sh
just --justfile codjent/justfile run   # interactive provider manager TUI
just --justfile codjent/justfile acp   # ACP v2 stdio server
```

A fresh install starts with no configured providers. Run `codjent`, press `a` to
pick a preset (or `c` for a custom endpoint), paste an API key, review or search
the pre-selected models, and press `Ctrl+S` to save to SQLite.

For backwards compatibility, codjent seeds a Google provider on first run when
`GEMINI_API_KEY` or `GOOGLE_API_KEY` is set, when `CODJENT_GOOGLE_MODELS` /
`CODJENT_MODEL` is configured, or when existing threads reference the former
`google` provider.

## ACP

`codjent acp` serves ACP v2 as newline-delimited JSON-RPC 2.0 over stdin and
stdout. Add it as a Local ACP command in T3 Code:

```sh
codjent acp --data-dir /path/to/codjent-data
```

Diagnostics are written to stderr; stdout carries protocol frames only. The
server supports `initialize`, `session/new` (including `cwd`,
`additionalDirectories`, `mcpServers`, and per-session `configOptions`),
`session/set_config_option`, `session/prompt` (text, PNG/JPEG/WebP images,
resources, and resource links), `session/cancel`, `terminal/cancel`,
`session/list`, `session/resume` (with `replayFrom: "start"`), `session/fork`,
`session/delete`, and `session/close`.

Enabled providers and their chosen models configured in the `codjent` TUI are
exposed via the ACP `model` config option and switched via
`session/set_config_option`. Provider setup lives exclusively in the TUI; ACP
does not expose `providers/*` methods.

`session/new`, `session/resume`, and `session/fork` merge ACP `mcpServers`,
enabled user SQLite MCP servers (`codjent mcp` / TUI `M`), and workspace-root
`.mcp.json` (`${VAR}` / `${VAR:-default}` env interpolation) using strict
`ACP > user SQLite > project .mcp.json` precedence. Untrusted or modified
`.mcp.json` entries require per-workspace content-hash approval via ACP
`session/request_permission` or `codjent mcp trust`. HTTP MCP servers support
OAuth 2.1 with write-only SQLite token persistence, silent reuse/refresh, CLI/TUI
`codjent mcp login`, and in-session ACP `url` elicitation via ephemeral loopback
callback. Connected servers refresh tool catalogs live for subsequent turns, and
sessions exceeding `--mcp-defer-threshold` (default `16`) switch to cache-stable
deferred MCP tool search (`mcp_tool_search` and `mcp_tool_call`) preserving
per-target read-only checks, Plan-mode blocks, and native ACP MCP metadata.
Failed or declined optional MCP servers emit `notice` warnings.

`session/new` and `session/resume` load open-standard `AGENTS.md` / `AGENTS.override.md` instructions (user `~/.agents/`, git-root-to-`cwd`, sorted additional roots, 32 KiB combined cap, plus cache-safe lazy nested subdirectory loading on file touch) and discover `agentskills.io` skills across workspace `<root>/.agents/skills/*/SKILL.md` and user `~/.agents/skills/*/SKILL.md` (advertising `$<name>` via `available_commands_update`, exposing a Tier-1 catalog in system instructions, providing read-only `load_skill`, and expanding explicit `$<name>` invocations in prompts). Every session registers `task_create`, `task_list`, and `task_update` (`plan_update`),
supports `plan` collaboration mode, registers `ask_user` when the client
advertises `capabilities.elicitation.form`, gates mutating tools via
`session/request_permission` with inline diffs and locations, streams live
`execute_command` output via `terminal_update` / `terminal_output_chunk`, runs
automatic mid-run context compaction and reactive context-overflow recovery
(`ToolPruner` → `Summarizer` → `SlidingWindow`, emitting `compaction_update`
only when compaction runs or fails), and supports explicit `/compact` history
summarization backed by non-destructive SQLite checkpoints so `session/resume`
keeps full raw conversation history.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `CODJENT_DATA_DIR` | OS data dir | SQLite database and preset catalog cache directory |
| `CODJENT_WORKSPACE` | current directory | Default agent workspace |
| `CODJENT_PROVIDER` | first runnable provider | Default provider ID for new threads |
| `CODJENT_MODEL` | provider default | Default model ID for new threads |
| `CODJENT_GOOGLE_MODELS` | unset | Google model IDs used when seeding a Google provider on first run |
| `CODJENT_MAX_STEPS` | `0` (unlimited) | ReAct step limit per run |
| `CODJENT_AUTO_COMPACT` | `true` | Enable automatic mid-run context compaction (`--auto-compact`) |
| `CODJENT_PROJECT_DOC_MAX_BYTES` | `32768` | Combined byte cap for loaded `AGENTS.md` / `AGENTS.override.md` files (`--project-doc-max-bytes`) |
| `CODJENT_MCP_DEFER_THRESHOLD` | `16` | Active MCP tool count above which deferred MCP tool search activates (`0` disables; `--mcp-defer-threshold`) |

The default data directory follows OS conventions:

- Linux: `$XDG_DATA_HOME/codjent` or `~/.local/share/codjent`
- macOS: `~/Library/Application Support/codjent`
- Windows: `%LOCALAPPDATA%\codjent`

The database file (`codjent.db`) is created with `0600` permissions and WAL
mode. Pass `--data-dir .local/codjent` for a repository-local database.

## Architecture

- `internal/app` owns the thread/run lifecycle, approval gate, event log, and
  transcript persistence contract.
- `internal/store/sqlite` implements `app.Store`, `compaction.CheckpointStore`,
  and provider persistence.
- `internal/provider` defines the provider seam; `internal/provider/catalog`
  owns the SQLite-backed dynamic catalog with cross-process `PRAGMA data_version`
  synchronization; `internal/provider/presets` owns the embedded/cached preset
  catalog and live `/models` discovery; `internal/provider/google` adapts
  gojent's Gemini provider.
- `internal/mcpcfg` handles workspace `.mcp.json` parsing, trust hashing,
  merge precedence, secret-free projections, and OAuth 2.1 loopback login.
- `internal/acp` implements the stdlib-only ACP v2 stdio adapter over
  `app.Service`.
- `internal/tui` implements the Bubble Tea provider and model management TUI.
- `cmd/codjent` wires configuration, storage, presets, the TUI (`codjent`), and
  the ACP stdio server (`codjent acp`).

## Checks

```sh
cd codjent
go test -race ./...
golangci-lint run ./...
```
