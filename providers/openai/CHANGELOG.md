# Changelog

All notable changes to the Gojent OpenAI provider module are documented here.
The root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

### Added

- Set `ChatCompletionConfig.UseMaxCompletionTokens` to `true` to send
  `Request.MaxTokens` as `max_completion_tokens` in `Generate` and `Stream`.
  The default remains `max_tokens` for compatibility with existing gateways.

## [0.2.1] - 2026-12-31

### Fixed

- Classify OpenAI API error codes (including `context_length_exceeded`) and
  HTTP 400 / stream context-window overflow messages as
  `llm.KindContextOverflow`, and populate `llm.Error.RetryAfter` from RFC 9110
  `Retry-After` response headers (delta-seconds and HTTP-date).

## [0.2.0] - 2026-12-08

### Added

- Support `llm.PromptCacheConfig` (`PromptCache` on `Config` and
  `ChatCompletionConfig`, plus per-request `Request.PromptCache` overrides) and
  `EnablePromptCacheKey` endpoint auto-detection (`true` for default/official
  `https://api.openai.com` endpoints, `false` for custom base URLs unless opted
  in), wiring `prompt_cache_key` in both Responses and Chat Completions while
  failing closed with `llm.ErrUnsupported` on explicit TTLs or unsupported
  cache keys.
- Extract non-standard reasoning fields (`reasoning_content` > `reasoning` >
  `reasoning_details`) in Chat Completions streaming and non-streaming responses
  and allow reasoning-only truncated turns.
- Stream live reasoning deltas (`response.reasoning_summary_text.delta`,
  `response.reasoning_summary.delta`, `response.reasoning_text.delta`) in the
  Responses adapter while reconciling final summary and replay metadata on
  completion.
- Forward unknown additive Responses SSE events as `llm.ProviderEvent` instead
  of aborting active streams, while continuing to fail closed on audio output,
  malformed payloads, and post-terminal events.

### Changed

- Accept `ReasoningConfig.IncludeThoughts` in Chat Completions requests instead
  of returning `llm.ErrUnsupported`.

## [0.1.1] - 2026-12-02

### Fixed

- Skip appending `ToolResult.Structured` in both the Responses API and Chat
  Completions converters when a text content part already carries the
  semantically equivalent JSON payload (ignoring whitespace and object key
  order, while preserving 64-bit integer precision), avoiding doubled
  tool-result payloads for typed Gojent tools and MCP tools.

## [0.1.0] - 2026-10-30

### Added

- Initial public release of the OpenAI Responses API and Chat Completions
  adapters with streaming, tool calls, reasoning replay, structured outputs,
  static and dynamic HTTP headers, and canonical `llm.Error` classification.

[Unreleased]: https://github.com/ijaidev/gojent/compare/providers/openai/v0.2.1...HEAD
[0.2.1]: https://github.com/ijaidev/gojent/releases/tag/providers/openai/v0.2.1
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/providers/openai/v0.2.0
[0.1.1]: https://github.com/ijaidev/gojent/releases/tag/providers/openai/v0.1.1
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/providers/openai/v0.1.0
