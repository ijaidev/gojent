package mockllm_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/llm/llmtest"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/providers/mockllm"
)

var (
	_ llm.Model    = (*mockllm.Model)(nil)
	_ llm.Streamer = (*mockllm.Model)(nil)
)

func TestModel_CyclesResponses(t *testing.T) {
	model := mockllm.New("first", "second")
	ctx := context.Background()

	for _, want := range []string{"first", "second", "second"} {
		resp, err := model.Generate(ctx, &llm.Request{Messages: []llm.Message{llm.UserMessage("hi")}})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Message.Text() != want {
			t.Errorf("text = %q, want %q", resp.Message.Text(), want)
		}
		if resp.FinishReason != llm.FinishReasonStop {
			t.Errorf("finish = %q", resp.FinishReason)
		}
		if resp.Status != llm.MessageStatusCompleted {
			t.Errorf("status = %q", resp.Status)
		}
	}
	if model.CallCount() != 3 {
		t.Errorf("CallCount = %d, want 3", model.CallCount())
	}
}

func TestModel_DefaultResponseAndInfo(t *testing.T) {
	model := mockllm.New()
	if model.ModelID() != "mock-llm" {
		t.Errorf("ModelID = %q", model.ModelID())
	}
	resp, err := model.Generate(context.Background(), &llm.Request{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Message.Text() == "" {
		t.Error("expected a default response")
	}

	info := model.Info()
	if info.Provider != "mock" || info.Model != "mock-llm" {
		t.Errorf("info = %+v", info)
	}
	if !info.Features.Streaming || !info.Features.Tools || !info.Features.ParallelToolCalls ||
		info.Features.PromptCaching != llm.CacheModeAutomatic || !info.Features.PromptCacheTTL || !info.Features.PromptCacheKey {
		t.Errorf("features = %+v", info.Features)
	}
	if info.Limits.ContextWindow == 0 || info.Limits.MaxOutput == 0 {
		t.Errorf("limits = %+v", info.Limits)
	}
}

func TestModel_CustomOptions(t *testing.T) {
	usage := llm.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3, CachedTokens: 1, CacheWriteTokens: 1}
	model := mockllm.New("hello").
		ApplyOptions(mockllm.WithModelID("custom"), mockllm.WithUsage(usage))
	if model.ModelID() != "custom" {
		t.Errorf("ModelID = %q", model.ModelID())
	}

	calls := []llm.ToolCall{
		{ItemID: "item-1", CallID: "c1", Name: "lookup", Input: json.RawMessage(`{"q":"go"}`)},
	}
	toolModel := mockllm.New("").ApplyOptions(mockllm.WithToolCalls(calls...), mockllm.WithUsage(usage))
	resp, err := toolModel.Generate(context.Background(), &llm.Request{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.FinishReason != llm.FinishReasonTool {
		t.Errorf("finish = %q", resp.FinishReason)
	}
	got := resp.Message.ToolCalls()
	if len(got) != 1 || got[0].CallID != "c1" || got[0].ItemID != "item-1" {
		t.Errorf("tool calls = %+v", got)
	}
	if got[0].EffectiveKind() != llm.ToolKindFunction {
		t.Errorf("kind = %q", got[0].Kind)
	}
	if resp.Usage.TotalTokens != 3 {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

func TestModel_ReasoningAndProviderMetadata(t *testing.T) {
	model := mockllm.New("answer").ApplyOptions(
		mockllm.WithReasoning("think"),
		mockllm.WithProviderMetadata("mock", map[string]string{"trace": "abc"}),
	)
	resp, err := model.Generate(context.Background(), &llm.Request{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := llmtest.ReasoningText(resp.Message); got != "think" {
		t.Errorf("reasoning = %q", got)
	}
	var metadata map[string]string
	if err := resp.Message.Content[0].Meta().Get("mock", &metadata); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if metadata["trace"] != "abc" {
		t.Errorf("metadata = %+v", metadata)
	}
}

func TestModel_CustomHandlerIsNotDeadlocked(t *testing.T) {
	model := mockllm.New()
	model.ApplyOptions(mockllm.WithCustomHandler(func(_ context.Context, req *llm.Request) (*llm.Response, error) {
		// Calling back into the model must not deadlock.
		_ = model.CallCount()
		return &llm.Response{Message: llm.AssistantMessage("handled")}, nil
	}))

	resp, err := model.Generate(context.Background(), &llm.Request{Messages: []llm.Message{llm.UserMessage("x")}})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Message.Text() != "handled" {
		t.Errorf("text = %q", resp.Message.Text())
	}
	if model.CallCount() != 1 {
		t.Errorf("CallCount = %d", model.CallCount())
	}
}

func TestModel_CustomHandlerError(t *testing.T) {
	sentinel := errors.New("provider down")
	model := mockllm.New().ApplyOptions(mockllm.WithCustomHandler(func(context.Context, *llm.Request) (*llm.Response, error) {
		return nil, sentinel
	}))
	if _, err := model.Generate(context.Background(), &llm.Request{}); !errors.Is(err, sentinel) {
		t.Errorf("err = %v", err)
	}
}

func TestModel_StreamMatchesGenerate(t *testing.T) {
	usage := llm.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3, CachedTokens: 1, CacheWriteTokens: 1}
	model := mockllm.New("hello world").ApplyOptions(mockllm.WithUsage(usage))
	stream, err := model.Stream(context.Background(), &llm.Request{Messages: []llm.Message{llm.UserMessage("hi")}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	resp := llmtest.Collect(t, stream)
	if got := resp.Message.Text(); got != "hello world" {
		t.Errorf("text = %q", got)
	}
	if resp.FinishReason != llm.FinishReasonStop {
		t.Errorf("finish = %q", resp.FinishReason)
	}
	if resp.Usage != usage {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if model.CallCount() != 1 {
		t.Errorf("CallCount = %d", model.CallCount())
	}
}

func TestModel_StreamPreservesText(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"multilingual", "你好 κόσμε café cafe\u0301"},
		{"emoji", "👩‍💻 builds 🚀"},
		{"mixed whitespace", "\t  first  line\r\n\nsecond\t\tline \n"},
		{"whitespace only", " \t\n  "},
		{"unicode and whitespace", "\n東京  🗼\t東京\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := mockllm.New(tc.text)
			stream, err := model.Stream(t.Context(), &llm.Request{})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			resp := llmtest.Collect(t, stream)
			if got := resp.Message.Text(); got != tc.text {
				t.Errorf("text = %q, want %q", got, tc.text)
			}
		})
	}
}

func TestModel_StreamToolCalls(t *testing.T) {
	calls := []llm.ToolCall{
		{CallID: "c1", Name: "lookup", Input: json.RawMessage(`{"q":"go"}`)},
		{CallID: "c2", Name: "clock", Input: json.RawMessage(`{}`)},
	}
	model := mockllm.New("thinking ").ApplyOptions(mockllm.WithToolCalls(calls...))
	stream, err := model.Stream(context.Background(), &llm.Request{})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	resp := llmtest.Collect(t, stream)
	got := resp.Message.ToolCalls()
	if len(got) != 2 || got[0].CallID != "c1" || got[1].CallID != "c2" {
		t.Errorf("tool calls = %+v", got)
	}
	if string(got[0].Input) != `{"q":"go"}` {
		t.Errorf("input = %s", got[0].Input)
	}
	if resp.FinishReason != llm.FinishReasonTool {
		t.Errorf("finish = %q", resp.FinishReason)
	}
}

func TestModel_CallsAreDeepCopies(t *testing.T) {
	model := mockllm.New("hello")
	req := &llm.Request{
		Messages:    []llm.Message{llm.UserMessage("hi")},
		PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "k1"},
	}
	if _, err := model.Generate(context.Background(), req); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	req.Messages[0].Content[0].(*llm.TextPart).Text = "mutated after call"
	req.PromptCache.Key = "mutated"
	calls := model.Calls()
	if calls[0].Messages[0].Text() != "hi" {
		t.Errorf("recorded request was mutated: %q", calls[0].Messages[0].Text())
	}
	if calls[0].PromptCache == nil || calls[0].PromptCache.Key != "k1" {
		t.Errorf("recorded PromptCache was mutated: %+v", calls[0].PromptCache)
	}
	calls[0].Messages[0].Content[0].(*llm.TextPart).Text = "mutated copy"
	calls[0].PromptCache.Key = "mutated copy"
	if model.Calls()[0].Messages[0].Text() != "hi" {
		t.Error("Calls returned an aliased request")
	}
	if model.Calls()[0].PromptCache.Key != "k1" {
		t.Error("Calls returned an aliased PromptCache")
	}
}

func TestModel_Reset(t *testing.T) {
	model := mockllm.New("a", "b")
	ctx := context.Background()
	if _, err := model.Generate(ctx, &llm.Request{}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	model.Reset()
	if model.CallCount() != 0 {
		t.Errorf("CallCount after Reset = %d", model.CallCount())
	}
	resp, err := model.Generate(ctx, &llm.Request{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Message.Text() != "a" {
		t.Errorf("text after Reset = %q, want a", resp.Message.Text())
	}
}

func TestModel_ContextCancellation(t *testing.T) {
	model := mockllm.New("hello")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := model.Generate(ctx, &llm.Request{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Generate err = %v", err)
	}
	if _, err := model.Stream(ctx, &llm.Request{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Stream err = %v", err)
	}
}

func TestModel_ProviderMetadataMarshalError(t *testing.T) {
	model := mockllm.New("hello").ApplyOptions(
		mockllm.WithProviderMetadata("mock", func() {}),
	)
	ctx := context.Background()

	var unsupported *json.UnsupportedTypeError
	if _, err := model.Generate(ctx, &llm.Request{}); !errors.As(err, &unsupported) {
		t.Errorf("Generate error = %v, want *json.UnsupportedTypeError", err)
	}
	unsupported = nil
	if _, err := model.Stream(ctx, &llm.Request{}); !errors.As(err, &unsupported) {
		t.Errorf("Stream error = %v, want *json.UnsupportedTypeError", err)
	}

	reasoningModel := mockllm.New("").ApplyOptions(
		mockllm.WithReasoning("think"),
		mockllm.WithProviderMetadata("mock", func() {}),
	)
	unsupported = nil
	if _, err := reasoningModel.Stream(ctx, &llm.Request{}); !errors.As(err, &unsupported) {
		t.Errorf("Stream reasoning metadata error = %v, want *json.UnsupportedTypeError", err)
	}

	toolModel := mockllm.New("").ApplyOptions(
		mockllm.WithToolCalls(llm.ToolCall{CallID: "c1", Name: "lookup", Input: json.RawMessage(`{}`)}),
		mockllm.WithProviderMetadata("mock", func() {}),
	)
	unsupported = nil
	if _, err := toolModel.Stream(ctx, &llm.Request{}); !errors.As(err, &unsupported) {
		t.Errorf("Stream tool call metadata error = %v, want *json.UnsupportedTypeError", err)
	}
}

// generateOnlyModel exposes only llm.Model (hiding llm.Streamer) so agent tests
// exercise (*mockllm.Model).Generate as well as (*mockllm.Model).Stream.
type generateOnlyModel struct {
	inner *mockllm.Model
}

func (g generateOnlyModel) ModelID() string { return g.inner.ModelID() }
func (g generateOnlyModel) Info() llm.Info  { return g.inner.Info() }
func (g generateOnlyModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return g.inner.Generate(ctx, req)
}

func TestConformance_ScriptedTurns(t *testing.T) {
	defaultUsage := llm.Usage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30}
	customUsage := llm.Usage{PromptTokens: 42, CompletionTokens: 17, TotalTokens: 59, ReasoningTokens: 5}
	parallelCalls := []llm.ToolCall{
		{ItemID: "item-1", CallID: "call-1", Name: "lookup", Input: json.RawMessage(`{"q":"go"}`)},
		{ItemID: "item-2", CallID: "call-2", Name: "clock", Input: json.RawMessage(`{}`)},
	}

	llmtest.Run(t, func(t *testing.T) llm.Model {
		return mockllm.New().ApplyOptions(mockllm.WithTurns(mockllm.Turn{Text: "scripted reply"}))
	},
		llmtest.Case{
			Name:            "TextAndDefaultUsage",
			Request:         &llm.Request{Messages: []llm.Message{llm.UserMessage("hi")}},
			Text:            "scripted reply",
			Usage:           &defaultUsage,
			FinishReason:    llm.FinishReasonStop,
			RawFinishReason: "stop",
			Status:          llm.MessageStatusCompleted,
		},
		llmtest.Case{
			Name:    "CustomUsageAndFinishReason",
			Request: &llm.Request{Messages: []llm.Message{llm.UserMessage("long answer")}},
			Model: func(t *testing.T) llm.Model {
				return mockllm.New().ApplyOptions(mockllm.WithTurns(mockllm.Turn{
					Text:         "cut off",
					Usage:        customUsage,
					FinishReason: llm.FinishReasonLength,
				}))
			},
			Text:            "cut off",
			Usage:           &customUsage,
			FinishReason:    llm.FinishReasonLength,
			RawFinishReason: "length",
			Status:          llm.MessageStatusIncomplete,
		},
		llmtest.Case{
			Name:    "ContentFilterFinishReason",
			Request: &llm.Request{Messages: []llm.Message{llm.UserMessage("blocked")}},
			Model: func(t *testing.T) llm.Model {
				return mockllm.New().ApplyOptions(mockllm.WithTurns(mockllm.Turn{
					Text:         "filtered",
					FinishReason: llm.FinishReasonContentFilter,
				}))
			},
			Text:            "filtered",
			Usage:           &defaultUsage,
			FinishReason:    llm.FinishReasonContentFilter,
			RawFinishReason: "content_filter",
			Status:          llm.MessageStatusIncomplete,
		},
		llmtest.Case{
			Name:    "ReasoningTextToolCallsAndProviderMetadata",
			Request: &llm.Request{Messages: []llm.Message{llm.UserMessage("plan and search")}},
			Model: func(t *testing.T) llm.Model {
				return mockllm.New().ApplyOptions(
					mockllm.WithProviderMetadata("mock", map[string]string{"trace": "turn-1"}),
					mockllm.WithTurns(mockllm.Turn{
						Text:      "checking both",
						Reasoning: "need two lookups",
						ToolCalls: parallelCalls,
						Usage:     customUsage,
					}),
				)
			},
			Text:            "checking both",
			Reasoning:       "need two lookups",
			ToolCalls:       2,
			Usage:           &customUsage,
			FinishReason:    llm.FinishReasonTool,
			RawFinishReason: "tool_calls",
			Status:          llm.MessageStatusCompleted,
		},
		llmtest.Case{
			Name:    "ToolCallExplicitFinishReason",
			Request: &llm.Request{Messages: []llm.Message{llm.UserMessage("call once")}},
			Model: func(t *testing.T) llm.Model {
				return mockllm.New().ApplyOptions(mockllm.WithTurns(mockllm.Turn{
					ToolCalls:    parallelCalls[:1],
					FinishReason: llm.FinishReasonStop,
				}))
			},
			ToolCalls:       1,
			Usage:           &defaultUsage,
			FinishReason:    llm.FinishReasonStop,
			RawFinishReason: "stop",
			Status:          llm.MessageStatusCompleted,
		},
		llmtest.Case{
			Name:    "EmptyTurnFallback",
			Request: &llm.Request{Messages: []llm.Message{llm.UserMessage("empty")}},
			Model: func(t *testing.T) llm.Model {
				return mockllm.New().ApplyOptions(mockllm.WithTurns(mockllm.Turn{}))
			},
			Text:            "Mock LLM response",
			Usage:           &defaultUsage,
			FinishReason:    llm.FinishReasonStop,
			RawFinishReason: "stop",
			Status:          llm.MessageStatusCompleted,
		},
		llmtest.Case{
			Name:    "ReasoningOnlyTurn",
			Request: &llm.Request{Messages: []llm.Message{llm.UserMessage("think")}},
			Model: func(t *testing.T) llm.Model {
				return mockllm.New().ApplyOptions(mockllm.WithTurns(mockllm.Turn{
					Reasoning:    "still thinking",
					FinishReason: llm.FinishReasonLength,
				}))
			},
			Reasoning:       "still thinking",
			Usage:           &defaultUsage,
			FinishReason:    llm.FinishReasonLength,
			RawFinishReason: "length",
			Status:          llm.MessageStatusIncomplete,
		},
	)
}

func TestModel_WithTurnsAgentMultiTurnToolLoop(t *testing.T) {
	type weatherInput struct {
		City string `json:"city"`
	}
	type weatherOutput struct {
		Summary string `json:"summary"`
	}

	weatherTool := tool.MustNew(tool.Config[weatherInput, weatherOutput]{
		ID:          "get_weather",
		Description: "Look up the weather for a city.",
		Execute: func(_ context.Context, in weatherInput) (weatherOutput, error) {
			return weatherOutput{Summary: in.City + ": 22C sunny"}, nil
		},
	})

	turns := []mockllm.Turn{
		{
			Reasoning: "I should check the weather tool.",
			ToolCalls: []llm.ToolCall{
				{CallID: "call-weather", Name: "get_weather", Input: json.RawMessage(`{"city":"Tokyo"}`)},
			},
			Usage: llm.Usage{PromptTokens: 15, CompletionTokens: 8, TotalTokens: 23},
		},
		{
			Text:  "Tokyo is 22C and sunny.",
			Usage: llm.Usage{PromptTokens: 35, CompletionTokens: 10, TotalTokens: 45},
		},
	}

	for _, tc := range []struct {
		name     string
		wrapOnly bool
		useRun   bool
	}{
		{name: "AgentGenerate_ViaStream", wrapOnly: false, useRun: false},
		{name: "AgentStream_ViaStream", wrapOnly: false, useRun: true},
		{name: "AgentGenerate_ViaGenerate", wrapOnly: true, useRun: false},
		{name: "AgentStream_ViaGenerate", wrapOnly: true, useRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockllm.New().ApplyOptions(mockllm.WithTurns(turns...))
			var model llm.Model = mock
			if tc.wrapOnly {
				model = generateOnlyModel{inner: mock}
			}

			assistant, err := agent.New(agent.Config{
				Name:  "weather-assistant",
				Model: model,
				Tools: []tool.Tool{weatherTool},
			})
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}

			var resp *agent.Response
			if tc.useRun {
				run, err := assistant.Stream(t.Context(), "How is Tokyo?")
				if err != nil {
					t.Fatalf("Stream: %v", err)
				}
				var sawToolDelta, sawTextDelta bool
				for event := range run.Events() {
					switch event.(type) {
					case agent.ToolCallDelta:
						sawToolDelta = true
					case agent.TextDelta:
						sawTextDelta = true
					}
				}
				resp, err = run.Wait(t.Context())
				if err != nil {
					t.Fatalf("Wait: %v", err)
				}
				if !sawToolDelta || !sawTextDelta {
					t.Errorf("deltas: tool=%v text=%v, want both true", sawToolDelta, sawTextDelta)
				}
			} else {
				resp, err = assistant.Generate(t.Context(), "How is Tokyo?")
				if err != nil {
					t.Fatalf("Generate: %v", err)
				}
			}

			if resp.Text != "Tokyo is 22C and sunny." {
				t.Errorf("Text = %q, want %q", resp.Text, "Tokyo is 22C and sunny.")
			}
			if resp.Usage.TotalTokens != 68 {
				t.Errorf("TotalTokens = %d, want 68", resp.Usage.TotalTokens)
			}
			if mock.CallCount() != 2 {
				t.Fatalf("CallCount = %d, want 2", mock.CallCount())
			}
			calls := mock.Calls()
			lastMsg := calls[1].Messages[len(calls[1].Messages)-1]
			results := lastMsg.ToolResults()
			if len(results) != 1 || results[0].CallID != "call-weather" {
				t.Fatalf("second request tool results = %+v", results)
			}
		})
	}
}

func TestModel_WithTurnsErrorRecoveryAndPropagation(t *testing.T) {
	t.Run("RateLimitRetryViaAgent", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			wrapOnly bool
		}{
			{name: "Stream", wrapOnly: false},
			{name: "Generate", wrapOnly: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rateErr := &llm.Error{Kind: llm.KindRateLimit, StatusCode: 429}
				mock := mockllm.New().ApplyOptions(mockllm.WithTurns(
					mockllm.Turn{Err: rateErr},
					mockllm.Turn{Text: "recovered after retry"},
				))
				var model llm.Model = mock
				if tc.wrapOnly {
					model = generateOnlyModel{inner: mock}
				}

				assistant, err := agent.New(agent.Config{
					Name:  "retry-agent",
					Model: model,
					Retry: agent.RetryPolicy{
						MaxAttempts:  2,
						InitialDelay: time.Microsecond,
						MaxDelay:     time.Microsecond,
					},
				})
				if err != nil {
					t.Fatalf("agent.New: %v", err)
				}

				resp, err := assistant.Generate(t.Context(), "ping")
				if err != nil {
					t.Fatalf("Generate: %v", err)
				}
				if resp.Text != "recovered after retry" {
					t.Errorf("Text = %q, want %q", resp.Text, "recovered after retry")
				}
				if mock.CallCount() != 2 {
					t.Fatalf("CallCount = %d, want 2 (failed attempt + retry)", mock.CallCount())
				}
				if got := mock.Calls()[0].Messages[0].Text(); got != "ping" {
					t.Errorf("recorded failed attempt message = %q, want %q", got, "ping")
				}
			})
		}
	})

	t.Run("ContextOverflowReactiveCompaction", func(t *testing.T) {
		overflowErr := &llm.Error{Kind: llm.KindContextOverflow, StatusCode: 400}
		mock := mockllm.New().ApplyOptions(mockllm.WithTurns(
			mockllm.Turn{Err: overflowErr},
			mockllm.Turn{Text: "compacted answer"},
		))

		var reactiveCalls int
		compactor := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if req.Trigger != agent.CompactionReactive {
				return agent.CompactionResult{}, nil
			}
			reactiveCalls++
			return agent.CompactionResult{
				Messages:  []llm.Message{llm.UserMessage("compact summary")},
				Compacted: true,
			}, nil
		})

		assistant, err := agent.New(agent.Config{
			Name:      "compact-agent",
			Model:     mock,
			Compactor: compactor,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		resp, err := assistant.Generate(t.Context(), "very long prompt")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "compacted answer" {
			t.Errorf("Text = %q, want %q", resp.Text, "compacted answer")
		}
		if reactiveCalls != 1 {
			t.Errorf("reactiveCalls = %d, want 1", reactiveCalls)
		}
		if mock.CallCount() != 2 {
			t.Fatalf("CallCount = %d, want 2", mock.CallCount())
		}
		calls := mock.Calls()
		if got := calls[0].Messages[0].Text(); got != "very long prompt" {
			t.Errorf("first attempt message = %q", got)
		}
		if got := calls[1].Messages[0].Text(); got != "compact summary" {
			t.Errorf("second attempt message = %q", got)
		}
	})

	t.Run("DirectErrorAndExhaustedRepeat", func(t *testing.T) {
		sentinel := &llm.Error{Kind: llm.KindContextOverflow}
		mock := mockllm.New().ApplyOptions(mockllm.WithTurns(
			mockllm.Turn{Text: "ok"},
			mockllm.Turn{Err: sentinel},
		))

		resp, err := mock.Generate(t.Context(), &llm.Request{Messages: []llm.Message{llm.UserMessage("one")}})
		if err != nil || resp.Message.Text() != "ok" {
			t.Fatalf("first Generate = (%v, %v), want ok", resp, err)
		}
		if _, err := mock.Generate(t.Context(), &llm.Request{Messages: []llm.Message{llm.UserMessage("two")}}); !errors.Is(err, sentinel) {
			t.Fatalf("second Generate err = %v, want %v", err, sentinel)
		}
		if _, err := mock.Stream(t.Context(), &llm.Request{Messages: []llm.Message{llm.UserMessage("three")}}); !errors.Is(err, sentinel) {
			t.Fatalf("exhausted Stream err = %v, want %v", err, sentinel)
		}
		if mock.CallCount() != 3 {
			t.Fatalf("CallCount = %d, want 3", mock.CallCount())
		}
		if got := mock.LastCall().Messages[0].Text(); got != "three" {
			t.Errorf("LastCall message = %q, want %q", got, "three")
		}
	})
}

func TestModel_ResetRewindsAndPreservesScriptedTurns(t *testing.T) {
	errFirst := errors.New("temporary failure")
	mock := mockllm.New("fallback").ApplyOptions(mockllm.WithTurns(
		mockllm.Turn{Err: errFirst},
		mockllm.Turn{
			ToolCalls: []llm.ToolCall{{CallID: "c1", Name: "lookup", Input: json.RawMessage(`{"k":"v"}`)}},
		},
		mockllm.Turn{Text: "done"},
	))

	runSequence := func(useStream bool) {
		t.Helper()
		ctx := t.Context()
		if useStream {
			if _, err := mock.Stream(ctx, &llm.Request{}); !errors.Is(err, errFirst) {
				t.Fatalf("turn 0 Stream err = %v, want %v", err, errFirst)
			}
			s1, err := mock.Stream(ctx, &llm.Request{})
			if err != nil {
				t.Fatalf("turn 1 Stream: %v", err)
			}
			r1 := llmtest.Collect(t, s1)
			if r1.ID != "mock-2" || len(r1.Message.ToolCalls()) != 1 {
				t.Fatalf("turn 1 Stream resp = (%q, %+v)", r1.ID, r1.Message.ToolCalls())
			}
			s2, err := mock.Stream(ctx, &llm.Request{})
			if err != nil {
				t.Fatalf("turn 2 Stream: %v", err)
			}
			r2 := llmtest.Collect(t, s2)
			if r2.ID != "mock-3" || r2.Message.Text() != "done" {
				t.Fatalf("turn 2 Stream resp = (%q, %q)", r2.ID, r2.Message.Text())
			}
			// Exhausted sequence repeats the final turn with a fresh response ID.
			s3, err := mock.Stream(ctx, &llm.Request{})
			if err != nil {
				t.Fatalf("turn 3 Stream: %v", err)
			}
			r3 := llmtest.Collect(t, s3)
			if r3.ID != "mock-4" || r3.Message.Text() != "done" {
				t.Fatalf("turn 3 Stream resp = (%q, %q)", r3.ID, r3.Message.Text())
			}
			return
		}

		if _, err := mock.Generate(ctx, &llm.Request{}); !errors.Is(err, errFirst) {
			t.Fatalf("turn 0 Generate err = %v, want %v", err, errFirst)
		}
		r1, err := mock.Generate(ctx, &llm.Request{})
		if err != nil {
			t.Fatalf("turn 1 Generate: %v", err)
		}
		if r1.ID != "mock-2" || len(r1.Message.ToolCalls()) != 1 {
			t.Fatalf("turn 1 Generate resp = (%q, %+v)", r1.ID, r1.Message.ToolCalls())
		}
		r2, err := mock.Generate(ctx, &llm.Request{})
		if err != nil {
			t.Fatalf("turn 2 Generate: %v", err)
		}
		if r2.ID != "mock-3" || r2.Message.Text() != "done" {
			t.Fatalf("turn 2 Generate resp = (%q, %q)", r2.ID, r2.Message.Text())
		}
		r3, err := mock.Generate(ctx, &llm.Request{})
		if err != nil {
			t.Fatalf("turn 3 Generate: %v", err)
		}
		if r3.ID != "mock-4" || r3.Message.Text() != "done" {
			t.Fatalf("turn 3 Generate resp = (%q, %q)", r3.ID, r3.Message.Text())
		}
	}

	runSequence(false)
	if mock.CallCount() != 4 {
		t.Fatalf("CallCount before Reset = %d, want 4", mock.CallCount())
	}

	mock.Reset()
	if mock.CallCount() != 0 || mock.LastCall() != nil || len(mock.Calls()) != 0 {
		t.Fatalf("Reset did not clear call history: count=%d last=%v", mock.CallCount(), mock.LastCall())
	}

	// Replay the same scripted turns via Stream.
	runSequence(true)
}

func TestModel_TurnsMutationIsolationAndSetTurns(t *testing.T) {
	rawInput := json.RawMessage(`{"city":"Osaka"}`)
	turns := []mockllm.Turn{
		{
			ToolCalls: []llm.ToolCall{{CallID: "c1", Name: "weather", Input: rawInput}},
		},
		{Text: "final"},
	}

	opt := mockllm.WithTurns(turns...)
	// Mutate caller buffers before ApplyOptions runs.
	rawInput[10] = 'X'
	turns[0].ToolCalls[0].Name = "mutated"
	turns[1].Text = "mutated"

	m1 := mockllm.New("fallback-1", "fallback-2").ApplyOptions(opt)
	m2 := mockllm.New().ApplyOptions(opt)

	r1, err := m1.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m1.Generate: %v", err)
	}
	tc1 := r1.Message.ToolCalls()
	if len(tc1) != 1 || tc1[0].Name != "weather" || string(tc1[0].Input) != `{"city":"Osaka"}` {
		t.Fatalf("m1 tool calls mutated: %+v", tc1)
	}

	// Mutate the returned ToolCallPart.Input and verify m2 and m1 replay stay isolated.
	r1.Message.Content[0].(*llm.ToolCallPart).Input[10] = 'Z'
	r2, err := m2.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m2.Generate: %v", err)
	}
	if got := string(r2.Message.ToolCalls()[0].Input); got != `{"city":"Osaka"}` {
		t.Fatalf("m2 tool call input mutated: %s", got)
	}

	// Mutating streamed InputSnapshot must not affect subsequent calls either.
	m2.Reset()
	s2, err := m2.Stream(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m2.Stream: %v", err)
	}
	for {
		ev, serr := s2.Recv()
		if serr != nil {
			break
		}
		if delta, ok := ev.(llm.PartDelta); ok && delta.Call != nil && len(delta.Call.InputSnapshot) > 10 {
			delta.Call.InputSnapshot[10] = 'Q'
		}
	}
	_ = s2.Close()
	m2.Reset()
	r2Replay, err := m2.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m2.Generate after stream mutation: %v", err)
	}
	if got := string(r2Replay.Message.ToolCalls()[0].Input); got != `{"city":"Osaka"}` {
		t.Fatalf("m2 replay tool call input mutated by stream consumer: %s", got)
	}

	// SetTurns replaces turns, clones inputs, rewinds index to 0, and preserves recorded calls.
	setInput := json.RawMessage(`{"q":"alpha"}`)
	m1.SetTurns(mockllm.Turn{
		ToolCalls: []llm.ToolCall{{CallID: "c2", Name: "search", Input: setInput}},
	})
	setInput[6] = 'B'

	r3, err := m1.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m1.Generate after SetTurns: %v", err)
	}
	if r3.ID != "mock-1" {
		t.Errorf("ID after SetTurns = %q, want mock-1", r3.ID)
	}
	if got := string(r3.Message.ToolCalls()[0].Input); got != `{"q":"alpha"}` {
		t.Fatalf("SetTurns input mutated: %s", got)
	}
	if m1.CallCount() != 2 {
		t.Errorf("CallCount after SetTurns = %d, want 2 (history preserved)", m1.CallCount())
	}

	// Single-turn script repeats with monotonic response IDs and does not alias earlier mutations.
	r3.Message.Content[0].(*llm.ToolCallPart).Input[6] = 'Z'
	r3Repeat, err := m1.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m1.Generate repeated single turn: %v", err)
	}
	if r3Repeat.ID != "mock-2" {
		t.Errorf("repeated single-turn ID = %q, want mock-2", r3Repeat.ID)
	}
	if got := string(r3Repeat.Message.ToolCalls()[0].Input); got != `{"q":"alpha"}` {
		t.Fatalf("repeated single-turn input mutated: %s", got)
	}

	// Calling SetTurns() with zero args clears scripted turns and falls back to New responses.
	m1.SetTurns()
	r4, err := m1.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m1.Generate after clearing SetTurns: %v", err)
	}
	if r4.Message.Text() != "fallback-1" {
		t.Errorf("fallback text = %q, want fallback-1", r4.Message.Text())
	}

	// WithTurns() with zero args also clears scripted turns and rewinds to New responses,
	// while non-empty WithTurns does not inherit legacy WithReasoning or WithToolCalls.
	m3 := mockllm.New("legacy-1", "legacy-2").ApplyOptions(
		mockllm.WithReasoning("legacy-reasoning"),
		mockllm.WithToolCalls(llm.ToolCall{CallID: "legacy-call", Name: "fn", Input: json.RawMessage(`{}`)}),
		mockllm.WithTurns(mockllm.Turn{Text: "scripted-only"}),
	)
	rScripted, err := m3.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m3.Generate scripted: %v", err)
	}
	if rScripted.Message.Text() != "scripted-only" || llmtest.ReasoningText(rScripted.Message) != "" || len(rScripted.Message.ToolCalls()) != 0 {
		t.Fatalf("scripted turn inherited legacy options: text=%q reasoning=%q tools=%+v",
			rScripted.Message.Text(), llmtest.ReasoningText(rScripted.Message), rScripted.Message.ToolCalls())
	}
	m3.ApplyOptions(mockllm.WithTurns())
	rCleared, err := m3.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("m3.Generate after WithTurns(): %v", err)
	}
	if rCleared.ID != "mock-1" || rCleared.Message.Text() != "legacy-1" || llmtest.ReasoningText(rCleared.Message) != "legacy-reasoning" || len(rCleared.Message.ToolCalls()) != 1 {
		t.Fatalf("WithTurns() fallback = (id=%q text=%q reasoning=%q tools=%d)",
			rCleared.ID, rCleared.Message.Text(), llmtest.ReasoningText(rCleared.Message), len(rCleared.Message.ToolCalls()))
	}

	// Passing nil option to ApplyOptions is safely ignored.
	m1.ApplyOptions(nil)
}

func TestModel_CustomHandlersTakePrecedenceOverTurns(t *testing.T) {
	mock := mockllm.New()
	mock.ApplyOptions(
		mockllm.WithTurns(
			mockllm.Turn{Text: "from-turn-1"},
			mockllm.Turn{Text: "from-turn-2"},
		),
		mockllm.WithCustomStreamHandler(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			// Re-entering model getters must not deadlock.
			_ = mock.CallCount()
			return llm.NewSliceStream(ctx, []llm.StreamEvent{
				llm.MessageStart{ID: "custom-stream", Model: "mock-llm"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("from-custom-stream")},
				llm.PartEnd{Index: 0},
				llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
			}), nil
		}),
	)

	// Stream uses custom stream handler without consuming scripted turns.
	stream, err := mock.Stream(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if got := llmtest.Collect(t, stream).Message.Text(); got != "from-custom-stream" {
		t.Errorf("Stream text = %q, want from-custom-stream", got)
	}

	// Generate has no custom handler, so it executes turn 1 and turn 2 in order.
	resp, err := mock.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.ID != "mock-1" || resp.Message.Text() != "from-turn-1" {
		t.Errorf("Generate turn 1 = (%q, %q), want (mock-1, from-turn-1)", resp.ID, resp.Message.Text())
	}

	stream, err = mock.Stream(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("second Stream: %v", err)
	}
	if got := llmtest.Collect(t, stream).Message.Text(); got != "from-custom-stream" {
		t.Errorf("second Stream text = %q, want from-custom-stream", got)
	}

	resp, err = mock.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("second Generate: %v", err)
	}
	if resp.ID != "mock-2" || resp.Message.Text() != "from-turn-2" {
		t.Errorf("Generate turn 2 = (%q, %q), want (mock-2, from-turn-2)", resp.ID, resp.Message.Text())
	}

	// Custom generate handler overrides scripted turns for Generate.
	mock.ApplyOptions(mockllm.WithCustomHandler(func(context.Context, *llm.Request) (*llm.Response, error) {
		return &llm.Response{Message: llm.AssistantMessage("from-custom-generate")}, nil
	}))
	resp, err = mock.Generate(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatalf("Generate with custom handler: %v", err)
	}
	if got := resp.Message.Text(); got != "from-custom-generate" {
		t.Errorf("Generate text = %q, want from-custom-generate", got)
	}
	if got := mock.CallCount(); got != 5 {
		t.Errorf("CallCount = %d, want 5", got)
	}
}

func TestModel_HelpersCoverage(t *testing.T) {
	t.Run("WithFeatures", func(t *testing.T) {
		custom := llm.Features{Streaming: true, Tools: false, Reasoning: true}
		mock := mockllm.New("hi").ApplyOptions(mockllm.WithFeatures(custom))
		if got := mock.Info().Features; got != custom {
			t.Errorf("Features = %+v, want %+v", got, custom)
		}
	})

	t.Run("LastCallAndNilRequest", func(t *testing.T) {
		mock := mockllm.New("hi")
		if mock.LastCall() != nil {
			t.Fatalf("LastCall before calls = %v, want nil", mock.LastCall())
		}
		if _, err := mock.Generate(t.Context(), nil); err != nil {
			t.Fatalf("Generate(nil): %v", err)
		}
		if got := mock.LastCall(); got == nil || len(got.Messages) != 0 {
			t.Fatalf("LastCall after nil req = %+v", got)
		}
		if _, err := mock.Generate(t.Context(), &llm.Request{Messages: []llm.Message{llm.UserMessage("latest")}}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		last := mock.LastCall()
		if last == nil || last.Messages[0].Text() != "latest" {
			t.Fatalf("LastCall = %+v", last)
		}
		// Mutating the returned copy must not alias internal state.
		last.Messages[0].Content[0].(*llm.TextPart).Text = "mutated"
		if got := mock.LastCall().Messages[0].Text(); got != "latest" {
			t.Errorf("LastCall was aliased: %q", got)
		}
		mock.Reset()
		if mock.LastCall() != nil {
			t.Errorf("LastCall after Reset = %+v, want nil", mock.LastCall())
		}
	})

	t.Run("SetToolCallsAndDeepClone", func(t *testing.T) {
		mock := mockllm.New("")
		input := json.RawMessage(`{"k":"orig"}`)
		mock.SetToolCalls(llm.ToolCall{CallID: "c1", Name: "fn", Input: input})
		input[6] = 'X'

		resp, err := mock.Generate(t.Context(), &llm.Request{})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || string(calls[0].Input) != `{"k":"orig"}` {
			t.Fatalf("SetToolCalls mutated: %+v", calls)
		}

		// Reset clears SetToolCalls (preserving legacy behavior).
		mock.Reset()
		resp, err = mock.Generate(t.Context(), &llm.Request{})
		if err != nil {
			t.Fatalf("Generate after Reset: %v", err)
		}
		if len(resp.Message.ToolCalls()) != 0 {
			t.Errorf("expected Reset to clear SetToolCalls, got %+v", resp.Message.ToolCalls())
		}
	})

	t.Run("WithCustomStreamHandlerError", func(t *testing.T) {
		sentinel := errors.New("stream down")
		mock := mockllm.New().ApplyOptions(mockllm.WithCustomStreamHandler(func(context.Context, *llm.Request) (llm.Stream, error) {
			return nil, sentinel
		}))
		if _, err := mock.Stream(t.Context(), &llm.Request{}); !errors.Is(err, sentinel) {
			t.Errorf("Stream err = %v, want %v", err, sentinel)
		}
	})
}

func TestModel_ScriptedTurnsConcurrentAccess(t *testing.T) {
	mock := mockllm.New().ApplyOptions(mockllm.WithTurns(
		mockllm.Turn{
			Reasoning: "step 1",
			ToolCalls: []llm.ToolCall{{CallID: "c1", Name: "lookup", Input: json.RawMessage(`{"q":"race"}`)}},
		},
		mockllm.Turn{Text: "step 2"},
		mockllm.Turn{Err: errors.New("transient")},
	))

	const workers = 8
	const iters = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			ctx := t.Context()
			req := &llm.Request{Messages: []llm.Message{llm.UserMessage("hello")}}
			for i := range iters {
				switch (id + i) % 4 {
				case 0:
					_, _ = mock.Generate(ctx, req)
				case 1:
					if stream, err := mock.Stream(ctx, req); err == nil {
						for {
							if _, rerr := stream.Recv(); rerr != nil {
								break
							}
						}
						_ = stream.Close()
					}
				case 2:
					_ = mock.Calls()
					_ = mock.LastCall()
					_ = mock.CallCount()
					_ = mock.Info()
				case 3:
					if i%2 == 0 {
						mock.SetTurns(
							mockllm.Turn{Text: "reloaded-1"},
							mockllm.Turn{Text: "reloaded-2"},
						)
					} else {
						mock.Reset()
					}
				}
			}
		}(w)
	}
	wg.Wait()
}
