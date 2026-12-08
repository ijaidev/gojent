---
title: OpenTelemetry
description: Instrument Gojent agents and session stores with OpenTelemetry GenAI Semantic Conventions for spans, token usage histograms, and streaming time-to-first-token metrics.
section: modules
order: 5
pkg: telemetry
---

The `telemetry` module (`github.com/ijaidev/gojent/telemetry`) instruments Gojent agents and session stores using OpenTelemetry GenAI Semantic Conventions. It depends strictly on the OpenTelemetry API (`go.opentelemetry.io/otel`, `trace`, and `metric`) without importing concrete SDKs or exporters, leaving provider configuration, sampling, and export pipelines in your application's hands.

## Instrument an agent and session store

Install the module with `go get github.com/ijaidev/gojent/telemetry`. Construct a tracer with `telemetry.New` or `telemetry.MustNew`, attach it via `agent.Config.Tracer` (or per run with `agent.WithTracer`), and wrap any `session.Store` with `telemetry.WrapStore`:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/providers/mockllm"
	"github.com/ijaidev/gojent/telemetry"
)

func main() {
	tr := telemetry.MustNew(
		telemetry.WithInstrumentationVersion("0.1.0"),
		telemetry.WithCaptureContent(false),
		telemetry.WithMaxContentBytes(telemetry.DefaultMaxContentBytes),
	)

	mem := session.NewMemory()
	defer func() { _ = mem.Close() }()
	store := telemetry.WrapStore(mem,
		telemetry.WithInstrumentationVersion("0.1.0"),
	)

	assistant, err := agent.New(agent.Config{
		Name:   "assistant",
		Model:  mockllm.New("Telemetry ready."),
		Tracer: tr,
		Store:  store,
	})
	if err != nil {
		log.Fatal(err)
	}

	response, err := assistant.Generate(context.Background(), "Summarize status.",
		agent.WithSession("session-1", "user-1"),
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(response.Text)
}
```

Use `telemetry.New(opts...)` when you want to handle initialization errors explicitly instead of panicking, or attach a tracer for a single run with `agent.WithTracer(tr)`:

```go
package main

import (
	"context"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/providers/mockllm"
	"github.com/ijaidev/gojent/telemetry"
)

func main() {
	tr, err := telemetry.New(telemetry.WithInstrumentationVersion("0.1.0"))
	if err != nil {
		log.Fatal(err)
	}

	assistant, err := agent.New(agent.Config{
		Name:  "assistant",
		Model: mockllm.New("Per-run trace ready."),
	})
	if err != nil {
		log.Fatal(err)
	}

	if _, err := assistant.Generate(context.Background(), "Ping", agent.WithTracer(tr)); err != nil {
		log.Fatal(err)
	}
}
```

Configure explicit OpenTelemetry providers with `telemetry.WithTracerProvider(tp)` and `telemetry.WithMeterProvider(mp)`. When omitted, `telemetry` resolves the global providers registered on `go.opentelemetry.io/otel`.

## OpenTelemetry GenAI Semantic Conventions

`*telemetry.Tracer` implements `agent.Tracer` to map Gojent execution boundaries onto GenAI spans and metrics:

- **Agent runs (`invoke_agent`):** Wraps each run with agent metadata, run identity, and terminal error status.
- **Model attempts (`chat`):** Wraps every `llm.Model` attempt (including retries and streaming calls) with model identity, request parameters, finish reasons, and token counts.
- **Tool calls (`execute_tool`):** Wraps each local `tool.Tool` execution with tool name, call ID, and outcome (`completed`, `error`, `denied`, `terminated`, `not_found`, or `budget_exceeded`).
- **Session persistence (`telemetry.WrapStore`):** Wraps `Load` and atomic `Append` calls on any `session.Store` in child spans under the active run context.

Recorded metrics follow the GenAI client instrument names:

| Metric | Measurement |
| --- | --- |
| `gen_ai.client.token.usage` | Input, output, cache read/write, and reasoning token histogram per model operation |
| `gen_ai.client.operation.duration` | Operation duration histogram for `invoke_agent`, `chat`, and `execute_tool` |
| `gen_ai.client.operation.time_to_first_chunk` | Streaming time-to-first-token (TTFT) histogram |

### Streaming TTFT and subagent nesting

- **Streaming TTFT:** During `Stream` and `StreamMessages`, `core/agent` captures `FirstTokenAt` on the first streamed model chunk and reports it through `agent.ModelTraceEnd`. `telemetry` uses that timestamp to record `gen_ai.client.operation.time_to_first_chunk` without needing a separate `llm.Model` wrapper.
- **Subagent nesting:** Because `core/agent` propagates each tracer callback's returned `context.Context` into downstream `llm.Model`, `tool.Tool`, `session.Store`, and nested subagent calls—and subagents inherit the parent `Tracer` unless overridden with `agent.WithTracer` or disabled with `agent.WithDisableTracerInheritance(true)`—nested subagent `invoke_agent` spans attach cleanly beneath the parent `execute_tool` span.

## Instrumentation-only posture and fail-closed content capture

- **API-only dependency boundary:** Production code in `telemetry` never imports `go.opentelemetry.io/otel/sdk` or `go.opentelemetry.io/otel/exporters` (enforced statically by `just arch-check`). Configure SDK exporters, processors, and samplers in your application binary and pass the resulting providers with `telemetry.WithTracerProvider` and `telemetry.WithMeterProvider`.
- **Fail-closed content capture:** Prompt text, model completions, tool arguments or results, raw error messages, and tenant `Session.ResourceID` values are **not** recorded in spans by default (`telemetry.WithCaptureContent(false)`). Failed spans record only low-cardinality `error.type` classifications by default. Opt in explicitly with `telemetry.WithCaptureContent(true)` when debugging or in environments permitted to store payloads (serialized as GenAI JSON message arrays with binary media blobs always omitted), and bound attribute size with `telemetry.WithMaxContentBytes(n)` (default `telemetry.DefaultMaxContentBytes`, `4096` bytes).

See [Observability](/docs/core/observability) for Gojent's in-process `agent.Sink` and `agent.Tracer` hooks, and browse the exported API on [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/telemetry).
