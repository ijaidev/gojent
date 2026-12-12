---
title: MCP Client
description: Connect stdio and Streamable HTTP Model Context Protocol servers to Gojent agents with allow/deny filtering, AuthHook, elicitation, catalog refresh, and host resources/prompts.
section: modules
order: 4
pkg: mcp
---

The `mcp` module (`github.com/ijaidev/gojent/mcp`) is a client-only adapter that connects Gojent applications to Model Context Protocol (MCP) servers over stdio or Streamable HTTP and exposes their tools as standard `tool.Tool` values. It never serves MCP itself, and your configured `agent.Policy` and `agent.Approver` remain the final authority for every tool call.

## Connect a stdio server and register tools

Install the module with `go get github.com/ijaidev/gojent/mcp`. Configure servers with `mcp.ServerConfig`, connect once with `client.Connect`, inspect `ServerStatus`, and pass `client.Tools()` into `agent.Config.Tools`:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/mcp"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func connectStdioMCP(ctx context.Context) error {
	client := mcp.New()
	defer func() { _ = client.Close() }()

	statuses, err := client.Connect(ctx, []mcp.ServerConfig{{
		Name:         "workspace",
		Command:      "my-mcp-server",
		Args:         []string{"--root", "/workspace"},
		Env:          []string{"WORKSPACE=/workspace"},
		AllowedTools: []string{"read_file", "search"},
		DeniedTools:  []string{"write_file"},
	}})
	if err != nil {
		return err
	}
	for _, status := range statuses {
		if status.Status != mcp.StatusConnected {
			return status.Err
		}
	}

	mcpTools, err := client.Tools()
	if err != nil {
		return err
	}

	assistant, err := agent.New(agent.Config{
		Name:  "mcp-agent",
		Model: mockllm.New("Ready."),
		Tools: mcpTools,
	})
	if err != nil {
		return err
	}
	resp, err := assistant.Generate(ctx, "List workspace files.")
	if err != nil {
		return err
	}
	fmt.Println(resp.Text)
	return nil
}

func main() {
	if err := connectStdioMCP(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

### Naming, filtering, origin lookup, and instructions

- **Minimal child environment:** `Env` is the complete allowlist passed to a stdio child process (plus a small platform minimum); no other host environment variables leak into the subprocess.
- **Tool filtering and collision checks:** `AllowedTools` and `DeniedTools` match the server's declared MCP tool names before normalization (empty `AllowedTools` permits all tools; `DeniedTools` wins over `AllowedTools`). Surviving tools are normalized to `<server>_<tool>` using ASCII normalization, and collisions fail with `mcp.ErrToolNameCollision` before any model call.
- **Exact origin recovery:** `client.ToolOrigin(name)` returns the exact configured `serverName` and raw MCP tool name for any normalized tool in `client.Tools()`, tracking live refreshes and reconnects without string splitting.
- **Server instructions:** `client.Instructions()` exposes each server's initialization instructions to your host application; Gojent never injects untrusted server instructions into an agent's system prompt automatically.
- **Advisory annotations & schema passthrough:** MCP tool annotations map onto advisory `tool.Annotations`, but Gojent's `Policy` and `Approver` remain the final gate. MCP servers validate their own input schemas rather than using Gojent's struct-tag schema subset.

## Streamable HTTP, AuthHook, and SSRF protections

Replace `Command` with `URL` to connect a Streamable HTTP server, optionally adding static `Headers`, a custom `HTTPClient`, or an `AuthHook`:

```go
package main

import (
	"context"
	"log"
	"net/http"

	"github.com/ijaidev/gojent/mcp"
)

type tokenAuth struct{ token string }

func (a tokenAuth) Apply(_ context.Context, req *http.Request) error {
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a tokenAuth) Challenge(_ context.Context, _ *http.Request, _ *http.Response) error {
	return mcp.ErrAuthRequired
}

func connectHTTPMCP(ctx context.Context, apiKey string) (*mcp.Client, []mcp.ServerStatus, error) {
	client := mcp.New()
	statuses, err := client.Connect(ctx, []mcp.ServerConfig{{
		Name:    "remote",
		URL:     "https://mcp.example.com/mcp",
		Headers: map[string]string{"X-API-Key": apiKey},
		Auth:    tokenAuth{token: "secret-token"},
	}})
	if err != nil {
		_ = client.Close()
		return nil, nil, err
	}
	return client, statuses, nil
}

func main() {
	client, statuses, err := connectHTTPMCP(context.Background(), "api-key")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	for _, status := range statuses {
		if status.Status != mcp.StatusConnected {
			log.Fatal(status.Err)
		}
	}
	if _, err := client.Tools(); err != nil {
		log.Fatal(err)
	}
}
```

Security and transport guarantees on HTTP servers:

- **HTTPS and redirect rules:** Plain `http://` is accepted only for loopback hosts. Scheme changes and non-loopback cross-origin redirects are refused before forwarding headers or bodies; loopback-to-loopback redirects remain allowed with credential headers stripped. A custom `HTTPClient` owns its own redirect and SSRF policy.
- **`AuthHook` and credential redaction:** `AuthHook.Apply` runs on every request and `AuthHook.Challenge` handles HTTP `401`/`403` to refresh and retry once; unobtainable credentials report `mcp.StatusAuthRequired`. The adapter never logs or returns header values, and HTTP errors (including `*url.Error`) redact userinfo, query parameters, and fragments while preserving `errors.Is`/`errors.As` inspection.

### OAuth 2.1 (`NewOAuthHook`)

For OAuth 2.1-protected Streamable HTTP servers, `mcp.NewOAuthHook` provides an SDK-free `AuthHook` supporting RFC 9728 Protected Resource Metadata, RFC 8414 Authorization Server Metadata, mandatory PKCE (`S256`), RFC 8707 resource binding, Client ID Metadata Documents (CIMD), pre-registered clients, Dynamic Client Registration (RFC 7591), `ScopeFilter`, `RequestRefreshToken`, RFC 9207 `iss` validation, and optional `OAuthStateStore` persistence:

```go
package main

import (
	"context"
	"errors"
	"log"

	"github.com/ijaidev/gojent/mcp"
)

func connectOAuthMCP(ctx context.Context) error {
	hook, err := mcp.NewOAuthHook(mcp.OAuthConfig{
		DynamicRegistration: &mcp.OAuthDynamicRegistration{
			ClientName:   "my-agent",
			RedirectURIs: []string{"http://127.0.0.1:8765/callback"},
		},
		RequestRefreshToken: true,
		Authorize: func(_ context.Context, req mcp.OAuthAuthorizationRequest) (mcp.OAuthAuthorizationResponse, error) {
			// Direct the user to req.URL and capture the code/state/iss callback.
			_ = req.URL
			return mcp.OAuthAuthorizationResponse{}, errors.New("interactive callback not wired")
		},
	})
	if err != nil {
		return err
	}

	client := mcp.New()
	defer func() { _ = client.Close() }()

	_, err = client.Connect(ctx, []mcp.ServerConfig{{
		Name: "remote-oauth",
		URL:  "https://mcp.example.com/mcp",
		Auth: hook,
	}})
	return err
}

func main() {
	if err := connectOAuthMCP(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

OAuth metadata discovery, registration, token exchange, and refresh requests enforce HTTPS on non-loopback hosts, refuse HTTPS-to-HTTP downgrades and cross-origin `POST` redirects, strip credentials on cross-origin `GET` redirects, apply bounded timeouts and a 1 MiB response-size cap, and never expose tokens, client secrets, authorization codes, or headers in errors.

## Timeouts, result caps, elicitation, and live refresh

- **`Timeouts` and `MaxResultBytes`:** `ServerConfig.Timeouts` bounds `Connect` (default `30s`), `Catalog` (`30s`), and `Call` (`2m`); negative values disable individual deadlines, while the caller's `ctx` remains an upper bound. `MaxResultBytes` (default `mcp.DefaultMaxResultBytes`, 4 MiB) caps combined text, file data, file metadata, and structured payloads delivered to the model, truncating at UTF-8 boundaries and appending `mcp.TruncationMarker`. `isError` responses surface as tool errors.
- **Elicitation (`WithElicitationHandler`, `WithElicitationModes`):** Servers requesting host form or URL input during a tool call invoke your `ElicitationHandler` up to bounded rounds. Omitting `WithElicitationHandler` or passing an empty `WithElicitationModes()` suppresses elicitation capability advertisement during `initialize`, whereas a configured handler advertises both `form` and `url` by default (or only the modes passed to `WithElicitationModes`). At request time, declining, canceling, omitting a handler, or receiving a disabled `form`/`url` mode declines immediately without blocking and surfaces a tool error.
- **Catalog refresh & `Reconnect`:** Register `mcp.WithCatalogChangeHandler` to react to server `tools`, `resources`, or `prompts` list-changed notifications. A running `*agent.Agent` retains the tools it was constructed with; rebuild new agents/runs from `client.Tools()` when notified. Call `client.Reconnect(ctx, serverName)` to replace one server's session cleanly without disrupting other connected servers.

```go
package main

import (
	"log"

	"github.com/ijaidev/gojent/mcp"
)

func main() {
	client := mcp.New(mcp.WithCatalogChangeHandler(func(change mcp.CatalogChange) {
		if change.Err != nil {
			log.Printf("%s %s refresh failed: %v", change.Server, change.Kind, change.Err)
			return
		}
		// Rebuild future runs using client.Tools(), client.Resources(), or client.Prompts().
	}))
	defer func() { _ = client.Close() }()
}
```

## Resources and prompts host APIs

Resources and prompts are **host APIs**, never model tools. Lists follow pagination automatically, `ReadResource` maps payloads to `llm.TextPart` and `llm.FilePart`, and `GetPrompt` returns `llm.Message` slices ready to pass to `(*agent.Agent).GenerateMessages` or `StreamMessages`:

```go
package main

import (
	"context"

	"github.com/ijaidev/gojent/mcp"
)

func loadHostContext(ctx context.Context, client *mcp.Client) error {
	resources, err := client.Resources(ctx, "workspace")
	if err != nil {
		return err
	}
	if len(resources) > 0 {
		contents, err := client.ReadResource(ctx, "workspace", resources[0].URI)
		if err != nil {
			return err
		}
		// contents[*].Part is an llm.TextPart or llm.FilePart.
		_ = contents
	}

	templates, err := client.ResourceTemplates(ctx, "workspace")
	if err != nil {
		return err
	}
	_ = templates

	prompts, err := client.Prompts(ctx, "workspace")
	if err != nil {
		return err
	}
	if len(prompts) > 0 {
		prompt, err := client.GetPrompt(ctx, "workspace", prompts[0].Name,
			map[string]string{"topic": "Go"})
		if err != nil {
			return err
		}
		// Pass prompt.Messages to (*agent.Agent).GenerateMessages.
		_ = prompt
	}
	return nil
}

func main() {
	_ = loadHostContext
}
```

See the runnable demo in [`mcp/examples/stdio`](https://github.com/ijaidev/gojent/tree/main/mcp/examples/stdio) and full Go documentation on [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/mcp).
