---
title: Model Providers
description: Connect Google Gemini, OpenAI Responses and Chat Completions, Anthropic Messages, or mockllm behind the uniform llm.Model contract.
section: modules
order: 2
pkg: core/llm
---

Gojent ships provider adapters in isolated child Go modules so vendor SDK dependencies stay out of the root module. Every adapter implements `llm.Model` and `llm.Streamer`, reports capabilities through `llm.Info`, classifies failures as `*llm.Error` with `llm.Kind`, and rejects unsupported options with `llm.ErrUnsupported`.

## Available providers

| Provider | Module | Constructor | Default Env Credentials |
| --- | --- | --- | --- |
| Google Gemini | `providers/google` | `google.New` | `GEMINI_API_KEY` or `GOOGLE_API_KEY` |
| OpenAI Responses | `providers/openai` | `openai.New` | `OPENAI_API_KEY` |
| OpenAI Chat Completions | `providers/openai` | `openai.NewChatCompletion` | `OPENAI_API_KEY` |
| Anthropic Messages | `providers/anthropic` | `anthropic.New` | `ANTHROPIC_API_KEY` |
| Deterministic mock | `providers/mockllm` | `mockllm.New` | None (root module) |

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/anthropic"
	"github.com/ijaidev/gojent/providers/google"
	"github.com/ijaidev/gojent/providers/openai"
)

func main() {
	ctx := context.Background()

	gemini, err := google.New(ctx, google.Config{
		Model:  "gemini-2.5-flash",
		APIKey: os.Getenv("GEMINI_API_KEY"),
	})
	if err != nil {
		log.Fatal(err)
	}

	gpt, err := openai.New(ctx, openai.Config{
		Model:  "gpt-5",
		APIKey: os.Getenv("OPENAI_API_KEY"),
	})
	if err != nil {
		log.Fatal(err)
	}

	claude, err := anthropic.New(ctx, anthropic.Config{
		Model:  "claude-sonnet-4-5",
		APIKey: os.Getenv("ANTHROPIC_API_KEY"),
	})
	if err != nil {
		log.Fatal(err)
	}

	models := []llm.Model{gemini, gpt, claude}
	for _, m := range models {
		fmt.Println(m.Info().Provider, m.ModelID())
	}
}
```

## Inspect requests with the mock provider

Use `mockllm.New` to test what an agent sends to the model without credentials or network access. `LastCall()` returns a copy of the most recent request, or `nil` before the first call. Use `Calls()` if you need the whole history.

The test below checks the latest user message, then resets the mock. `Reset()` clears the recorded calls and rewinds the scripted responses.

```go
package example

import (
	"testing"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func TestMockRequests(t *testing.T) {
	model := mockllm.New("first reply", "second reply")
	assistant, err := agent.New(agent.Config{Name: "test-agent", Model: model})
	if err != nil {
		t.Fatal(err)
	}

	const prompt = "Report the test signal."
	generate := func(want string) {
		t.Helper()
		resp, err := assistant.Generate(t.Context(), prompt)
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Text; got != want {
			t.Fatalf("reply = %q, want %q", got, want)
		}
	}

	generate("first reply")
	if got := model.CallCount(); got != 1 {
		t.Fatalf("call count = %d, want 1", got)
	}
	req := model.LastCall()
	if req == nil || len(req.Messages) == 0 {
		t.Fatal("expected a recorded request with messages")
	}
	msg := req.Messages[len(req.Messages)-1]
	if msg.Role != llm.RoleUser || msg.Text() != prompt {
		t.Fatalf("last message = (%s, %q), want (user, %q)", msg.Role, msg.Text(), prompt)
	}

	generate("second reply")
	model.Reset()
	if model.CallCount() != 0 || model.LastCall() != nil {
		t.Fatal("reset did not clear the request history")
	}
	generate("first reply")
}
```

### Script multi-turn tool calls and error recovery

Use `mockllm.WithTurns` (or `(*mockllm.Model).SetTurns`) with `mockllm.Turn` values to script multi-step loops without writing custom stream handlers. Each `Generate` or `Stream` call advances to the next turn, repeats the final turn once exhausted, and records the request in `Calls()` even when `Turn.Err` is non-nil. `Reset()` clears call history and rewinds the script to turn 0 while keeping the configured turns for replay.

```go
package example

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func TestMockScriptedTurns(t *testing.T) {
	type lookupInput struct {
		Key string `json:"key"`
	}
	type lookupOutput struct {
		Value string `json:"value"`
	}

	lookup := tool.MustNew(tool.Config[lookupInput, lookupOutput]{
		ID:          "lookup",
		Description: "Look up a configuration value.",
		Execute: func(_ context.Context, in lookupInput) (lookupOutput, error) {
			return lookupOutput{Value: in.Key + "=ready"}, nil
		},
	})

	model := mockllm.New().ApplyOptions(mockllm.WithTurns(
		mockllm.Turn{Err: &llm.Error{Kind: llm.KindRateLimit, StatusCode: 429}},
		mockllm.Turn{
			ToolCalls: []llm.ToolCall{{
				CallID: "call-1",
				Name:   "lookup",
				Input:  json.RawMessage(`{"key":"status"}`),
			}},
		},
		mockllm.Turn{Text: "Service status is ready."},
	))

	assistant, err := agent.New(agent.Config{
		Name:  "ops-agent",
		Model: model,
		Tools: []tool.Tool{lookup},
		Retry: agent.RetryPolicy{
			MaxAttempts:  2,
			InitialDelay: time.Millisecond,
			MaxDelay:     time.Millisecond,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := assistant.Generate(t.Context(), "Check the service status.")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "Service status is ready." {
		t.Fatalf("reply = %q, want %q", resp.Text, "Service status is ready.")
	}
	if got := model.CallCount(); got != 3 {
		t.Fatalf("call count = %d, want 3", got)
	}
}
```

## Headers, dynamic per-call headers, and custom endpoints

Every provider adapter accepts static `Headers` and dynamic `HeaderFunc` on its `Config`:

- **Static `Headers`:** Copied at construction so mutating your `http.Header` map later does not alter the model.
- **Dynamic `HeaderFunc`:** `func(ctx context.Context) (http.Header, error)` runs once per `Generate` or `Stream` call after request validation and before network I/O. Returned values override static `Headers` with the same name, making it safe to inject per-run correlation or session headers derived from `ctx`.
- **Custom base URLs and clients:** `openai.Config` and `openai.ChatCompletionConfig` accept `BaseURL` (for OpenAI-compatible gateways, proxies, or local servers such as Ollama/LM Studio) or a custom `*openai.Client`; `anthropic.Config` accepts `BaseURL` or `*anthropic.Client`; `google.Config` accepts `ClientConfig` (including Vertex AI settings or HTTP options) or a pre-configured `*genai.Client`.

OpenAI Chat Completions sends `llm.Request.MaxTokens` as `max_tokens` by default for compatibility with existing gateways. For models that require `max_completion_tokens`, set `openai.ChatCompletionConfig.UseMaxCompletionTokens` to `true`. The limit then covers both visible output and reasoning tokens in `Generate` and `Stream`.

## Capabilities and error classification

Capabilities are explicit rather than silently ignored:

- **`llm.Info`:** Inspect `model.Info().Features` to check `Streaming`, `Tools`, `ParallelToolCalls`, `StrictJSONSchema`, `Reasoning`, `Vision`, `AudioIn`, `Video`, `Documents`, `PromptCaching`, `PromptCacheTTL`, and `PromptCacheKey` before sending a request.
- **`llm.ErrUnsupported`:** When a request asks for something an adapter cannot honor (for example `StrictJSONSchema` on Anthropic, stop sequences on OpenAI Responses, server-state IDs on stateless adapters, or unsupported prompt-cache TTLs/keys), the adapter returns `llm.ErrUnsupported`.
- **`*llm.Error` and `llm.Kind`:** Provider failures are classified into `KindAuth`, `KindRateLimit`, `KindOverloaded`, `KindInvalid`, `KindContextOverflow`, `KindSafety`, `KindTimeout`, `KindCanceled`, or `KindProvider`. Check `llm.AsError(err)` or `err.Kind` instead of matching vendor error strings; `RetryPolicy` uses `(*llm.Error).Retryable()` automatically.

## Prompt caching

Prompt caching is explicit opt-in (the zero value leaves caching unconfigured). Configure defaults via `agent.Config.PromptCache` or per-call overrides via `agent.RunOptions.PromptCache`, `agent.WithPromptCache(llm.PromptCacheConfig)`, or `llm.Request.PromptCache` (`prompt_cache,omitempty`):

- **`llm.PromptCacheConfig`:** Sets `Enabled`, `TTL` (`llm.CacheTTLDefault`, `llm.CacheTTL5m`, or `llm.CacheTTL1h`), and `Key`, with `Validate()`, `Clone()`, and `Active()` helpers. Run options override agent defaults—including `&llm.PromptCacheConfig{Enabled: false}` to disable explicit Gojent prompt-cache controls (such as Anthropic `cache_control` breakpoints and OpenAI `prompt_cache_key`) for one run, though providers with automatic implicit caching (OpenAI, Google) continue managing server-side automatic caching themselves—and do not implicitly inherit across subagent boundaries.
- **Fail-closed capability checks:** Before calling a model, `core/agent` checks `model.Info().Features` (`PromptCaching` of type `llm.CacheMode`, `PromptCacheTTL`, and `PromptCacheKey`) and returns `llm.ErrUnsupported` if caching, a requested `TTL`, or a `Key` is not supported.
- **Usage accounting:** `llm.Usage.CachedTokens` (cache reads) and `llm.Usage.CacheWriteTokens` (cache writes) are subsets of `PromptTokens` and are never double-counted into `PromptTokens` or `TotalTokens`.

Adapter behavior:

- **Anthropic Messages (`providers/anthropic`):** Advertises `PromptCaching: llm.CacheModeExplicit`, `PromptCacheTTL: true`, and `PromptCacheKey: false`. Accepts `Config.PromptCache` defaults and attaches up to three block-level ephemeral `cache_control` breakpoints (last tool, last system block, and last non-empty, non-reasoning cacheable message block) using default, `5m`, or `1h` TTL, with matching `CacheWriteTokens` and `CachedTokens` reporting in `Generate` and `Stream`.
- **OpenAI Responses & Chat Completions (`providers/openai`):** Advertises `PromptCaching: llm.CacheModeAutomatic`, `PromptCacheTTL: false`, and endpoint-detected `PromptCacheKey` (`true` for the default `https://api.openai.com` endpoint, `false` for custom `BaseURL` or pre-configured `Client` instances unless `EnablePromptCacheKey` is set). Accepts `Config.PromptCache` and `ChatCompletionConfig.PromptCache`, and forwards `prompt_cache_key` in both APIs.
- **Google Gemini (`providers/google`):** Advertises `PromptCaching: llm.CacheModeAutomatic`, `PromptCacheTTL: false`, and `PromptCacheKey: false`. Accepts `Config.PromptCache` defaults for automatic implicit caching and fails closed with `llm.ErrUnsupported` when `TTL` or `Key` is set.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func main() {
	model := mockllm.New("Cached response ready.").ApplyOptions(
		mockllm.WithUsage(llm.Usage{
			PromptTokens:     1200,
			CompletionTokens: 24,
			TotalTokens:      1224,
			CachedTokens:     1000,
			CacheWriteTokens: 200,
		}),
	)

	assistant, err := agent.New(agent.Config{
		Name:        "assistant",
		Model:       model,
		PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m},
	})
	if err != nil {
		log.Fatal(err)
	}

	resp, err := assistant.Generate(
		context.Background(),
		"Summarize the workspace conventions.",
		agent.WithPromptCache(llm.PromptCacheConfig{
			Enabled: true,
			TTL:     llm.CacheTTL1h,
			Key:     "session-1",
		}),
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("read=%d write=%d prompt=%d\n",
		resp.Usage.CachedTokens, resp.Usage.CacheWriteTokens, resp.Usage.PromptTokens)
}
```

## Reasoning and streaming behavior

- **OpenAI Chat Completions (`openai.NewChatCompletion`):** Extracts reasoning from `reasoning_content`, `reasoning`, and `reasoning_details` in both streaming deltas and non-streaming messages into canonical `*llm.ReasoningPart` values, supports truncated reasoning-only turns, and accepts `IncludeThoughts` without failing (while keeping outbound Chat Completions replay reasoning-free).
- **OpenAI Responses (`openai.New`):** Streams reasoning summary and raw reasoning text deltas live while preserving provider item IDs and encrypted reasoning metadata on the final `*llm.ReasoningPart`, and forwards unrecognized additive SSE events as `llm.ProviderEvent` (recognized hosted-tool progress and annotation events such as `response.web_search_call.searching` are ignored because their final output items are recorded verbatim), while still rejecting unsupported output modalities (such as audio), malformed payloads, and post-terminal events.
- **Anthropic Messages (`anthropic.New`):** Ignores `ping` keepalives, forwards `citations_delta` and unrecognized additive SSE events as `llm.ProviderEvent`, preserves unsigned thinking blocks when a turn ends with `max_tokens` or `model_context_window_exceeded`, and omits unsigned thinking blocks from incomplete assistant messages on subsequent replay while still requiring signatures on completed turns.
- **Google Gemini (`google.New`):** Classifies chunks as incremental or cumulative from their text content because Gemini chunks carry no identity beyond position. Incremental chunks are appended without dropping repeated or shorter prefix tokens, while multi-part snapshots and extending cumulative prefixes reconcile with `Replace` deltas (including three-chunk cumulative streams starting from one character such as `"H"`, `"He"`, `"Hel"`). Two inherent 2-chunk ambiguities remain: a two-chunk cumulative stream starting with one character (such as `"A"`, `"AB"`) is appended as incremental, and an unestablished incremental stream whose second chunk starts with a first chunk of at least two non-blank characters (such as `"Hel"`, `"Hello"`) is treated as a cumulative snapshot. Supports `IncludeThoughts: true` without forcing a level or budget.

See [Extending Gojent](/docs/guides/extending) to build and test a custom `llm.Model`, or inspect `core/llm` on [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/core/llm).
