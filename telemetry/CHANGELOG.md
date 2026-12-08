# Changelog

All notable changes to the Gojent telemetry module are documented here. The
root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

## [0.1.0] - 2026-12-08

### Added

- Initial OpenTelemetry `agent.Tracer` implementation (`New`, `MustNew`, `Tracer`)
  emitting OTel GenAI `invoke_agent`, `chat`, and `execute_tool` spans plus
  `gen_ai.client.operation.duration`, `gen_ai.client.token.usage`, and
  `gen_ai.client.operation.time_to_first_chunk` metrics via
  `semconv/v1.41.0` and `semconv/v1.41.0/genaiconv`.
- Functional options `WithTracerProvider`, `WithMeterProvider`,
  `WithCaptureContent`, `WithMaxContentBytes`, and
  `WithInstrumentationVersion`, defaulting to global OTel providers and
  fail-closed content capture (`false`) with UTF-8 rune-safe truncation
  (`DefaultMaxContentBytes = 4096`).
- `WrapStore` wrapper for `session.Store` emitting `gojent.session.load` and
  `gojent.session.append` child spans while preserving full
  `sessiontest.Run` conformance.

### Compatibility

- Requires Go 1.25.5.
- Requires `github.com/ijaidev/gojent` v0.5.0.
- Uses OpenTelemetry Go `v1.46.0`.

[Unreleased]: https://github.com/ijaidev/gojent/compare/telemetry/v0.1.0...HEAD
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/telemetry/v0.1.0
