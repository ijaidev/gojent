# Changelog

All notable changes to the Gojent SQLite session store module are documented
here. The root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

## [0.1.0] - 2026-10-30

### Added

- Initial public release of the SQLite `session.Store` implementation with
  canonical versioned message persistence, atomic `Append`, per-connection
  pragmas, and `sessiontest.Run` conformance coverage.

[Unreleased]: https://github.com/ijaidev/gojent/compare/stores/sqlite/v0.1.0...HEAD
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/stores/sqlite/v0.1.0
