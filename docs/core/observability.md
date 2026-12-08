---
title: Observability
description: Observe run lifecycle events with agent.Sink, trace execution with context-propagating agent.Tracer hooks, and wrap seams for custom metrics.
section: core
order: 7
pkg: core/agent
---

`agent.Sink` and `agent.SinkFunc` receive every execution lifecycle event for a run without altering control flow. Unlike `agent.Policy`, sinks are strictly observational; a panicking sink is recovered by the runtime and cannot disrupt execution or block other sinks.

## Attach a Sink to a run

Pass `agent.WithSink` (or set `RunOptions.Sink`) on `Generate` or `Stream` to observe text deltas, tool invocations, step boundaries, and terminal errors:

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
	assistant, err := agent.New(agent.Config{
		Name:  "assistant",
		Model: mockllm.New("Repository summary ready."),
	})
	if err != nil {
		log.Fatal(err)
	}

	sink := agent.SinkFunc(func(event agent.Event) {
		switch event := event.(type) {
		case agent.TextDelta:
			fmt.Print(event.Text)
		case agent.ToolStart:
			log.Printf("tool %s: %s", event.Call.Name, event.Call.Arguments)
		case agent.ToolEnd:
			log.Printf("tool %s finished with error: %v", event.Call.Name, event.Err)
		}
	})

	response, err := assistant.Generate(context.Background(), "Summarize this repository.",
		agent.WithSink(sink),
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\nTotal tokens: %d\n", response.Usage.TotalTokens)
}
```

## Runtime event lifecycle

Every run emits typed values implementing the sealed `agent.Event` interface:

| Event | When emitted |
| --- | --- |
| `RunStart` | Once at the start of a run (`RunID`, `Agent`, `Session`, `At`). |
| `StepStart` | Before each model call (`Step`). |
| `MessageStart` | Before streamed assistant output for a step. |
| `TextDelta` | Text fragment (`Step`, `Index`, `Text`, `Replace`). |
| `ThinkingDelta` | Reasoning fragment (`Step`, `Index`, `Text`, `Replace`). |
| `ToolCallDelta` | Streamed tool-call fragment (`ID`, `Name`, `Arguments`). |
| `MessageEnd` | Completed assistant `*llm.Message` for a step. |
| `ToolStart` | Before a tool call is evaluated (`Call`, `Spec`). |
| `ToolUpdate` | Reserved for tools/schedulers reporting progress (not emitted by default runner). |
| `ToolEnd` | Paired **once for every `ToolStart`**, including denied, failed, or policy-aborted calls. |
| `StepEnd` | After a step's model call and tool executions (`Usage`, `Err`). |
| `RunEnd` | Always the final event (`Response`, `Err`); `Response` may be non-nil on budget limits. |

Sinks must not block indefinitely in `Emit`; forward to a buffered channel or asynchronous queue when doing slow I/O. Because the runner isolates panics per sink, a panicking user sink never stops the internal `Run.Events()` stream from receiving `RunEnd`.

In `StepEnd.Usage` (one model call) and `Response.Usage` (accumulated across steps), `CachedTokens` (cache reads) and `CacheWriteTokens` (cache writes) are reported as subsets of `PromptTokens` without being double-counted into `PromptTokens` or `TotalTokens`.

## Trace execution with agent.Tracer

`agent.Tracer` (and the function-field adapter `agent.TracerHooks`) provides a standard-library-only, context-propagating instrumentation seam around each run, model attempt (including retries and streaming), and local tool call (covering completed, error, denied, terminated, unknown, and budget-exceeded outcomes). Attach a tracer as an agent default via `agent.Config.Tracer` or per run via `agent.WithTracer`:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/providers/mockllm"
)

type traceKey struct{}

func main() {
	tracer := agent.TracerHooks{
		OnStartRun: func(ctx context.Context, info agent.RunTraceStart) (context.Context, func(agent.RunTraceEnd)) {
			ctx = context.WithValue(ctx, traceKey{}, info.RunID)
			return ctx, func(end agent.RunTraceEnd) {
				fmt.Printf("run=%s err=%v\n", info.RunID, end.Err)
			}
		},
		OnStartModel: func(ctx context.Context, info agent.ModelTraceStart) (context.Context, func(agent.ModelTraceEnd)) {
			return ctx, func(end agent.ModelTraceEnd) {
				fmt.Printf("model=%s attempt=%d streaming=%v\n", info.Model, info.Attempt, info.Streaming)
			}
		},
	}

	assistant, err := agent.New(agent.Config{
		Name:   "assistant",
		Model:  mockllm.New("Traced response."),
		Tracer: tracer,
	})
	if err != nil {
		log.Fatal(err)
	}

	response, err := assistant.Generate(context.Background(), "Hello")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(response.Text)
}
```

Returned contexts propagate into downstream `llm.Model`, `tool.Tool`, `session.Store`, and nested subagent calls. Like `Sink`, tracer callbacks are panic-isolated and returning a `nil` context retains the prior valid context without disrupting execution. Nested subagents inherit the parent's `Tracer` unless overridden with `agent.WithTracer` or disabled with `agent.WithDisableTracerInheritance(true)`.

For turnkey OpenTelemetry GenAI Semantic Conventions instrumentation (`invoke_agent`, `chat`, and `execute_tool` spans, token/duration/TTFT histograms, and `telemetry.WrapStore`), use the [`telemetry`](/docs/modules/telemetry) module.

## Wrapping seams for metrics

Policies decide, sinks observe events, and tracers propagate execution scopes via `context.Context`. For persistence latency histograms or custom provider metrics, you can also wrap `llm.Model`, `tool.Tool`, or `session.Store` directly—see [Extending Gojent](/docs/guides/extending) for a concrete wrapper pattern and [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/core/agent#Event) for all event and trace types.
