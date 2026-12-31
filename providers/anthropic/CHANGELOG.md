# Changelog

All notable changes to the Gojent Anthropic provider module are documented
here. The root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

### Added

- Support structured output in `Generate` and `Stream` with a non-empty
  `llm.ResponseFormatJSONSchema` schema. The adapter now advertises
  `StrictJSONSchema`. Schemaless `llm.ResponseFormatJSON` still returns
  `llm.ErrUnsupported`.

## [0.2.1] - 2026-12-31

### Fixed

- Classify `invalid_request_error` and HTTP 400 context-window overflow
  messages as `llm.KindContextOverflow`, and populate `llm.Error.RetryAfter`
  from RFC 9110 `Retry-After` response headers (delta-seconds and HTTP-date).

## [0.2.0] - 2026-12-08

### Added

- Support explicit prompt caching via `Config.PromptCache` and
  `Request.PromptCache` (`default`, `5m`, and `1h` TTLs), placing up to three
  block-level `cache_control` breakpoints on the last tool, last system block,
  and last cacheable message content block while failing closed with
  `llm.ErrUnsupported` on cache keys or invalid TTLs.
- Report `Info().Features.PromptCaching` as `llm.CacheModeExplicit` with
  `PromptCacheTTL: true` and `PromptCacheKey: false`.
- Populate `Usage.CacheWriteTokens` from `cache_creation_input_tokens` in both
  `Generate` and `Stream` without double-counting `PromptTokens` or
  `TotalTokens`, preserving cache token counts across partial `message_delta`
  usage updates.

### Changed

- Handle `ping` stream events as no-ops and forward `citations_delta` and
  unrecognized additive stream or delta events as `llm.ProviderEvent` instead
  of aborting the stream with `llm.ErrUnsupported`.

### Fixed

- Preserve unsigned thinking blocks in both `Generate` and `Stream` when the
  stop reason is `max_tokens` or `model_context_window_exceeded`, while still
  requiring thinking signatures on normal completions.

## [0.1.1] - 2026-12-02

### Fixed

- Skip appending an extra `ToolResult.Structured` text block when
  `ToolResult.Content` already carries the semantically equivalent JSON payload
  (ignoring whitespace and object key order, while preserving 64-bit integer
  precision), avoiding doubled tool-result payloads for typed Gojent tools and
  MCP tools.

## [0.1.0] - 2026-10-30

### Added

- Initial public release of the Anthropic Messages API adapter with streaming,
  tool calls, thinking signature replay, hosted tool replay, static and dynamic
  HTTP headers, and canonical `llm.Error` classification.

[Unreleased]: https://github.com/ijaidev/gojent/compare/providers/anthropic/v0.2.1...HEAD
[0.2.1]: https://github.com/ijaidev/gojent/releases/tag/providers/anthropic/v0.2.1
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/providers/anthropic/v0.2.0
[0.1.1]: https://github.com/ijaidev/gojent/releases/tag/providers/anthropic/v0.1.1
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/providers/anthropic/v0.1.0
