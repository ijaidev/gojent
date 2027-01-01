# Changelog

All notable changes to the root Gojent module are documented here. Optional
modules (`codjent`, `mcp`, `providers/*`, and `stores/*`) are versioned
independently and keep their own `<module>/CHANGELOG.md`.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

## [0.8.0] - 2026-12-31

### Added

- `providers/mockllm`: add `mockllm.Turn`, `mockllm.WithTurns`, and
  `(*mockllm.Model).SetTurns` for declarative multi-turn, tool-call,
  per-turn usage/finish-reason, and error scripting across both `Generate`
  and `Stream`, with deep-cloned tool-call inputs and replayable `Reset()`.

### Fixed

- `tools/web`: clone `FetchConfig.DefaultHeader` in `NewWebFetchTool` so
  later mutations of the caller's map cannot affect or race with `web_fetch`,
  reject URLs without an `http`/`https` scheme or host and negative
  `timeout_seconds` with `tool.ErrInvalidInput`, and cap `timeout_seconds`
  at 300.

- `tools/exec`: normalize `Config.BaseDir` and enforce symlink-resolved
  working-directory containment in foreground `NewExecuteCommandTool`,
  returning `exec.ErrWorkingDirOutsideBase` for escaping paths while preserving
  unsandboxed behavior when `BaseDir` is empty.
- `core/tool`: support `[]map[string]any` combinator slices in `tool.Validate` and deep-clone `[]map[string]any`, nested `[]any`, and `[]string` in `cloneSchemaMap`.
- `core/agent`: enforce fail-closed capability checks for non-level
  `llm.ReasoningConfig` (`BudgetTokens > 0`, `IncludeThoughts: true`),
  `*llm.FilePart` inside `*llm.ToolResultPart`, and mixed-case MIME types.
- `tools/fs`: reject empty `old_string` in `edit_file` with `tool.ErrInvalidInput`
  (enforced with `minLength: 1` in the parameter schema and before file access).
- `tools/web`, `tools/exec`: set `ReadOnly: true, OpenWorld: true` annotations on
  `web_fetch` and `web_search`, and set `Destructive: true, OpenWorld: true` with
  `tool.ExecutionSequential` on foreground `execute_command`.
- `providers/mockllm`: attach configured provider metadata only to the first
  streamed part and return metadata encoding errors from `Stream` consistently
  with `Generate`.

## [0.7.0] - 2026-12-12

### Added

- `tool.WithCallID` and `tool.CallIDFromContext` in `core/tool`, populated
  automatically by `BaseTool.Execute` and `core/agent` tool execution so typed
  tools and raw `tool.Tool` implementations (such as MCP tools) can read the
  active tool call ID from `ctx`.
- `task.Tracker.List` and `task.Status.Valid` in `tools/task` for safe
  programmatic task snapshots and status validation.

### Fixed

- `tools/task`: reject unrecognized task statuses in `task_update` and
  `task_list`, schedule `task_create`/`task_list`/`task_update` sequentially
  (`tool.ExecutionSequential`), and mark `task_list` with
  `tool.Annotations{ReadOnly: true}`.

## [0.6.0] - 2026-12-10

### Added

- Opt-in context compaction seam in `core/agent`:
  - `agent.Compactor`, `agent.CompactorFunc`, `agent.CompactionTrigger`
    (`CompactionProactive`, `CompactionReactive`), `agent.CompactionRequest`,
    and `agent.CompactionResult`.
  - `agent.Config.Compactor`, `agent.RunOptions.Compactor`, and
    `agent.WithCompactor` (run options override agent defaults; never
    implicitly inherited across subagent boundaries).
  - Proactive pre-step compaction updating only the runner's active in-memory
    conversation (leaving raw `session.Store` appends untouched), single-attempt
    reactive recovery on `llm.KindContextOverflow` before visible streamed
    output, fail-closed transcript validation (`llm.ValidateTranscript` and
    unresolved trailing tool calls), paired `agent.CompactionStart` /
    `agent.CompactionEnd` sink events, and compaction token usage roll-up into
    `Response.Usage` and active (including shared parent-child) budgets.
- Standard-library-only `compaction` package in the root module:
  - Turn-boundary primitives (`compaction.Turn`, `compaction.SplitSystemPrefix`,
    `compaction.SplitTurns`, `compaction.JoinTurns`) and deterministic token
    estimation (`compaction.TokenEstimator`, `compaction.TokenEstimatorFunc`,
    `compaction.DefaultTokenEstimator`, `compaction.EstimateTokens`,
    `compaction.EstimateMessageTokens`) preserving tool-call/tool-result pairing
    and provider replay metadata.
  - `compaction.ToolPruner` (`NewToolPruner`, `ToolPrunerConfig`,
    `PrunedToolResult`) for prompt-cache-safe high/low-watermark tool-output
    pruning with protected recent tails, idempotent placeholders, and
    `ToolStatusInputRequired` preservation.
  - `compaction.SlidingWindow` (`NewSlidingWindow`, `SlidingWindowConfig`) for
    turn- and token-bounded trimming that preserves leading system/developer
    instructions and whole turns.
  - `compaction.Summarizer` (`NewSummarizer`, `SummarizerConfig`) for
    pluggable-model LLM summarization of older turns with bounded transcript
    windowing, untrusted-transcript prompt-injection mitigation framing,
    response validation, and usage reporting.
  - `compaction.Chain` (`NewChain`, `ChainConfig`) for ordered multi-stage
    compaction with `TargetTokens` / `TargetFraction` short-circuiting and
    usage aggregation.
  - Non-destructive cross-run checkpointing over any `session.Store` via
    `compaction.Checkpoint`, `compaction.CheckpointStore`,
    `compaction.MemoryCheckpointStore` (`NewMemoryCheckpointStore`),
    `compaction.Store` (`WrapStore`), and `compaction.CheckpointingCompactor`
    (`Store.Compactor`, `NewCheckpointingCompactor`), with tenant isolation
    (`ID` + `ResourceID`), `PrefixHash` staleness protection, and atomic
    post-compaction persistence.

## [0.5.0] - 2026-12-08

### Added

- Context-propagating instrumentation seam in `core/agent`:
  - `agent.Tracer`, `agent.TracerHooks`, `agent.ToolTraceOutcome`, and lifecycle
    start/end structs (`RunTraceStart`/`RunTraceEnd`,
    `ModelTraceStart`/`ModelTraceEnd` with streaming `FirstTokenAt`, and
    `ToolTraceStart`/`ToolTraceEnd`).
  - `agent.Config.Tracer`, `agent.RunOptions.Tracer`, `agent.WithTracer`,
    `agent.RunOptions.DisableTracerInheritance`,
    `agent.WithDisableTracerInheritance`, and `DisableTracerInheritance` on
    `agent.AsToolConfig` and `agent.TypedSubagentConfig`.
  - Panic-isolated, nil-context-safe lifecycle hooks around runs, per-attempt
    model calls/streams, and local tool calls (including policy-denied,
    terminated, unknown, and budget-exceeded outcomes), propagating contexts
    into models, tools, session stores, and inherited nested subagents without
    altering zero-tracer behavior or subagent timeout exemptions.

## [0.4.0] - 2026-12-08

### Added

- Provider-neutral prompt caching contract in `core/llm`:
  - `llm.CacheTTL` (`CacheTTLDefault`, `CacheTTL5m`, `CacheTTL1h`),
    `llm.PromptCacheConfig` (`Enabled`, `TTL`, `Key`, `Validate`, `Clone`,
    `Active`), and `llm.Request.PromptCache` (`prompt_cache,omitempty`).
  - `llm.Features` prompt-caching capability fields (`PromptCaching` of type
    `llm.CacheMode`, `PromptCacheTTL`, and `PromptCacheKey`) and
    `llm.Usage.CacheWriteTokens` (`cache_write_tokens,omitempty`, reported
    alongside `CachedTokens` as subsets of `PromptTokens` without
    double-counting into `PromptTokens` or `TotalTokens`).
- Opt-in prompt caching configuration, capability gating, and usage roll-up in
  `core/agent`:
  - `Config.PromptCache`, `RunOptions.PromptCache`, and
    `WithPromptCache(llm.PromptCacheConfig)` (zero-value off; run options
    override agent defaults including explicit disable via
    `&llm.PromptCacheConfig{Enabled: false}`; never implicitly inherited across
    subagent boundaries).
  - Pre-flight capability checks returning `llm.ErrUnsupported` when
    `Info().Features` cannot honor caching, `TTL`, or `Key`, plus cross-step
    and parent-child budget roll-up for `CachedTokens` and `CacheWriteTokens`.
- `providers/mockllm`: `DefaultFeatures()` now advertises prompt caching
  support (`CacheModeAutomatic`, `PromptCacheTTL: true`, `PromptCacheKey: true`).
- Bounded parallel tool execution in `core/agent`: contiguous
  `tool.ExecutionParallel` calls in the same assistant step run concurrently
  up to `Config.MaxParallelTools` / `RunOptions.MaxParallelTools`
  (`WithMaxParallelTools`, `DefaultMaxParallelTools = 8`), while
  `tool.ExecutionSequential` calls act as ordering barriers and all tool results
  are recorded in exact original call order.
- Structured subagent contracts and delegation hardening in `core/agent`:
  - `AsTypedTool[In, Out]` with `TypedSubagentConfig` for schema-validated input
    and `WithOutputSchema[Out]`-enforced structured child outputs.
  - `RunAncestry`, `AncestryFromContext`, `CallIDFromContext`,
    `DefaultMaxSubagentDepth` (`4`), `ErrMaxDepthExceeded`, and depth controls
    (`Config.MaxSubagentDepth`, `RunOptions.MaxSubagentDepth`,
    `WithMaxSubagentDepth`, and `AsToolConfig.MaxDepth`).
  - Shared parent-child token and tool-call budget enforcement and usage
    roll-up (with `IsolateBudget` / `WithIsolateBudget` to opt out).
  - Fail-closed parent-child `Policy` and `Approver` inheritance (with
    `DisablePolicyInheritance` / `WithDisablePolicyInheritance` to opt out).
  - Live child event forwarding wrapped as `agent.SubagentEvent` (with
    `DisableEventForwarding` / `WithDisableEventForwarding` to opt out).
  - `WithoutDefaultToolTimeout` to exempt long-running orchestration and
    subagent tools from `DefaultToolTimeout` while preserving enclosing
    `Budget.MaxDuration` and context cancellation.
  - `AsToolConfig.FormatResult` to customize output formatting from the full
    `*agent.Response` and compact `SubagentResult`.
- Managed subagent lifecycle package `tools/subagent` and bundle constructor
  `tools.NewSubagentTools`:
  - Registered `Profile` definitions, `ManagerConfig` limits/hooks, and six
    lifecycle tools (`subagent_spawn`, `subagent_send`, `subagent_wait`,
    `subagent_status`, `subagent_cancel`, and `subagent_cleanup`).
  - Synchronous runs, immediate `background: true`, and `wait_seconds` /
    `DefaultForegroundWait` foreground-to-background timeout promotion.
  - Multi-turn conversation resume via `subagent_send`, bounded `any`/`all`
    waits via `subagent_wait`, recursive cascading cancellation via
    `subagent_cancel` and `Tools.Close`, and ordered `Observer` lifecycle events.
  - Git worktree isolation via `GitWorktreeProvider` (`WorkspaceWorktree`,
    dirty/ahead inspection, and `subagent_cleanup`).
  - Opt-in capability-attenuated runtime definitions (`DynamicConfig`,
    `Manager.Define`, and `subagent_define`) enforcing tool allowlists, profile
    caps, worktree/nesting permissions, budget ceilings, and ceiling policies.

### Fixed

- `core/agent` now streams `ThinkingDelta` from summary-only `*llm.ReasoningPart`
  entries (matching non-streaming response assembly), streams live model
  refusals (`*llm.RefusalPart` / `PartTypeRefusal`) through `agent.TextDelta`
  while preserving canonical refusal parts and `FinishReasonContentFilter`, and
  guards model retries so a stream never retries after emitting visible content
  deltas.

### Changed

- **Breaking (pre-1.0):** `Agent.AsTool` and `Agent.AsToolWith` now return a
  compact `agent.SubagentResult` in `tool.Result.Data` (alongside the child's
  final text) by default instead of returning `*agent.Response` with the full
  child message transcript, avoiding quadratic context growth across
  delegation chains. Use `AsToolConfig.FormatResult` when a caller needs to
  inspect `*agent.Response` directly.
- `Agent.AsTool`, `Agent.AsToolWith`, `agent.AsTypedTool`, `subagent_spawn`,
  `subagent_send`, and `subagent_wait` are automatically wrapped with
  `agent.WithoutDefaultToolTimeout`.

## [0.3.0] - 2026-12-02

### Added

- `fs.Config.AdditionalDirs` gives filesystem tools a primary `BaseDir` plus
  extra allowed roots. Relative paths still resolve against `BaseDir`, and all
  access is checked after symlink resolution against every configured root,
  including when `BaseDir` is empty.
- `glob_files` and `grep_files` filesystem tools: bounded, standard-library-only
  file-name and content search with recursive `**` patterns, glob filters,
  literal or regular-expression queries, case-insensitive matching, binary and
  oversized-file skipping, and truncation indicators. `StandardFilesystemTools`
  still returns the original four tools.
- `exec.ManagerConfig.AdditionalDirs` for symlink-safe working-directory
  containment across multiple roots, including without a `BaseDir`.
- `exec.ManagerConfig.Observer` for live managed-process start, stdout/stderr
  output, and exit events, with copied output chunks and recovered observer
  panics.

### Changed

- Filesystem tool annotations now match their side effects: `read_file`,
  `list_files`, `glob_files`, and `grep_files` are read-only and idempotent;
  `write_file` and `edit_file` are destructive.

## [0.2.0] - 2026-11-11

### Added

- Managed background process tools in `tools/exec`: `process_status`,
  `read_process_output`, `wait_process`, and `kill_process`, plus foreground
  auto-promotion and an explicit `background` input on the managed
  `execute_command` tool.
- `tools.NewExecTools`, which returns the managed exec tool set and a manager
  that must be closed to stop running processes. `StandardExecTools` remains
  the foreground-only convenience API.

## [0.1.0] - 2026-10-30

### Added

- Initial public release of the root module: the agent runtime, canonical LLM
  contracts, typed tools, the session store contract, ready-made tools, and the
  deterministic mock provider.

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.8.0...HEAD
[0.8.0]: https://github.com/ijaidev/gojent/releases/tag/v0.8.0
[0.7.0]: https://github.com/ijaidev/gojent/releases/tag/v0.7.0
[0.6.0]: https://github.com/ijaidev/gojent/releases/tag/v0.6.0
[0.5.0]: https://github.com/ijaidev/gojent/releases/tag/v0.5.0
[0.4.0]: https://github.com/ijaidev/gojent/releases/tag/v0.4.0
[0.3.0]: https://github.com/ijaidev/gojent/releases/tag/v0.3.0
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/v0.2.0
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/v0.1.0
