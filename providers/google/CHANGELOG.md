# Changelog

All notable changes to the Gojent Google Gen AI provider module are documented
here. The root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

## [0.2.1] - 2026-12-31

### Fixed

- Classify HTTP 413 and HTTP 400 / `INVALID_ARGUMENT` token-limit overflow
  messages as `llm.KindContextOverflow`, and populate `llm.Error.RetryAfter`
  from `google.rpc.RetryInfo` `retryDelay` error details.
- Reject duplicate tool names with `llm.ErrInvalidToolCall`, reject conflicting
  or undeclared named `ToolChoice` configurations with `llm.ErrUnsupported`,
  and reject `ReasoningConfig.BudgetTokens > math.MaxInt32` with
  `llm.ErrUnsupported` before dispatching requests.

## [0.2.0] - 2026-12-08

### Added

- Add `Config.PromptCache` provider default and request-level `PromptCache`
  validation in `convertConfig`, preserving Gemini's automatic implicit caching
  and failing closed with `llm.ErrUnsupported` when unsupported cache `TTL` or
  `Key` options are requested.

### Fixed

- Distinguish incremental text and reasoning chunks from cumulative snapshots in
  `Stream`, preventing legitimate repeated or prefix chunks from being dropped.

## [0.1.1] - 2026-12-02

### Fixed

- Omit `ToolResult.Content` text parts from Gemini's `functionResponse`
  `"output"` field when they carry the semantically equivalent JSON payload
  already expanded from `ToolResult.Structured` (ignoring whitespace and object
  key order, while preserving non-duplicate prose, error details, and 64-bit
  integer precision).

## [0.1.0] - 2026-10-30

### Added

- Initial public release of the Google Gen AI (Gemini) adapter with streaming,
  tool calls, thought signature replay, multimodal inputs, structured outputs,
  static and dynamic HTTP headers, and canonical `llm.Error` classification.

[Unreleased]: https://github.com/ijaidev/gojent/compare/providers/google/v0.2.1...HEAD
[0.2.1]: https://github.com/ijaidev/gojent/releases/tag/providers/google/v0.2.1
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/providers/google/v0.2.0
[0.1.1]: https://github.com/ijaidev/gojent/releases/tag/providers/google/v0.1.1
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/providers/google/v0.1.0
