# Gojent

[![Go Reference](https://pkg.go.dev/badge/github.com/ijaidev/gojent.svg)](https://pkg.go.dev/github.com/ijaidev/gojent)
[![CI](https://github.com/ijaidev/gojent/actions/workflows/ci.yml/badge.svg)](https://github.com/ijaidev/gojent/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

**A small, strongly typed agent runtime for Go.**

Gojent gives you one streaming-first execution loop, typed tools,
provider-neutral messages, and a minimal persistence contract. There is no
workflow engine and no hidden state: an agent is a Go value, a run is a method
call, and composition is ordinary Go code.

- **Small core.** Four packages: `agent`, `llm`, `tool`, and `session`.
  Zero third-party dependencies in the root module.
- **Typed tools.** Tool input and output are Go types. JSON Schema is generated
  and validated before your handler runs.
- **Streaming first.** `Generate` and `Stream` are adapters over the same loop.
- **Provider neutral.** OpenAI, Anthropic, and Gemini adapters live in separate
  modules behind one `llm.Model` interface.
- **No framework lock-in.** Policies, stores, observability, and providers are
  small interfaces you can implement yourself.

Full documentation lives at **[gojent.com/docs](https://gojent.com/docs)** (canonical Markdown sources in [`docs/`](docs)).

## Install

Go 1.25.5 or newer is required.

> **Beta (`v0.x`):** Gojent is pre-`v1.0.0`; minor releases may include breaking changes. Pin explicit versions in `go.mod` and check [`CHANGELOG.md`](CHANGELOG.md) when upgrading.

```bash
go get github.com/ijaidev/gojent@latest
```

Optional providers, durable stores, the MCP client, and OpenTelemetry instrumentation are separate modules:

```bash
go get github.com/ijaidev/gojent/providers/anthropic
go get github.com/ijaidev/gojent/providers/google
go get github.com/ijaidev/gojent/providers/openai
go get github.com/ijaidev/gojent/stores/sqlite
go get github.com/ijaidev/gojent/stores/postgres
go get github.com/ijaidev/gojent/mcp
go get github.com/ijaidev/gojent/telemetry
```

## Quickstart

This program needs no API key and no modules beyond the root package. It uses
the deterministic mock model that ships with Gojent:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func main() {
	model := mockllm.New("Gojent is a small, typed agent runtime for Go.")

	assistant, err := agent.New(agent.Config{
		Name:         "assistant",
		Instructions: "Answer in one sentence.",
		Model:        model,
	})
	if err != nil {
		log.Fatal(err)
	}

	response, err := assistant.Generate(context.Background(), "What is Gojent?")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(response.Text)
}
```

```text
Gojent is a small, typed agent runtime for Go.
```

Continue with the [Quickstart](https://gojent.com/docs/quickstart) to add typed
tools and a real model provider, or explore runnable programs in [`examples/`](examples).

## Documentation & modules

| Area | Guide | Go Reference |
| --- | --- | --- |
| Getting started & architecture | [Quickstart](https://gojent.com/docs/quickstart) · [Architecture](https://gojent.com/docs/architecture) | [`core/agent`](https://pkg.go.dev/github.com/ijaidev/gojent/core/agent) |
| Core runtime | [Typed Tools](https://gojent.com/docs/core/tools) · [Streaming](https://gojent.com/docs/core/streaming) · [Sessions](https://gojent.com/docs/core/sessions) · [Policies](https://gojent.com/docs/core/policies) · [Structured Output](https://gojent.com/docs/core/structured-output) · [Subagents](https://gojent.com/docs/core/subagents) · [Observability](https://gojent.com/docs/core/observability) · [Context Compaction](https://gojent.com/docs/core/compaction) | [`core/llm`](https://pkg.go.dev/github.com/ijaidev/gojent/core/llm) · [`core/tool`](https://pkg.go.dev/github.com/ijaidev/gojent/core/tool) · [`core/session`](https://pkg.go.dev/github.com/ijaidev/gojent/core/session) |
| Context compaction | [Context Compaction](https://gojent.com/docs/core/compaction) | [`compaction`](https://pkg.go.dev/github.com/ijaidev/gojent/compaction) |
| Ready-made tools | [Ready-Made Tools](https://gojent.com/docs/modules/tools) | [`tools`](https://pkg.go.dev/github.com/ijaidev/gojent/tools) |
| Model providers | [Model Providers](https://gojent.com/docs/modules/providers) | [`google`](https://pkg.go.dev/github.com/ijaidev/gojent/providers/google) · [`openai`](https://pkg.go.dev/github.com/ijaidev/gojent/providers/openai) · [`anthropic`](https://pkg.go.dev/github.com/ijaidev/gojent/providers/anthropic) · [`mockllm`](https://pkg.go.dev/github.com/ijaidev/gojent/providers/mockllm) |
| Durable session stores | [Session Stores](https://gojent.com/docs/modules/stores) | [`stores/sqlite`](https://pkg.go.dev/github.com/ijaidev/gojent/stores/sqlite) · [`stores/postgres`](https://pkg.go.dev/github.com/ijaidev/gojent/stores/postgres) |
| MCP client | [MCP Client](https://gojent.com/docs/modules/mcp) | [`mcp`](https://pkg.go.dev/github.com/ijaidev/gojent/mcp) |
| Telemetry | [OpenTelemetry](https://gojent.com/docs/modules/telemetry) | [`telemetry`](https://pkg.go.dev/github.com/ijaidev/gojent/telemetry) |
| Extending & development | [Extending Gojent](https://gojent.com/docs/guides/extending) · [Development & Releases](https://gojent.com/docs/guides/development) | [`llmtest`](https://pkg.go.dev/github.com/ijaidev/gojent/core/llm/llmtest) · [`sessiontest`](https://pkg.go.dev/github.com/ijaidev/gojent/core/session/sessiontest) |

## Reference app: codjent

[`codjent`](codjent/README.md) is a sample ACP v2 coding agent (`codjent acp`)
and Bubble Tea provider manager TUI (`codjent`) built on Gojent. **It is a
sample, not a supported product**—see [`codjent/README.md`](codjent/README.md)
and the [Codjent guide](https://gojent.com/docs/modules/codjent) for setup and
configuration.

## Development

Create the local untracked Go workspace once after cloning, then run the full
verification suite:

```bash
just workspace
just check
```

See [`CONTRIBUTING.md`](CONTRIBUTING.md) and
[Development & Releases](https://gojent.com/docs/guides/development) for module
recipes, conformance suites, and release tags.

## License

Apache 2.0. See [LICENSE](LICENSE).
