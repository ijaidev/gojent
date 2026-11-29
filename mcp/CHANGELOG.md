# Changelog

All notable changes to the Gojent MCP client module are documented here. The
root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

### Added

- Client-only MCP support; the module never serves MCP.
- MCP client support over stdio and Streamable HTTP.
- MCP tools exposed as `tool.Tool` values, plus resources, resource templates,
  and prompts through explicit host APIs.
- Elicitation handling, fixed per-server auth headers and hooks, catalog change
  callbacks, explicit reconnect, and bounded connect, catalog, and call
  timeouts.
- Endpoint URL redaction, redirect origin checks, and lifecycle hardening.

[Unreleased]: https://github.com/ijaidev/gojent/compare/mcp/v0.1.0...HEAD
