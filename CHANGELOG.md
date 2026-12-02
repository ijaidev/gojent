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

[Unreleased]: https://github.com/ijaidev/gojent/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/ijaidev/gojent/releases/tag/v0.3.0
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/v0.2.0
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/v0.1.0
