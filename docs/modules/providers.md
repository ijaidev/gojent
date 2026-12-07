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

## Headers, dynamic per-call headers, and custom endpoints

Every provider adapter accepts static `Headers` and dynamic `HeaderFunc` on its `Config`:

- **Static `Headers`:** Copied at construction so mutating your `http.Header` map later does not alter the model.
- **Dynamic `HeaderFunc`:** `func(ctx context.Context) (http.Header, error)` runs once per `Generate` or `Stream` call after request validation and before network I/O. Returned values override static `Headers` with the same name, making it safe to inject per-run correlation or session headers derived from `ctx`.
- **Custom base URLs and clients:** `openai.Config` and `openai.ChatCompletionConfig` accept `BaseURL` (for OpenAI-compatible gateways, proxies, or local servers such as Ollama/LM Studio) or a custom `*openai.Client`; `anthropic.Config` accepts `BaseURL` or `*anthropic.Client`; `google.Config` accepts `ClientConfig` (including Vertex AI settings or HTTP options) or a pre-configured `*genai.Client`.

## Capabilities and error classification

Capabilities are explicit rather than silently ignored:

- **`llm.Info`:** Inspect `model.Info().Features` to check `Streaming`, `Tools`, `ParallelToolCalls`, `StrictJSONSchema`, `Reasoning`, `Vision`, `AudioIn`, `Video`, `Documents`, and `PromptCaching` before sending a request.
- **`llm.ErrUnsupported`:** When a request asks for something an adapter cannot honor (for example `StrictJSONSchema` on Anthropic, stop sequences on OpenAI Responses, or server-state IDs on stateless adapters), the adapter returns `llm.ErrUnsupported`.
- **`*llm.Error` and `llm.Kind`:** Provider failures are classified into `KindAuth`, `KindRateLimit`, `KindOverloaded`, `KindInvalid`, `KindContextOverflow`, `KindSafety`, `KindTimeout`, `KindCanceled`, or `KindProvider`. Check `llm.AsError(err)` or `err.Kind` instead of matching vendor error strings; `RetryPolicy` uses `(*llm.Error).Retryable()` automatically.

## Reasoning and streaming behavior

- **OpenAI Chat Completions (`openai.NewChatCompletion`):** Extracts reasoning from `reasoning_content`, `reasoning`, and `reasoning_details` in both streaming deltas and non-streaming messages into canonical `*llm.ReasoningPart` values, supports truncated reasoning-only turns, and accepts `IncludeThoughts` without failing (while keeping outbound Chat Completions replay reasoning-free).
- **OpenAI Responses (`openai.New`):** Streams reasoning summary and raw reasoning text deltas live while preserving provider item IDs and encrypted reasoning metadata on the final `*llm.ReasoningPart`, and forwards unrecognized additive SSE events as `llm.ProviderEvent` (recognized hosted-tool progress and annotation events such as `response.web_search_call.searching` are ignored because their final output items are recorded verbatim), while still rejecting unsupported output modalities (such as audio), malformed payloads, and post-terminal events.
- **Anthropic Messages (`anthropic.New`):** Ignores `ping` keepalives, forwards `citations_delta` and unrecognized additive SSE events as `llm.ProviderEvent`, preserves unsigned thinking blocks when a turn ends with `max_tokens` or `model_context_window_exceeded`, and omits unsigned thinking blocks from incomplete assistant messages on subsequent replay while still requiring signatures on completed turns.
- **Google Gemini (`google.New`):** Classifies chunks as incremental or cumulative from their text content because Gemini chunks carry no identity beyond position. Incremental chunks are appended without dropping repeated or shorter prefix tokens, while multi-part snapshots and extending cumulative prefixes reconcile with `Replace` deltas (including three-chunk cumulative streams starting from one character such as `"H"`, `"He"`, `"Hel"`). Two inherent 2-chunk ambiguities remain: a two-chunk cumulative stream starting with one character (such as `"A"`, `"AB"`) is appended as incremental, and an unestablished incremental stream whose second chunk starts with a first chunk of at least two non-blank characters (such as `"Hel"`, `"Hello"`) is treated as a cumulative snapshot. Supports `IncludeThoughts: true` without forcing a level or budget.

See [Extending Gojent](/docs/guides/extending) to build and test a custom `llm.Model`, or inspect `core/llm` on [pkg.go.dev](https://pkg.go.dev/github.com/ijaidev/gojent/core/llm).
