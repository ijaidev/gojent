---
title: Subagents & Composition
description: Expose any Agent as a typed tool with Agent.AsTool and AsToolWith, and orchestrate multi-agent workflows with ordinary Go code.
section: core
order: 6
pkg: core/agent
---

`Agent.AsTool` and `Agent.AsToolWith` expose an `*agent.Agent` as a standard `tool.Tool` so a parent agent can delegate subtasks through ordinary tool calls. Gojent contains no sequential, parallel, or loop graph DSL—concurrent and multi-step orchestration uses goroutines, channels, and standard Go functions.

## Expose a subagent with AsTool

Calling `researcher.AsTool()` wraps `researcher` into a tool named after `researcher.Name()` (sanitized for tool-name rules) accepting `agent.SubagentInput{Prompt: "..."}`:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func main() {
	researcher, err := agent.New(agent.Config{
		Name:         "researcher",
		Description:  "Finds primary sources",
		Instructions: "Find and cite primary sources.",
		Model:        mockllm.New("Primary source confirmed."),
	})
	if err != nil {
		log.Fatal(err)
	}

	turn := 0
	writerModel := mockllm.New().ApplyOptions(
		mockllm.WithCustomStreamHandler(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			turn++
			if turn == 1 {
				return llm.NewSliceStream(ctx, []llm.StreamEvent{
					llm.MessageStart{Model: "mock-llm"},
					llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{
						CallID: "c1",
						Name:   "researcher",
						Input:  []byte(`{"prompt":"Summarize Gojent's core packages."}`),
					})},
					llm.PartEnd{Index: 0},
					llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonTool},
				}), nil
			}
			return llm.NewSliceStream(ctx, []llm.StreamEvent{
				llm.MessageStart{Model: "mock-llm"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "Article drafted from primary sources."},
				llm.PartEnd{Index: 0},
				llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
			}), nil
		}),
	)

	writer, err := agent.New(agent.Config{
		Name:         "writer",
		Instructions: "Draft an article using the researcher's findings.",
		Model:        writerModel,
		Tools:        []tool.Tool{researcher.AsTool()},
	})
	if err != nil {
		log.Fatal(err)
	}

	resp, err := writer.Generate(context.Background(), "Write a brief note on Gojent.")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(resp.Text)
}
```

## Customize name, description, and RunOptions

Use `Agent.AsToolWith(agent.AsToolConfig{...})` to override the tool name or description or give the subagent its own `RunOptions` (such as a bounded step budget, separate `Store`, or dedicated `Policy`):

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
	researcher, err := agent.New(agent.Config{
		Name:         "researcher",
		Instructions: "Find and cite primary sources.",
		Model:        mockllm.New("Sources gathered."),
	})
	if err != nil {
		log.Fatal(err)
	}

	researchTool := researcher.AsToolWith(agent.AsToolConfig{
		Name:        "research",
		Description: "Research a topic and return sources.",
		Options:     agent.RunOptions{Budget: agent.Budget{MaxSteps: 12}},
	})

	fmt.Println(researchTool.Spec().Name, researchTool.Spec().Description)
	_ = context.Background()
}
```

## Ordinary Go composition

Because an `*agent.Agent` is immutable and safe for concurrent runs, fan-out, pipelines, and conditional branching require no framework primitives—call `Generate` or `Stream` inside standard goroutines, `sync.WaitGroup`, or `errgroup`, and pass the parent `ctx` so cancellation propagates cleanly. See [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/core/agent#Agent.AsTool) for full signatures.
