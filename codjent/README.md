# Codjent

Codjent is a local coding agent built on the [gojent](../README.md) agent
loop. It is a sample application that exercises the runtime end to end, not a
supported product. It pairs a Go backend with a Next.js frontend: persistent
threads, streaming runs, tool calls, approval prompts, and a provider registry.
The frontend lives in [`frontend/`](frontend) and is designed to feel like
[T3 Code](https://t3.codes).

## Current scope

- Multiple persistent threads backed by SQLite.
- A responsive web UI with a thread sidebar, live transcript, tool cards,
  approval cards, cancellation, and per-thread settings.
- Multiple provider configurations stored in SQLite and managed at `/settings`:
  OpenAI Responses, OpenAI Chat Completions, Anthropic Messages, and Google
  Gen AI, each with an optional custom base URL, its own model list, and static
  or per-run dynamic HTTP headers.
- File read/write/edit/list and glob/grep search tools sandboxed to the
  session's workspace roots, plus managed exec tools with the same containment.
- Image attachments in prompts: pick, drag/drop, or paste PNG, JPEG, and WebP
  files, preview them in a keyboard-navigable lightbox, and replay them with
  the thread.
- `execute_command` supports background execution: long-running foreground
  commands are promoted to the background, and `background: true` starts
  immediately. `execute_command` and `kill_process` require approval in `ask`
  mode; `process_status`, `read_process_output`, and `wait_process` are
  read-only. All exec tools run without prompts in `full` mode.
- Per-thread provider, model, access mode, workspace, reasoning level, and
  collaboration mode.
- ACP v2 stdio server for editor clients such as T3 Code (`codjent acp`).
- Replayable run events and resumable SSE streams.
- Canceled and failed runs persist the work produced before they stopped:
  partial assistant text and tool results stay in the transcript, and
  unfinished tool calls are closed with an interrupted result.

The HTTP UI creates threads in the configured workspace. ACP clients choose a
working directory and optional additional roots per session.

## Run

Go 1.25 or newer is required.

Install the released binary:

```sh
go install github.com/ijaidev/gojent/codjent/cmd/codjent@latest
codjent
```

Or run from the repository:

```sh
go run ./codjent/cmd/codjent
```

Or from the repository root:

```sh
just --justfile codjent/justfile run
```

The frontend is embedded in the binary, so the installed command serves the UI
at <http://127.0.0.1:8787> without any additional files.

A fresh install starts with no providers. Open
<http://127.0.0.1:8787/settings> to add an endpoint, an optional API key, and
one or more models. Provider settings are persisted in the local SQLite
database.

For backwards compatibility, codjent seeds a Google provider on first run when
`GEMINI_API_KEY` or `GOOGLE_API_KEY` is set, when `CODJENT_GOOGLE_MODELS` /
`CODJENT_MODEL` is configured, or when existing threads reference the former
`google` provider. The Google adapter also resolves those environment keys at
request time when no key is stored in the database.

The server listens on `127.0.0.1:8787` by default. Useful options:

```sh
go run ./codjent/cmd/codjent \
  --addr 127.0.0.1:8787 \
  --workspace /path/to/repo \
  --data-dir .local/codjent \
  --provider <provider-id> \
  --model <model-id> \
  --access-mode ask
```

## ACP

`codjent acp` serves ACP v2 as newline-delimited JSON-RPC 2.0 over stdin and
stdout. Add it as a Local ACP command in T3 Code:

```sh
codjent acp --data-dir /path/to/codjent-data
```

It accepts the same configuration flags as the HTTP server and writes every
diagnostic to stderr; stdout carries protocol frames only. The tracer supports
`initialize`, `session/new` (including `cwd`, `additionalDirectories`,
`mcpServers`, and per-session `configOptions`), `session/set_config_option`,
`session/prompt` (text, PNG/JPEG/WebP images, resources, and resource links),
and `session/cancel`. `session/new` connects client-supplied stdio and
Streamable HTTP MCP servers, registers their tools for the session, adds their
server instructions to the run's system context, and reports MCP identity
metadata on tool calls. One unreachable MCP server does not prevent the session
or the healthy servers from working, and every session client is closed when
the ACP connection ends. MCP environment values and HTTP headers are never
written to ACP updates, errors, logs, or transcripts.

`session/new` and `session/resume` advertise `compact` and workspace skills as
ACP commands, both in the setup response and as an `available_commands_update`.
Skills are discovered from `<root>/.agents/skills/*/SKILL.md` under the session
roots and advertised as `$<name>` entries; only frontmatter `name` and
`description` are read. Malformed skills, files over the metadata size limit,
and symlink targets escaping the roots are skipped, and scanning has bounded
entry and byte budgets. The first prompt also emits `session_info_update` with
the auto-generated title and timestamp. Failed optional MCP servers emit
`notice` warnings for clients that advertise `capabilities.session.notices`;
notice text names the server but never includes URLs, headers, or environment
values.

Every ACP session registers Gojent's `task_create`, `task_list`, and
`task_update` tools and publishes the session's checklist with `plan_update`
notifications whenever a task is created or updated. Switching
`collaboration_mode` to `plan` appends planning instructions and blocks
mutating filesystem, process, and non-read-only MCP tools while keeping read,
search, task, and question tools available.

When a client advertises `capabilities.elicitation.form`, the session also
registers an `ask_user` tool that sends `elicitation/create` form requests and
returns the submitted answers. MCP server elicitations are bridged to the same
form flow; declined, cancelled, URL-mode, and unsupported requests fail the
tool call cleanly without ending the turn.

Persisted sessions are managed with `session/list` (newest first, optional
`cwd` filter, cursor pagination), `session/resume` (reconnects `mcpServers` and
replays stored transcript history when `replayFrom` is `start`),
`session/fork` (clones a thread and its messages into an independent session),
`session/delete` (removes the thread and its messages), and `session/close`
(cancels active work and releases MCP clients and managed processes while
keeping SQLite history for a later resume).

It also advertises `capabilities.providers` and implements `providers/list`,
`providers/set`, and `providers/disable` against the SQLite provider catalog.
Provider headers are write-only: they are stored but never returned by
`providers/list`, notifications, errors, or logs. Disabling keeps a provider
discoverable with `current: null` while excluding it from new sessions; a
provider used by an existing thread is reported as required and cannot be
disabled.

In ACP sessions every mutating tool (`write_file`, `edit_file`,
`execute_command`, `kill_process`, and non-read-only external tools) asks
`session/request_permission` with `allow_once`, `allow_always`, `reject_once`,
and `reject_always`; the always choices are remembered for that session only.
`tool_call` and `tool_call_update` updates report the ACP `kind`, descriptive
titles, affected `locations`, and inline `diff` blocks for file writes and
edits. `execute_command` also reports an agent-owned terminal: a
`terminal_update` on start with the command and working directory, base64
`terminal_output_chunk` updates for live stdout/stderr, a final
`terminal_update` with `exitStatus`, and a `terminal` content block linking it
to the tool call.

Sending `/compact` (optionally followed by preservation instructions) summarizes
the session transcript with the thread's configured model. The client receives
`compaction_update` progress, streamed `compaction_summary_chunk` text, and a
final `compaction_update` with the completed summary or an error. A successful
compaction atomically replaces the stored transcript with one summary message;
a failed or canceled compaction leaves the prior transcript untouched.
Compaction only runs when explicitly requested.

## Frontend

The frontend is a static Next.js export embedded into the Go binary at build
time. `codjent/frontend/out` is committed for that purpose.

For development, run the backend in API-only mode and use Next's dev server:

```sh
# terminal 1
just --justfile codjent/justfile dev

# terminal 2
cd codjent/frontend
pnpm install
pnpm dev
```

Then open <http://localhost:3000>. The UI calls `http://127.0.0.1:8787` when it
is served from port 3000.

After changing the frontend, rebuild the export and commit it:

```sh
just --justfile codjent/justfile frontend
git add codjent/frontend/out
```

For a single-process run with a freshly built embedded UI:

```sh
just --justfile codjent/justfile web
```

Open <http://127.0.0.1:8787>. The backend serves the embedded static files and
the API from the same origin. Pass `--frontend-dir <dir>` to serve a different
build from disk, or `--no-frontend` to run the API only. Set
`NEXT_PUBLIC_CODJENT_API_URL` before `pnpm build` to point the UI at a
different API origin.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `CODJENT_ADDR` | `127.0.0.1:8787` | HTTP listen address |
| `CODJENT_DATA_DIR` | OS data dir | SQLite directory |
| `CODJENT_WORKSPACE` | current directory | Agent workspace |
| `CODJENT_PROVIDER` | first runnable provider | Default provider ID for new threads |
| `CODJENT_MODEL` | provider default | Default model ID for new threads |
| `CODJENT_GOOGLE_MODELS` | unset | Google model IDs used when seeding a Google provider on first run |
| `CODJENT_ACCESS_MODE` | `ask` | `ask` or `full` |
| `CODJENT_MAX_STEPS` | `20` | ReAct step limit per run |
| `CODJENT_ALLOWED_ORIGINS` | localhost:3000 origins | Browser CORS allowlist |
| `CODJENT_FRONTEND_DIR` | unset | Serve a frontend directory instead of the embedded build |
| `CODJENT_NO_FRONTEND` | `false` | Disable frontend serving (API only) |

The default SQLite location follows OS conventions:

- Linux: `$XDG_DATA_HOME/codjent` or `~/.local/share/codjent`
- macOS: `~/Library/Application Support/codjent`
- Windows: `%LOCALAPPDATA%\codjent`

The database file is created with `0600` permissions and WAL mode. Pass
`--data-dir .local/codjent` for a repository-local database.

## HTTP API

All endpoints are under `/api`.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Health and workspace path |
| `GET` | `/providers` | Runnable providers and their models |
| `GET` | `/settings/providers` | Provider configurations (API keys masked) |
| `POST` | `/settings/providers` | Create a provider configuration |
| `PUT` | `/settings/providers/{id}` | Update a provider configuration |
| `DELETE` | `/settings/providers/{id}` | Delete an unused provider configuration |
| `GET` | `/threads` | List threads, newest first |
| `POST` | `/threads` | Create a thread |
| `GET` | `/threads/{id}` | Thread plus transcript |
| `PATCH` | `/threads/{id}` | Update title/provider/model/access mode |
| `DELETE` | `/threads/{id}` | Delete a thread and its messages |
| `POST` | `/threads/{id}/messages` | Persist a user message and start a run |
| `GET` | `/runs/{id}` | Run status and pending approval |
| `GET` | `/runs/{id}/events` | SSE event stream (`?after=<event id>`) |
| `POST` | `/runs/{id}/approvals/{approvalID}` | Allow or deny a tool call |
| `POST` | `/runs/{id}/cancel` | Cancel an active run |

Provider configurations are only exposed by the default binary, which wires the
dynamic catalog. API keys are never returned. On update, omit `api_key` (or
send an empty string) to keep the stored secret, and set `clear_api_key` to
remove it. A provider cannot be deleted while any thread references it; the API
returns `409 Conflict`.

Create a provider:

```sh
curl -sS http://127.0.0.1:8787/api/settings/providers \
  -H 'content-type: application/json' \
  -d '{"name":"Local","format":"openai-completion","base_url":"http://localhost:11434/v1","default_model":"llama3","models":[{"id":"llama3","name":"Llama 3"}],"headers":[{"name":"x-opencode-session","value":"{{session.id}}","dynamic":true}],"api_key":""}'
```

The four `format` values are `openai-responses`, `openai-completion`,
`anthropic`, and `google`. `base_url` is optional and must use HTTP or HTTPS.

`headers` is an optional array of custom request headers. A static header
(`"dynamic": false`, the default) sends its value verbatim. A dynamic header
(`"dynamic": true`) resolves its value from the current run before every model
call. Supported placeholders are `{{session.id}}` (the conversation/thread ID)
and `{{session.resource_id}}`. For example, the header above sends
`x-opencode-session: <thread-id>` with every request. Header names are
case-insensitive and must be unique within a provider. The Google adapter
cannot override `x-goog-api-key` because its SDK sets that header after request
headers; configure the Google API key through the provider's key field instead.

Create a thread:

```sh
curl -sS http://127.0.0.1:8787/api/threads \
  -H 'content-type: application/json' \
  -d '{"title":"Fix the failing test","provider":"<provider-id>","model":"<model-id>","access_mode":"ask"}'
```

Start a run:

```sh
curl -sS http://127.0.0.1:8787/api/threads/<thread-id>/messages \
  -H 'content-type: application/json' \
  -d '{"content":"Run the tests and fix the failure."}'
```

Attach images by adding an `attachments` array. `data` is standard base64 of
the raw file bytes, without a `data:` prefix:

```sh
curl -sS http://127.0.0.1:8787/api/threads/<thread-id>/messages \
  -H 'content-type: application/json' \
  -d '{
    "content": "What is wrong with this layout?",
    "attachments": [{
      "filename": "screen.png",
      "mime_type": "image/png",
      "data": "<base64>"
    }]
  }'
```

Supported formats are PNG, JPEG, and WebP. A message can contain up to four
images, at most 5 MiB each and 8 MiB total; a thread is capped at 12 MiB of
images. Images are stored in the SQLite transcript and sent to the configured
model provider whenever the conversation is replayed, so only attach files you
are comfortable sharing with that provider. A text-only model will reject the
request at the provider even though the codjent UI accepts the attachment.

Stream events:

```sh
curl -N 'http://127.0.0.1:8787/api/runs/<run-id>/events?after=0'
```

Each SSE `data:` line is one complete event:

```json
{"id":4,"run_id":"run_...","type":"approval_required","data":{"approval":{"id":"apr_...","tool_call_id":"call_...","tool_name":"execute_command","arguments":"{\"command\":\"go test ./...\"}"}}}
```

Resolve an approval:

```sh
curl -sS -X POST \
  http://127.0.0.1:8787/api/runs/<run-id>/approvals/<approval-id> \
  -H 'content-type: application/json' \
  -d '{"allow":true}'
```

Event types are `run_started`, `text_delta`, `thinking_delta`, `tool_call`,
`tool_result`, `approval_required`, `approval_resolved`, `run_completed`,
`run_failed`, and `run_canceled`. Events are retained per run for replay until
the process exits, bounded to 20,000 events.

## Architecture

The backend follows a deep-module layout:

- `internal/app` owns the thread/run lifecycle, approval gate, event log, and
  transcript persistence contract. It is the only package that knows how a
  codjent run is assembled.
- `internal/store/sqlite` is the SQLite implementation of `app.Store` and the
  provider configuration store.
- `internal/provider` is the provider registry seam; `internal/provider/catalog`
  is the SQLite-backed dynamic catalog that validates CRUD input, builds
  adapters for each format, and exposes only runnable providers to `app`.
  `internal/provider/google` adapts gojent's Gemini provider.
- `internal/httpapi` is a thin JSON/SSE adapter over `app.Service`; it also
  serves provider settings CRUD and the exported frontend from
  `--frontend-dir`.
- `frontend` is a static Next.js export. `lib/api.ts` is the browser boundary,
  `hooks/use-codjent.ts` owns thread state and SSE resumption, and
  `components/` renders the T3-inspired interface. The `/settings` route
  manages providers and models.
- `cmd/codjent` wires configuration, storage, providers, HTTP, and static
  frontend serving.

The browser boundary uses an origin allowlist, and the server binds to loopback
by default because full-access mode can execute arbitrary commands. There is no
authentication layer yet; do not expose the listener to an untrusted network.

## Checks

```sh
cd codjent
go test -race ./...
golangci-lint run ./...

cd frontend
pnpm lint
pnpm exec tsc --noEmit
pnpm build
```
