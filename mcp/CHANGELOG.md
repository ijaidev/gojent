# Changelog

All notable changes to the Gojent MCP client module are documented here. The
root `CHANGELOG.md` covers only the core module.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Until v1, minor releases may include breaking changes; call them out explicitly.

## [Unreleased]

Changes land here until a release. When cutting a version, move the entries
under a new `## [x.y.z] - YYYY-MM-DD` heading.

## [0.4.0] - 2026-12-12

### Added

- SDK-free OAuth 2.1 `AuthHook` adapter (`NewOAuthHook`, `OAuthConfig`,
  `OAuthState`, `OAuthStateStore`, `OAuthAuthorizer`, `OAuthClientCredentials`,
  `OAuthDynamicRegistration`, `OAuthTokenAuthMethod`) supporting RFC 9728
  Protected Resource Metadata, RFC 8414 Authorization Server Metadata,
  mandatory PKCE (`S256`), RFC 8707 resource binding, Client ID Metadata
  Document / pre-registered / Dynamic Client Registration priority order,
  `ScopeFilter`, `RequestRefreshToken`, RFC 9207 `iss` validation, silent
  token refresh with interactive fallback on revocation, and hardened OAuth
  HTTP transport (HTTPS enforcement, downgrade/redirect protection, timeouts,
  1 MiB response cap, and secret redaction).

### Fixed

- Preserve a clean empty response body (`http.NoBody`) on `AuthHook.Challenge`
  after draining `401`/`403` responses and avoid invoking `AuthHook.Challenge` a
  second time during the same `Connect` dial when a server rejects initial
  capability discovery and the transport falls back to `initialize`.

## [0.3.0] - 2026-12-12

### Added

- `WithElicitationModes` option to restrict which MCP elicitation modes
  (`ElicitationForm`, `ElicitationURL`) the client advertises to servers and
  forwards to `ElicitationHandler`.

### Fixed

- Stop advertising MCP elicitation capabilities when no `ElicitationHandler` is
  configured or when `WithElicitationModes()` disables all modes, declining
  disabled `form` and `url` elicitation modes without invoking the handler
  (unknown elicitation modes continue to return an error).

## [0.2.0] - 2026-12-02

### Added

- `Client.ToolOrigin` returns the exact configured server name and raw MCP
  tool name behind a normalized tool name, following catalog refreshes,
  reconnects, and close.

## [0.1.0] - 2026-11-29

### Added

- Client-only MCP support; the module never serves MCP.
- MCP client support over stdio and Streamable HTTP.
- MCP tools exposed as `tool.Tool` values, plus resources, resource templates,
  and prompts through explicit host APIs.
- Elicitation handling, fixed per-server auth headers and hooks, catalog change
  callbacks, explicit reconnect, and bounded connect, catalog, and call
  timeouts.
- Endpoint URL redaction, redirect origin checks, and lifecycle hardening.

### Compatibility

- Requires Go 1.25.5.
- Requires `github.com/ijaidev/gojent` v0.2.0.

[Unreleased]: https://github.com/ijaidev/gojent/compare/mcp/v0.4.0...HEAD
[0.4.0]: https://github.com/ijaidev/gojent/releases/tag/mcp/v0.4.0
[0.3.0]: https://github.com/ijaidev/gojent/releases/tag/mcp/v0.3.0
[0.2.0]: https://github.com/ijaidev/gojent/releases/tag/mcp/v0.2.0
[0.1.0]: https://github.com/ijaidev/gojent/releases/tag/mcp/v0.1.0
