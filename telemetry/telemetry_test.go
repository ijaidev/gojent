package telemetry_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

type testHarness struct {
	recorder *tracetest.SpanRecorder
	tp       *sdktrace.TracerProvider
	reader   *metric.ManualReader
	mp       *metric.MeterProvider
	tracer   *telemetry.Tracer
}

func newTestHarness(t *testing.T, opts ...telemetry.Option) *testHarness {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := metric.NewManualReader()
	mp := metric.NewMeterProvider(metric.WithReader(reader))

	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})

	allOpts := append([]telemetry.Option{
		telemetry.WithTracerProvider(tp),
		telemetry.WithMeterProvider(mp),
	}, opts...)
	tracer, err := telemetry.New(allOpts...)
	if err != nil {
		t.Fatalf("telemetry.New: %v", err)
	}
	return &testHarness{
		recorder: recorder,
		tp:       tp,
		reader:   reader,
		mp:       mp,
		tracer:   tracer,
	}
}

func (h *testHarness) collectMetrics(t *testing.T) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("ManualReader.Collect: %v", err)
	}
	out := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

func attrMap(attrs []attribute.KeyValue) map[attribute.Key]attribute.Value {
	m := make(map[attribute.Key]attribute.Value, len(attrs))
	for _, kv := range attrs {
		m[kv.Key] = kv.Value
	}
	return m
}

func findSpansByOp(spans []sdktrace.ReadOnlySpan, op string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans {
		m := attrMap(s.Attributes())
		if v, ok := m[semconv.GenAIOperationNameKey]; ok && v.AsString() == op {
			out = append(out, s)
		}
	}
	return out
}

func findSpanByName(spans []sdktrace.ReadOnlySpan, name string) (sdktrace.ReadOnlySpan, bool) {
	for _, s := range spans {
		if s.Name() == name {
			return s, true
		}
	}
	return nil, false
}

func assertAttrString(t *testing.T, attrs map[attribute.Key]attribute.Value, key attribute.Key, want string) {
	t.Helper()
	v, ok := attrs[key]
	if !ok {
		t.Errorf("missing attribute %q, want %q", key, want)
		return
	}
	if got := v.AsString(); got != want {
		t.Errorf("attribute %q = %q, want %q", key, got, want)
	}
}

func assertAttrInt(t *testing.T, attrs map[attribute.Key]attribute.Value, key attribute.Key, want int64) {
	t.Helper()
	v, ok := attrs[key]
	if !ok {
		t.Errorf("missing attribute %q, want %d", key, want)
		return
	}
	if got := v.AsInt64(); got != want {
		t.Errorf("attribute %q = %d, want %d", key, got, want)
	}
}

type staticModel struct {
	id       string
	provider string
	generate func(ctx context.Context, req *llm.Request) (*llm.Response, error)
}

func (m *staticModel) ModelID() string { return m.id }

func testFeatures() llm.Features {
	return llm.Features{
		Streaming:         true,
		Tools:             true,
		ParallelToolCalls: true,
		StrictJSONSchema:  true,
		Reasoning:         true,
		ReasoningSummary:  true,
		Vision:            true,
		AudioIn:           true,
		Video:             true,
		Documents:         true,
		PromptCaching:     llm.CacheModeAutomatic,
		PromptCacheTTL:    true,
		PromptCacheKey:    true,
	}
}

func newSimpleModel(text string) *staticModel {
	return &staticModel{
		id:       "mock-llm",
		provider: "mock",
		generate: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
			return &llm.Response{
				ID:           "mock-0",
				Model:        "mock-llm",
				Message:      llm.AssistantMessage(text),
				FinishReason: llm.FinishReasonStop,
				Usage: llm.Usage{
					PromptTokens:     10,
					CompletionTokens: 20,
					TotalTokens:      30,
				},
			}, nil
		},
	}
}

func (m *staticModel) Info() llm.Info {
	return llm.Info{
		Provider: m.provider,
		Model:    m.id,
		Features: testFeatures(),
	}
}

func (m *staticModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return m.generate(ctx, req)
}

type streamModel struct {
	id       string
	provider string
	stream   func(ctx context.Context, req *llm.Request) (llm.Stream, error)
}

func (m *streamModel) ModelID() string { return m.id }

func (m *streamModel) Info() llm.Info {
	return llm.Info{
		Provider: m.provider,
		Model:    m.id,
		Features: testFeatures(),
	}
}

func (m *streamModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, errors.New("unexpected non-streaming call")
}

func (m *streamModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	return m.stream(ctx, req)
}

// S4: invoke_agent span on success & failure, with & without session ID, and provider normalization.
func TestTracer_S4_InvokeAgentSuccessAndFailure(t *testing.T) {
	t.Run("success with session and google provider normalization", func(t *testing.T) {
		h := newTestHarness(t)
		model := &staticModel{
			id:       "gemini-2.5-pro",
			provider: "google",
			generate: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
				return &llm.Response{
					ID:           "resp-1",
					Model:        "gemini-2.5-pro",
					Message:      llm.AssistantMessage("hello"),
					FinishReason: llm.FinishReasonStop,
					Usage: llm.Usage{
						PromptTokens:     12,
						CompletionTokens: 8,
						TotalTokens:      20,
						CachedTokens:     4,
						CacheWriteTokens: 2,
						ReasoningTokens:  3,
					},
				}, nil
			},
		}

		a, err := agent.New(agent.Config{
			Name:        "greeter",
			Description: "Greets users",
			Model:       model,
			Store:       session.NewMemory(),
			Tracer:      h.tracer,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		resp, err := a.Generate(context.Background(), "hi", agent.WithSession("conv-42", "tenant-1"))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}

		spans := h.recorder.Ended()
		runs := findSpansByOp(spans, "invoke_agent")
		if len(runs) != 1 {
			t.Fatalf("invoke_agent spans = %d, want 1", len(runs))
		}
		runSpan := runs[0]
		if runSpan.Name() != "invoke_agent greeter" {
			t.Errorf("span name = %q, want %q", runSpan.Name(), "invoke_agent greeter")
		}
		if runSpan.SpanKind() != trace.SpanKindInternal {
			t.Errorf("span kind = %v, want Internal", runSpan.SpanKind())
		}
		if runSpan.Status().Code != codes.Unset {
			t.Errorf("status code = %v, want Unset", runSpan.Status().Code)
		}

		attrs := attrMap(runSpan.Attributes())
		assertAttrString(t, attrs, semconv.GenAIOperationNameKey, "invoke_agent")
		assertAttrString(t, attrs, semconv.GenAIAgentNameKey, "greeter")
		assertAttrString(t, attrs, semconv.GenAIAgentDescriptionKey, "Greets users")
		assertAttrString(t, attrs, semconv.GenAIProviderNameKey, "gcp.gemini")
		assertAttrString(t, attrs, semconv.GenAIRequestModelKey, "gemini-2.5-pro")
		assertAttrString(t, attrs, semconv.GenAIConversationIDKey, "conv-42")
		assertAttrString(t, attrs, attribute.Key("gojent.run.id"), resp.RunID)
		assertAttrInt(t, attrs, attribute.Key("gojent.agent.depth"), 0)
		assertAttrInt(t, attrs, attribute.Key("gojent.agent.steps"), 1)
		assertAttrInt(t, attrs, semconv.GenAIUsageInputTokensKey, 12)
		assertAttrInt(t, attrs, semconv.GenAIUsageOutputTokensKey, 8)
		assertAttrInt(t, attrs, semconv.GenAIUsageCacheReadInputTokensKey, 4)
		assertAttrInt(t, attrs, semconv.GenAIUsageCacheCreationInputTokensKey, 2)
		assertAttrInt(t, attrs, semconv.GenAIUsageReasoningOutputTokensKey, 3)

		finishReasons, ok := attrs[semconv.GenAIResponseFinishReasonsKey]
		if !ok || len(finishReasons.AsStringSlice()) != 1 || finishReasons.AsStringSlice()[0] != "stop" {
			t.Errorf("finish reasons = %v, want [stop]", finishReasons)
		}
	})

	t.Run("failure without session", func(t *testing.T) {
		h := newTestHarness(t)
		boom := &llm.Error{
			Kind:       llm.KindAuth,
			StatusCode: 401,
			Err:        errors.New("bad api key"),
		}
		model := &staticModel{
			id:       "claude-sonnet",
			provider: "anthropic",
			generate: func(context.Context, *llm.Request) (*llm.Response, error) {
				return nil, boom
			},
		}

		a, err := agent.New(agent.Config{
			Name:   "fail-agent",
			Model:  model,
			Tracer: h.tracer,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		if _, err := a.Generate(context.Background(), "hi"); err == nil {
			t.Fatal("expected Generate to fail")
		}

		runs := findSpansByOp(h.recorder.Ended(), "invoke_agent")
		if len(runs) != 1 {
			t.Fatalf("invoke_agent spans = %d, want 1", len(runs))
		}
		runSpan := runs[0]
		if runSpan.Status().Code != codes.Error {
			t.Errorf("status code = %v, want Error", runSpan.Status().Code)
		}
		if runSpan.Status().Description != "auth" {
			t.Errorf("status description = %q, want auth (fail-closed without raw error message)", runSpan.Status().Description)
		}
		if len(runSpan.Events()) != 0 {
			t.Errorf("expected no raw error event when captureContent=false, got %d", len(runSpan.Events()))
		}
		attrs := attrMap(runSpan.Attributes())
		assertAttrString(t, attrs, semconv.GenAIProviderNameKey, "anthropic")
		assertAttrString(t, attrs, semconv.ErrorTypeKey, "auth")
		if _, exists := attrs[semconv.GenAIConversationIDKey]; exists {
			t.Error("expected gen_ai.conversation.id to be absent when no session is configured")
		}
	})
}

// S5: Streaming model retry -> 2 child chat spans under invoke_agent, TTFT, and terminal tokens.
func TestTracer_S5_StreamingRetryAndTTFT(t *testing.T) {
	h := newTestHarness(t)

	var attempts int
	model := &streamModel{
		id:       "gpt-4.1",
		provider: "openai",
		stream: func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			attempts++
			if attempts == 1 {
				return nil, &llm.Error{
					Kind:       llm.KindRateLimit,
					RetryAfter: time.Nanosecond,
					Err:        errors.New("slow down"),
				}
			}
			events := []llm.StreamEvent{
				llm.MessageStart{ID: "msg-retry-ok", Model: "gpt-4.1-2025"},
				llm.PartStart{Index: 0, Part: llm.NewReasoningPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeReasoning, Text: "thinking"},
				llm.PartEnd{Index: 0},
				llm.PartStart{Index: 1, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 1, Kind: llm.PartTypeText, Text: "hello world"},
				llm.PartEnd{Index: 1},
				llm.MessageEnd{
					Status:       llm.MessageStatusCompleted,
					FinishReason: llm.FinishReasonStop,
					Usage: llm.Usage{
						PromptTokens:     100,
						CompletionTokens: 40,
						TotalTokens:      140,
						CachedTokens:     25,
						CacheWriteTokens: 15,
						ReasoningTokens:  12,
					},
				},
			}
			return llm.NewSliceStream(ctx, events), nil
		},
	}

	temp := 0.25
	maxTok := 512
	topP := 0.9
	a, err := agent.New(agent.Config{
		Name:        "streamer",
		Model:       model,
		Tracer:      h.tracer,
		Temperature: &temp,
		MaxTokens:   &maxTok,
		TopP:        &topP,
		Retry: agent.RetryPolicy{
			MaxAttempts:  2,
			InitialDelay: time.Nanosecond,
			MaxDelay:     time.Nanosecond,
		},
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	stream, err := a.Stream(context.Background(), "go")
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for range stream.Events() {
	}
	resp, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("stream.Result: %v", err)
	}
	if resp.Text != "hello world" {
		t.Fatalf("resp.Text = %q, want %q", resp.Text, "hello world")
	}

	spans := h.recorder.Ended()
	runs := findSpansByOp(spans, "invoke_agent")
	chats := findSpansByOp(spans, "chat")
	if len(runs) != 1 {
		t.Fatalf("invoke_agent spans = %d, want 1", len(runs))
	}
	if len(chats) != 2 {
		t.Fatalf("chat spans = %d, want 2", len(chats))
	}

	runSpanID := runs[0].SpanContext().SpanID()
	for i, c := range chats {
		if c.Name() != "chat gpt-4.1" {
			t.Errorf("chat[%d] name = %q, want %q", i, c.Name(), "chat gpt-4.1")
		}
		if c.SpanKind() != trace.SpanKindClient {
			t.Errorf("chat[%d] kind = %v, want Client", i, c.SpanKind())
		}
		if c.Parent().SpanID() != runSpanID {
			t.Errorf("chat[%d] parent = %s, want run span %s", i, c.Parent().SpanID(), runSpanID)
		}
	}

	failedAttrs := attrMap(chats[0].Attributes())
	if chats[0].Status().Code != codes.Error {
		t.Errorf("chat[0] status = %v, want Error", chats[0].Status().Code)
	}
	assertAttrInt(t, failedAttrs, attribute.Key("gojent.step"), 0)
	assertAttrInt(t, failedAttrs, attribute.Key("gojent.attempt"), 1)
	if v, ok := failedAttrs[attribute.Key("gojent.streaming")]; !ok || !v.AsBool() {
		t.Errorf("chat[0] gojent.streaming = %v, want true", v)
	}
	assertAttrString(t, failedAttrs, semconv.ErrorTypeKey, "rate_limit")
	if _, ok := failedAttrs[semconv.GenAIResponseTimeToFirstChunkKey]; ok {
		t.Error("failed attempt before first token should not emit TTFT attribute")
	}

	okChat := chats[1]
	if okChat.Status().Code != codes.Unset {
		t.Errorf("chat[1] status = %v, want Unset", okChat.Status().Code)
	}
	okAttrs := attrMap(okChat.Attributes())
	assertAttrInt(t, okAttrs, attribute.Key("gojent.attempt"), 2)
	assertAttrString(t, okAttrs, semconv.GenAIProviderNameKey, "openai")
	assertAttrString(t, okAttrs, semconv.GenAIRequestModelKey, "gpt-4.1")
	assertAttrString(t, okAttrs, semconv.GenAIResponseIDKey, "msg-retry-ok")
	assertAttrString(t, okAttrs, semconv.GenAIResponseModelKey, "gpt-4.1-2025")
	assertAttrInt(t, okAttrs, semconv.GenAIRequestMaxTokensKey, 512)
	if v, ok := okAttrs[semconv.GenAIRequestTemperatureKey]; !ok || v.AsFloat64() != 0.25 {
		t.Errorf("temperature = %v, want 0.25", v)
	}
	if v, ok := okAttrs[semconv.GenAIRequestTopPKey]; !ok || v.AsFloat64() != 0.9 {
		t.Errorf("top_p = %v, want 0.9", v)
	}
	assertAttrInt(t, okAttrs, semconv.GenAIUsageInputTokensKey, 100)
	assertAttrInt(t, okAttrs, semconv.GenAIUsageOutputTokensKey, 40)
	assertAttrInt(t, okAttrs, semconv.GenAIUsageCacheReadInputTokensKey, 25)
	assertAttrInt(t, okAttrs, semconv.GenAIUsageCacheCreationInputTokensKey, 15)
	assertAttrInt(t, okAttrs, semconv.GenAIUsageReasoningOutputTokensKey, 12)
	if v, ok := okAttrs[semconv.GenAIResponseTimeToFirstChunkKey]; !ok || v.AsFloat64() < 0 {
		t.Errorf("ttft attr = %v (present=%v), want >= 0", v, ok)
	}

	metrics := h.collectMetrics(t)
	ttftMetric, ok := metrics["gen_ai.client.operation.time_to_first_chunk"]
	if !ok {
		t.Fatal("missing gen_ai.client.operation.time_to_first_chunk metric")
	}
	ttftHist, ok := ttftMetric.Data.(metricdata.Histogram[float64])
	if !ok || len(ttftHist.DataPoints) != 1 {
		t.Fatalf("ttft histogram data points = %#v, want 1", ttftMetric.Data)
	}
	if ttftHist.DataPoints[0].Count != 1 {
		t.Errorf("ttft count = %d, want 1", ttftHist.DataPoints[0].Count)
	}
}

// S6: Tool outcomes (completed, denied, not_found, budget_exceeded) and subagent AsTool nesting + timeout exemption.
func TestTracer_S6_ToolOutcomesAndSubagentNesting(t *testing.T) {
	t.Run("executed, denied, not_found, and budget_exceeded tools", func(t *testing.T) {
		h := newTestHarness(t)

		type pingInput struct {
			Value string `json:"value"`
		}
		pingTool := tool.MustNew(tool.Config[pingInput, string]{
			ID:          "ping",
			Description: "Returns pong",
			Execute: func(_ context.Context, in pingInput) (string, error) {
				return "pong:" + in.Value, nil
			},
		})

		stepIdx := 0
		model := &staticModel{
			id:       "mock-model",
			provider: "mock",
			generate: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
				stepIdx++
				if stepIdx == 1 {
					msg := llm.AssistantMessageWithParts(
						llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "blocked", Input: json.RawMessage(`{}`)}),
						llm.NewToolCallPart(llm.ToolCall{CallID: "c2", Name: "ghost", Input: json.RawMessage(`{}`)}),
						llm.NewToolCallPart(llm.ToolCall{CallID: "c3", Name: "ping", Input: json.RawMessage(`{"value":"a"}`)}),
						llm.NewToolCallPart(llm.ToolCall{CallID: "c4", Name: "ping", Input: json.RawMessage(`{"value":"b"}`)}),
					)
					return &llm.Response{
						Message:      msg,
						FinishReason: llm.FinishReasonTool,
					}, nil
				}
				return &llm.Response{
					Message:      llm.AssistantMessage("done"),
					FinishReason: llm.FinishReasonStop,
				}, nil
			},
		}

		a, err := agent.New(agent.Config{
			Name:             "tool-runner",
			Model:            model,
			Tools:            []tool.Tool{pingTool},
			Tracer:           h.tracer,
			MaxParallelTools: 1,
			Budget:           agent.Budget{MaxToolCalls: 1},
			Policy: agent.Hooks{
				OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
					if req.Call.Name == "blocked" {
						return agent.Deny, nil
					}
					return agent.Allow, nil
				},
			},
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		_, err = a.Generate(context.Background(), "run tools")
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("Generate err = %v, want ErrBudgetExceeded", err)
		}

		toolSpans := findSpansByOp(h.recorder.Ended(), "execute_tool")
		if len(toolSpans) != 4 {
			t.Fatalf("execute_tool spans = %d, want 4", len(toolSpans))
		}

		want := []struct {
			name    string
			callID  string
			outcome string
			status  codes.Code
			errType string
			desc    string
		}{
			{name: "execute_tool blocked", callID: "c1", outcome: "denied", status: codes.Error, errType: "tool_denied"},
			{name: "execute_tool ghost", callID: "c2", outcome: "not_found", status: codes.Error, errType: "tool_not_found"},
			{name: "execute_tool ping", callID: "c3", outcome: "completed", status: codes.Unset, desc: "Returns pong"},
			{name: "execute_tool ping", callID: "c4", outcome: "budget_exceeded", status: codes.Error, errType: "budget_exceeded", desc: "Returns pong"},
		}
		for i, w := range want {
			sp := toolSpans[i]
			if sp.Name() != w.name {
				t.Errorf("tool[%d] name = %q, want %q", i, sp.Name(), w.name)
			}
			if sp.SpanKind() != trace.SpanKindInternal {
				t.Errorf("tool[%d] kind = %v, want Internal", i, sp.SpanKind())
			}
			if sp.Status().Code != w.status {
				t.Errorf("tool[%d] status = %v, want %v", i, sp.Status().Code, w.status)
			}
			attrs := attrMap(sp.Attributes())
			assertAttrString(t, attrs, semconv.GenAIToolCallIDKey, w.callID)
			assertAttrString(t, attrs, attribute.Key("gojent.tool.outcome"), w.outcome)
			if w.desc != "" {
				assertAttrString(t, attrs, semconv.GenAIToolDescriptionKey, w.desc)
			}
			if w.errType != "" {
				assertAttrString(t, attrs, semconv.ErrorTypeKey, w.errType)
			}
		}
	})

	t.Run("subagent AsTool nesting and WithoutDefaultToolTimeout exemption", func(t *testing.T) {
		h := newTestHarness(t)

		var childObservedDeadline bool
		exemptTool := agent.WithoutDefaultToolTimeout(tool.MustNew(tool.Config[struct {
			X string `json:"x"`
		}, string]{
			ID: "exempt_leaf",
			Execute: func(ctx context.Context, in struct {
				X string `json:"x"`
			}) (string, error) {
				_, childObservedDeadline = ctx.Deadline()
				return in.X, nil
			},
		}))

		var subagentModelObservedDeadline bool
		var childStep int
		childAgentModel := &staticModel{
			id:       "child-model",
			provider: "mock",
			generate: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
				if _, ok := ctx.Deadline(); ok {
					subagentModelObservedDeadline = true
				}
				childStep++
				if childStep == 1 {
					return &llm.Response{
						Message: llm.AssistantMessageWithParts(
							llm.NewToolCallPart(llm.ToolCall{
								CallID: "leaf-1",
								Name:   "exempt_leaf",
								Input:  json.RawMessage(`{"x":"ok"}`),
							}),
						),
						FinishReason: llm.FinishReasonTool,
					}, nil
				}
				return &llm.Response{
					Message:      llm.AssistantMessage("child finished"),
					FinishReason: llm.FinishReasonStop,
				}, nil
			},
		}

		childAgent, err := agent.New(agent.Config{
			Name:        "worker",
			Description: "Child worker",
			Model:       childAgentModel,
			Tools:       []tool.Tool{exemptTool},
			ToolTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("child agent.New: %v", err)
		}

		var parentStep int
		parentModel := &staticModel{
			id:       "parent-model",
			provider: "mock",
			generate: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
				parentStep++
				if parentStep == 1 {
					return &llm.Response{
						Message: llm.AssistantMessageWithParts(
							llm.NewToolCallPart(llm.ToolCall{
								CallID: "sub-call-1",
								Name:   "worker",
								Input:  json.RawMessage(`{"prompt":"do work"}`),
							}),
						),
						FinishReason: llm.FinishReasonTool,
					}, nil
				}
				return &llm.Response{
					Message:      llm.AssistantMessage("parent finished"),
					FinishReason: llm.FinishReasonStop,
				}, nil
			},
		}

		parentAgent, err := agent.New(agent.Config{
			Name:        "coordinator",
			Model:       parentModel,
			Tools:       []tool.Tool{childAgent.AsTool()},
			Tracer:      h.tracer,
			ToolTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("parent agent.New: %v", err)
		}

		resp, err := parentAgent.Generate(context.Background(), "start")
		if err != nil {
			t.Fatalf("parent Generate: %v", err)
		}
		if resp.Text != "parent finished" {
			t.Fatalf("resp.Text = %q", resp.Text)
		}
		if subagentModelObservedDeadline {
			t.Error("subagent AsTool observed a ToolTimeout deadline despite WithoutDefaultToolTimeout")
		}
		if childObservedDeadline {
			t.Error("exempt leaf tool observed a ToolTimeout deadline despite WithoutDefaultToolTimeout")
		}

		spans := h.recorder.Ended()
		parentRun, ok := findSpanByName(spans, "invoke_agent coordinator")
		if !ok {
			t.Fatal("missing invoke_agent coordinator span")
		}
		subToolSpan, ok := findSpanByName(spans, "execute_tool worker")
		if !ok {
			t.Fatal("missing execute_tool worker span")
		}
		childRun, ok := findSpanByName(spans, "invoke_agent worker")
		if !ok {
			t.Fatal("missing invoke_agent worker span")
		}

		if subToolSpan.Parent().SpanID() != parentRun.SpanContext().SpanID() {
			t.Errorf("execute_tool worker parent = %s, want %s", subToolSpan.Parent().SpanID(), parentRun.SpanContext().SpanID())
		}
		if childRun.Parent().SpanID() != subToolSpan.SpanContext().SpanID() {
			t.Errorf("invoke_agent worker parent = %s, want execute_tool worker %s", childRun.Parent().SpanID(), subToolSpan.SpanContext().SpanID())
		}
		assertAttrInt(t, attrMap(childRun.Attributes()), attribute.Key("gojent.agent.depth"), 1)
	})
}

// S7: Multi-step streaming run with tool calls records token usage, operation duration, and TTFT metrics.
func TestTracer_S7_MetricsMultiStep(t *testing.T) {
	h := newTestHarness(t)

	type lookupIn struct {
		Query string `json:"query"`
	}
	lookup := tool.MustNew(tool.Config[lookupIn, string]{
		ID: "lookup",
		Execute: func(_ context.Context, in lookupIn) (string, error) {
			return "result:" + in.Query, nil
		},
	})

	callNum := 0
	model := &streamModel{
		id:       "gpt-4.1-mini",
		provider: "openai",
		stream: func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
			callNum++
			if callNum == 1 {
				return llm.NewSliceStream(ctx, []llm.StreamEvent{
					llm.MessageStart{ID: "m1", Model: "gpt-4.1-mini"},
					llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{CallID: "tc1", Name: "lookup"})},
					llm.PartDelta{Index: 0, Kind: llm.PartTypeToolCall, Call: &llm.ToolCallDelta{
						CallID:        "tc1",
						Name:          "lookup",
						InputSnapshot: json.RawMessage(`{"query":"go"}`),
					}},
					llm.PartEnd{Index: 0},
					llm.MessageEnd{
						FinishReason: llm.FinishReasonTool,
						Usage: llm.Usage{
							PromptTokens:     50,
							CompletionTokens: 20,
							TotalTokens:      70,
							CachedTokens:     10,
							CacheWriteTokens: 5,
							ReasoningTokens:  3,
						},
					},
				}), nil
			}
			return llm.NewSliceStream(ctx, []llm.StreamEvent{
				llm.MessageStart{ID: "m2", Model: "gpt-4.1-mini"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "all done"},
				llm.PartEnd{Index: 0},
				llm.MessageEnd{
					FinishReason: llm.FinishReasonStop,
					Usage: llm.Usage{
						PromptTokens:     80,
						CompletionTokens: 30,
						TotalTokens:      110,
					},
				},
			}), nil
		},
	}

	a, err := agent.New(agent.Config{
		Name:   "metrics-agent",
		Model:  model,
		Tools:  []tool.Tool{lookup},
		Tracer: h.tracer,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	if _, err := a.Generate(context.Background(), "find go"); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	metrics := h.collectMetrics(t)

	tokMetric, ok := metrics["gen_ai.client.token.usage"]
	if !ok {
		t.Fatal("missing gen_ai.client.token.usage metric")
	}
	tokHist, ok := tokMetric.Data.(metricdata.Histogram[int64])
	if !ok {
		t.Fatalf("token usage data type = %T, want Histogram[int64]", tokMetric.Data)
	}
	sumByTokenType := make(map[string]int64)
	for _, dp := range tokHist.DataPoints {
		tt, _ := dp.Attributes.Value(semconv.GenAITokenTypeKey)
		sumByTokenType[tt.AsString()] += dp.Sum
		op, _ := dp.Attributes.Value(semconv.GenAIOperationNameKey)
		if op.AsString() != "chat" {
			t.Errorf("token usage op = %q, want chat", op.AsString())
		}
		prov, _ := dp.Attributes.Value(semconv.GenAIProviderNameKey)
		if prov.AsString() != "openai" {
			t.Errorf("token usage provider = %q, want openai", prov.AsString())
		}
	}
	wantTokens := map[string]int64{
		"input":          130,
		"output":         50,
		"cache_read":     10,
		"cache_creation": 5,
		"reasoning":      3,
	}
	for k, wantSum := range wantTokens {
		if sumByTokenType[k] != wantSum {
			t.Errorf("token type %q sum = %d, want %d", k, sumByTokenType[k], wantSum)
		}
	}

	durMetric, ok := metrics["gen_ai.client.operation.duration"]
	if !ok {
		t.Fatal("missing gen_ai.client.operation.duration metric")
	}
	durHist, ok := durMetric.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("operation duration data type = %T, want Histogram[float64]", durMetric.Data)
	}
	countByOp := make(map[string]uint64)
	for _, dp := range durHist.DataPoints {
		op, _ := dp.Attributes.Value(semconv.GenAIOperationNameKey)
		countByOp[op.AsString()] += dp.Count
		if op.AsString() == "execute_tool" {
			tn, _ := dp.Attributes.Value(semconv.GenAIToolNameKey)
			if tn.AsString() != "lookup" {
				t.Errorf("execute_tool duration tool name = %q, want lookup", tn.AsString())
			}
		}
	}
	if countByOp["invoke_agent"] != 1 || countByOp["chat"] != 2 || countByOp["execute_tool"] != 1 {
		t.Errorf("duration counts by op = %v, want invoke_agent=1 chat=2 execute_tool=1", countByOp)
	}

	ttftMetric, ok := metrics["gen_ai.client.operation.time_to_first_chunk"]
	if !ok {
		t.Fatal("missing gen_ai.client.operation.time_to_first_chunk metric")
	}
	ttftHist := ttftMetric.Data.(metricdata.Histogram[float64])
	if len(ttftHist.DataPoints) != 1 || ttftHist.DataPoints[0].Count != 2 {
		t.Errorf("ttft data points = %+v, want 1 point with count 2", ttftHist.DataPoints)
	}
}

// S9: Fail-closed content capture (default OFF) and opt-in UTF-8 safe truncation omitting FilePart blobs.
func TestTracer_S9_ContentCaptureFailClosedAndTruncation(t *testing.T) {
	secretBinary := []byte("\x89PNG\r\n\x1a\nSECRET_BINARY_BLOB")
	secretURL := "https://private.example/secret.png"
	secretFileID := "file_secret_123"

	runWithContent := func(t *testing.T, opts ...telemetry.Option) []sdktrace.ReadOnlySpan {
		t.Helper()
		h := newTestHarness(t, opts...)

		fileTool := tool.MustNew(tool.Config[struct {
			Text string `json:"text"`
		}, tool.Result]{
			ID: "file_tool",
			Execute: func(_ context.Context, in struct {
				Text string `json:"text"`
			}) (tool.Result, error) {
				part := llm.FileFromBytes(secretBinary, "image/png")
				res := llm.NewTextPart("tool-text:" + in.Text)
				return tool.Result{Content: []llm.Part{res, part}}, nil
			},
		})

		step := 0
		model := &staticModel{
			id:       "mock-model",
			provider: "mock",
			generate: func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
				step++
				if step == 1 {
					return &llm.Response{
						Message: llm.AssistantMessageWithParts(
							llm.NewReasoningPart("secret-reasoning-héllo 🌍世界"),
							llm.NewToolCallPart(llm.ToolCall{
								CallID: "tc-1",
								Name:   "file_tool",
								Input:  json.RawMessage(`{"text":"héllo 🌍世界"}`),
							}),
						),
						FinishReason: llm.FinishReasonTool,
					}, nil
				}
				return &llm.Response{
					Message: llm.AssistantMessageWithParts(
						llm.NewTextPart("final-output-héllo 🌍世界"),
						llm.NewRefusalPart("partial-refusal"),
					),
					FinishReason: llm.FinishReasonStop,
				}, nil
			},
		}

		a, err := agent.New(agent.Config{
			Name:         "content-agent",
			Instructions: "secret-system-instructions-héllo 🌍世界",
			Model:        model,
			Tools:        []tool.Tool{fileTool},
			Tracer:       h.tracer,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		userMsg := llm.UserMessageWithParts(
			llm.NewTextPart("secret-user-prompt-héllo 🌍世界"),
			llm.FileFromBytes(secretBinary, "image/png"),
			llm.FileFromURL(secretURL, "image/png"),
			llm.FileFromID(secretFileID, "application/pdf"),
		)
		if _, err := a.GenerateMessages(context.Background(), []llm.Message{userMsg}); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		return h.recorder.Ended()
	}

	t.Run("default off emits zero content attributes", func(t *testing.T) {
		spans := runWithContent(t)
		forbiddenKeys := []attribute.Key{
			semconv.GenAISystemInstructionsKey,
			semconv.GenAIInputMessagesKey,
			semconv.GenAIOutputMessagesKey,
			semconv.GenAIToolCallArgumentsKey,
			semconv.GenAIToolCallResultKey,
		}
		for _, sp := range spans {
			attrs := attrMap(sp.Attributes())
			for _, k := range forbiddenKeys {
				if v, ok := attrs[k]; ok {
					t.Errorf("span %q unexpectedly emitted %q = %q when capture is off", sp.Name(), k, v.AsString())
				}
			}
		}
	})

	t.Run("opt-in capture truncates JSON and plain strings within byte limit and omits binary blobs", func(t *testing.T) {
		const maxBytes = 70
		spans := runWithContent(t,
			telemetry.WithCaptureContent(true),
			telemetry.WithMaxContentBytes(maxBytes),
		)

		jsonKeys := []attribute.Key{
			semconv.GenAISystemInstructionsKey,
			semconv.GenAIInputMessagesKey,
			semconv.GenAIOutputMessagesKey,
		}
		plainKeys := []attribute.Key{
			semconv.GenAIToolCallArgumentsKey,
			semconv.GenAIToolCallResultKey,
		}
		var seenAny bool
		for _, sp := range spans {
			for _, kv := range sp.Attributes() {
				val := kv.Value.AsString()
				if strings.Contains(val, "SECRET_BINARY_BLOB") ||
					strings.Contains(val, secretURL) ||
					strings.Contains(val, secretFileID) {
					t.Errorf("span %q attr %q leaked binary/file payload: %q", sp.Name(), kv.Key, val)
				}
			}
			attrs := attrMap(sp.Attributes())
			for _, k := range jsonKeys {
				v, ok := attrs[k]
				if !ok {
					continue
				}
				seenAny = true
				s := v.AsString()
				if len(s) > maxBytes {
					t.Errorf("span %q attr %q length = %d > %d (%q)", sp.Name(), k, len(s), maxBytes, s)
				}
				if !utf8.ValidString(s) {
					t.Errorf("span %q attr %q is invalid UTF-8: %q", sp.Name(), k, s)
				}
				var parsed []any
				if err := json.Unmarshal([]byte(s), &parsed); err != nil {
					t.Errorf("span %q attr %q is not valid JSON after truncation: %v (%q)", sp.Name(), k, err, s)
				}
			}
			for _, k := range plainKeys {
				v, ok := attrs[k]
				if !ok {
					continue
				}
				seenAny = true
				s := v.AsString()
				if len(s) > maxBytes {
					t.Errorf("span %q attr %q length = %d > %d (%q)", sp.Name(), k, len(s), maxBytes, s)
				}
				if !utf8.ValidString(s) {
					t.Errorf("span %q attr %q is invalid UTF-8: %q", sp.Name(), k, s)
				}
			}
		}
		if !seenAny {
			t.Fatal("expected content attributes when WithCaptureContent(true)")
		}

		// Verify all 5 content attribute keys were populated across run, model (chat), and tool spans.
		runSpan, _ := findSpanByName(spans, "invoke_agent content-agent")
		runAttrs := attrMap(runSpan.Attributes())
		for _, k := range jsonKeys {
			v, ok := runAttrs[k]
			if !ok {
				t.Errorf("invoke_agent span missing %q", k)
				continue
			}
			if !strings.Contains(v.AsString(), "...") {
				t.Errorf("invoke_agent span attr %q should be truncated with ellipsis under %d-byte cap: %q", k, maxBytes, v.AsString())
			}
		}

		chatSpans := findSpansByOp(spans, "chat")
		if len(chatSpans) == 0 {
			t.Fatal("expected chat spans")
		}
		chatAttrs := attrMap(chatSpans[0].Attributes())
		for _, k := range []attribute.Key{
			semconv.GenAIInputMessagesKey,
			semconv.GenAIOutputMessagesKey,
		} {
			if _, ok := chatAttrs[k]; !ok {
				t.Errorf("chat span missing %q", k)
			}
		}

		toolSpans := findSpansByOp(spans, "execute_tool")
		if len(toolSpans) != 1 {
			t.Fatalf("execute_tool spans = %d, want 1", len(toolSpans))
		}
		toolAttrs := attrMap(toolSpans[0].Attributes())
		if v, ok := toolAttrs[semconv.GenAIToolCallArgumentsKey]; !ok || v.AsString() == "" || len(v.AsString()) > maxBytes {
			t.Errorf("execute_tool arguments = (ok=%v, %q), want non-empty <= %d bytes", ok, v.AsString(), maxBytes)
		}
		if v, ok := toolAttrs[semconv.GenAIToolCallResultKey]; !ok || v.AsString() == "" || len(v.AsString()) > maxBytes {
			t.Errorf("execute_tool result = (ok=%v, %q), want non-empty <= %d bytes", ok, v.AsString(), maxBytes)
		}
	})

	t.Run("tiny budget omits JSON attributes that cannot fit and truncates plain tool payloads", func(t *testing.T) {
		const tiny = 24
		spans := runWithContent(t,
			telemetry.WithCaptureContent(true),
			telemetry.WithMaxContentBytes(tiny),
		)
		for _, sp := range spans {
			attrs := attrMap(sp.Attributes())
			for _, k := range []attribute.Key{
				semconv.GenAISystemInstructionsKey,
				semconv.GenAIInputMessagesKey,
				semconv.GenAIOutputMessagesKey,
			} {
				if v, ok := attrs[k]; ok {
					s := v.AsString()
					if len(s) > tiny || !json.Valid([]byte(s)) {
						t.Errorf("span %q attr %q invalid under tiny cap %d: %q", sp.Name(), k, tiny, s)
					}
				}
			}
		}
		toolSpans := findSpansByOp(spans, "execute_tool")
		if len(toolSpans) != 1 {
			t.Fatalf("execute_tool spans = %d, want 1", len(toolSpans))
		}
		toolAttrs := attrMap(toolSpans[0].Attributes())
		for _, k := range []attribute.Key{semconv.GenAIToolCallArgumentsKey, semconv.GenAIToolCallResultKey} {
			v, ok := toolAttrs[k]
			if !ok {
				t.Errorf("execute_tool missing %q", k)
				continue
			}
			s := v.AsString()
			if len(s) > tiny || !utf8.ValidString(s) || !strings.HasSuffix(s, "...") {
				t.Errorf("execute_tool %q = %q (len=%d), want valid UTF-8 <=%d ending with ...", k, s, len(s), tiny)
			}
		}
	})

	t.Run("untruncated opt-in messages and instructions serialize as valid GenAI JSON", func(t *testing.T) {
		spans := runWithContent(t,
			telemetry.WithCaptureContent(true),
			telemetry.WithMaxContentBytes(4096),
		)
		runSpan, _ := findSpanByName(spans, "invoke_agent content-agent")
		instVal, ok := attrMap(runSpan.Attributes())[semconv.GenAISystemInstructionsKey]
		if !ok {
			t.Fatal("invoke_agent missing gen_ai.system_instructions")
		}
		var parsedInst []map[string]any
		if err := json.Unmarshal([]byte(instVal.AsString()), &parsedInst); err != nil {
			t.Fatalf("gen_ai.system_instructions is not valid JSON: %v (%q)", err, instVal.AsString())
		}
		if len(parsedInst) != 1 || parsedInst[0]["type"] != "text" {
			t.Fatalf("unexpected gen_ai.system_instructions payload: %+v", parsedInst)
		}

		chatSpans := findSpansByOp(spans, "chat")
		if len(chatSpans) < 2 {
			t.Fatalf("chat spans = %d, want >= 2", len(chatSpans))
		}
		var parsedIn []map[string]any
		inVal, ok := attrMap(chatSpans[0].Attributes())[semconv.GenAIInputMessagesKey]
		if !ok {
			t.Fatal("chat[0] missing gen_ai.input.messages")
		}
		if err := json.Unmarshal([]byte(inVal.AsString()), &parsedIn); err != nil {
			t.Fatalf("chat[0] gen_ai.input.messages is not valid JSON: %v (%q)", err, inVal.AsString())
		}
		if len(parsedIn) == 0 {
			t.Fatal("parsed gen_ai.input.messages is empty")
		}
		var parsedOut []map[string]any
		outVal, ok := attrMap(chatSpans[0].Attributes())[semconv.GenAIOutputMessagesKey]
		if !ok {
			t.Fatal("chat[0] missing gen_ai.output.messages")
		}
		if err := json.Unmarshal([]byte(outVal.AsString()), &parsedOut); err != nil {
			t.Fatalf("chat[0] gen_ai.output.messages is not valid JSON: %v (%q)", err, outVal.AsString())
		}
		parts, ok := parsedOut[0]["parts"].([]any)
		if !ok || len(parts) == 0 {
			t.Fatalf("chat[0] output message missing parts: %+v", parsedOut)
		}
	})
}

func TestTracer_GlobalProviderFallbackAndOptions(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevMP := otel.GetMeterProvider()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
	})

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := metric.NewManualReader()
	mp := metric.NewMeterProvider(metric.WithReader(reader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})

	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)

	tracer := telemetry.MustNew(
		nil,
		telemetry.WithTracerProvider(nil),
		telemetry.WithMeterProvider(nil),
		telemetry.WithMaxContentBytes(-10),
		telemetry.WithInstrumentationVersion("0.5.0"),
	)

	a, err := agent.New(agent.Config{
		Name:   "global-agent",
		Model:  newSimpleModel("ok"),
		Tracer: tracer,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := a.Generate(context.Background(), "hello"); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	spans := recorder.Ended()
	if len(spans) == 0 {
		t.Fatal("expected spans recorded via global TracerProvider fallback")
	}
	if got := spans[0].InstrumentationScope().Version; got != "0.5.0" {
		t.Errorf("scope version = %q, want 0.5.0", got)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(rm.ScopeMetrics) == 0 {
		t.Fatal("expected metrics recorded via global MeterProvider fallback")
	}
	if got := rm.ScopeMetrics[0].Scope.Version; got != "0.5.0" {
		t.Errorf("metric scope version = %q, want 0.5.0", got)
	}
}

func TestTracer_NilAndDirectCallsSafe(t *testing.T) {
	var nilTracer *telemetry.Tracer
	ctx, end := nilTracer.StartRun(context.Background(), agent.RunTraceStart{Agent: "x"})
	if ctx == nil || end != nil {
		t.Fatalf("nil tracer StartRun = (ctxNil=%v, endNil=%v), want (false, true)", ctx == nil, end == nil)
	}

	// Ensure noop providers work cleanly without errors.
	tracer, err := telemetry.New(
		telemetry.WithTracerProvider(tracenoop.NewTracerProvider()),
		telemetry.WithMeterProvider(noop.NewMeterProvider()),
	)
	if err != nil {
		t.Fatalf("telemetry.New(noop): %v", err)
	}

	now := time.Now()
	_, endModel := tracer.StartModel(context.Background(), agent.ModelTraceStart{
		StartedAt: now,
		Info:      llm.Info{Provider: "custom-prov", Model: "m-1"},
	})
	endModel(agent.ModelTraceEnd{
		FirstTokenAt: now.Add(25 * time.Millisecond),
		Err:          context.DeadlineExceeded,
	})

	// Verify empty name fallbacks and tiny maxContentBytes UTF-8 safety:
	// JSON instructions that cannot fit in 2 bytes are cleanly omitted, while
	// plain tool arguments truncate to valid UTF-8 <= 2 bytes.
	h := newTestHarness(t, telemetry.WithCaptureContent(true), telemetry.WithMaxContentBytes(2))
	_, endRun := h.tracer.StartRun(context.Background(), agent.RunTraceStart{
		Instructions: "héllo",
	})
	endRun(agent.RunTraceEnd{})
	_, endM := h.tracer.StartModel(context.Background(), agent.ModelTraceStart{})
	endM(agent.ModelTraceEnd{})
	_, endT := h.tracer.StartTool(context.Background(), agent.ToolTraceStart{
		Call: tool.Call{Arguments: json.RawMessage("héllo")},
	})
	endT(agent.ToolTraceEnd{})

	spans := h.recorder.Ended()
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(spans))
	}
	if spans[0].Name() != "invoke_agent" || spans[1].Name() != "chat" || spans[2].Name() != "execute_tool" {
		t.Errorf("fallback span names = [%q, %q, %q]", spans[0].Name(), spans[1].Name(), spans[2].Name())
	}
	runAttrs := attrMap(spans[0].Attributes())
	if v, ok := runAttrs[semconv.GenAISystemInstructionsKey]; ok {
		t.Errorf("expected gen_ai.system_instructions omitted when minimum JSON cannot fit in 2 bytes, got %q", v.AsString())
	}
	toolAttrs := attrMap(spans[2].Attributes())
	argVal, ok := toolAttrs[semconv.GenAIToolCallArgumentsKey]
	if !ok || argVal.AsString() == "" {
		t.Fatalf("expected non-empty gen_ai.tool.call.arguments, got ok=%v val=%q", ok, argVal.AsString())
	}
	if v := argVal.AsString(); len(v) > 2 || !utf8.ValidString(v) {
		t.Errorf("tiny maxContentBytes tool args = %q (len=%d)", v, len(v))
	}
}

type panickingMarshaler struct{}

func (panickingMarshaler) MarshalJSON() ([]byte, error) {
	panic("MarshalJSON must not be called by telemetry end hook")
}

type customErrorTypeErr struct {
	label string
}

func (e customErrorTypeErr) Error() string     { return "custom failure" }
func (e customErrorTypeErr) ErrorType() string { return e.label }

func TestTracer_EdgeHardening(t *testing.T) {
	t.Run("math.MaxInt content budget does not overflow or panic", func(t *testing.T) {
		h := newTestHarness(t, telemetry.WithCaptureContent(true), telemetry.WithMaxContentBytes(math.MaxInt))
		_, endRun := h.tracer.StartRun(context.Background(), agent.RunTraceStart{
			Agent:        "maxint",
			Instructions: "hello",
			Input:        []llm.Message{llm.UserMessage("world")},
		})
		endRun(agent.RunTraceEnd{Response: &agent.Response{Text: "ok"}})
		_, endTool := h.tracer.StartTool(context.Background(), agent.ToolTraceStart{
			Call: tool.Call{ID: "c1", Name: "t1", Arguments: json.RawMessage(`{"k":"v"}`)},
		})
		endTool(agent.ToolTraceEnd{Outcome: agent.ToolOutcomeCompleted})

		spans := h.recorder.Ended()
		if len(spans) != 2 {
			t.Fatalf("spans = %d, want 2", len(spans))
		}
		runAttrs := attrMap(spans[0].Attributes())
		if _, ok := runAttrs[semconv.GenAIInputMessagesKey]; !ok {
			t.Error("math.MaxInt budget dropped gen_ai.input.messages")
		}
		toolAttrs := attrMap(spans[1].Attributes())
		assertAttrString(t, toolAttrs, semconv.GenAIToolCallArgumentsKey, `{"k":"v"}`)
	})

	t.Run("leading whitespace padded JSON tool args still emit under small cap", func(t *testing.T) {
		h := newTestHarness(t, telemetry.WithCaptureContent(true), telemetry.WithMaxContentBytes(24))
		padded := json.RawMessage(strings.Repeat(" ", 40) + `{"a":1}`)
		_, endTool := h.tracer.StartTool(context.Background(), agent.ToolTraceStart{
			Call: tool.Call{ID: "c1", Name: "t1", Arguments: padded},
		})
		endTool(agent.ToolTraceEnd{Outcome: agent.ToolOutcomeCompleted})

		spans := h.recorder.Ended()
		assertAttrString(t, attrMap(spans[0].Attributes()), semconv.GenAIToolCallArgumentsKey, `{"a":1}`)
	})

	t.Run("huge tool CallID is bounded and does not break JSON budget", func(t *testing.T) {
		const maxBytes = 64
		h := newTestHarness(t, telemetry.WithCaptureContent(true), telemetry.WithMaxContentBytes(maxBytes))
		hugeCall := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.Part{
				llm.NewToolCallPart(llm.ToolCall{
					CallID: strings.Repeat("x", 10000),
					Name:   "lookup",
					Input:  json.RawMessage(`{}`),
				}),
			},
		}
		_, endM := h.tracer.StartModel(context.Background(), agent.ModelTraceStart{
			Model:   "m",
			Request: &llm.Request{Messages: []llm.Message{hugeCall}},
		})
		endM(agent.ModelTraceEnd{})

		spans := h.recorder.Ended()
		if v, ok := attrMap(spans[0].Attributes())[semconv.GenAIInputMessagesKey]; ok {
			if len(v.AsString()) > maxBytes || !json.Valid([]byte(v.AsString())) {
				t.Errorf("oversized CallID broke budget or JSON validity: len=%d %q", len(v.AsString()), v.AsString())
			}
		}
	})

	t.Run("tool end hook does not re-marshal Result.Data when Content is empty", func(t *testing.T) {
		h := newTestHarness(t, telemetry.WithCaptureContent(true))
		_, endTool := h.tracer.StartTool(context.Background(), agent.ToolTraceStart{
			Call: tool.Call{ID: "c1", Name: "custom_data"},
		})
		endTool(agent.ToolTraceEnd{
			Outcome: agent.ToolOutcomeCompleted,
			Result:  &tool.Result{Data: panickingMarshaler{}},
		})
		if len(h.recorder.Ended()) != 1 {
			t.Fatalf("expected tool span to end without panicking")
		}
	})

	t.Run("unrecognized custom llm.Kind and custom ErrorType normalize to _OTHER", func(t *testing.T) {
		h := newTestHarness(t)
		_, endM1 := h.tracer.StartModel(context.Background(), agent.ModelTraceStart{Model: "m"})
		endM1(agent.ModelTraceEnd{Err: &llm.Error{Kind: llm.Kind("vendor_code_99999"), Err: errors.New("boom")}})

		_, endM2 := h.tracer.StartModel(context.Background(), agent.ModelTraceStart{Model: "m"})
		endM2(agent.ModelTraceEnd{Err: customErrorTypeErr{label: "high_cardinality_tenant_42"}})

		spans := h.recorder.Ended()
		if len(spans) != 2 {
			t.Fatalf("spans = %d, want 2", len(spans))
		}
		assertAttrString(t, attrMap(spans[0].Attributes()), semconv.ErrorTypeKey, "_OTHER")
		assertAttrString(t, attrMap(spans[1].Attributes()), semconv.ErrorTypeKey, "_OTHER")
	})

	t.Run("monotone truncation prefers ellipsis candidate around HTML-escaped runes", func(t *testing.T) {
		h := newTestHarness(t, telemetry.WithCaptureContent(true), telemetry.WithMaxContentBytes(34))
		_, endRun := h.tracer.StartRun(context.Background(), agent.RunTraceStart{
			Agent:        "mono",
			Instructions: "aa<aa",
		})
		endRun(agent.RunTraceEnd{})

		spans := h.recorder.Ended()
		assertAttrString(t, attrMap(spans[0].Attributes()), semconv.GenAISystemInstructionsKey, `[{"type":"text","content":"a..."}]`)
	})

	t.Run("file-only message does not consume budget from following text message", func(t *testing.T) {
		h := newTestHarness(t, telemetry.WithCaptureContent(true), telemetry.WithMaxContentBytes(61))
		fileOnly := llm.UserMessageWithParts(llm.FileFromBytes([]byte("secret-bytes"), "image/png"))
		_, endRun := h.tracer.StartRun(context.Background(), agent.RunTraceStart{
			Agent: "file-budget",
			Input: []llm.Message{fileOnly, llm.UserMessage("hello")},
		})
		endRun(agent.RunTraceEnd{})

		spans := h.recorder.Ended()
		got, ok := attrMap(spans[0].Attributes())[semconv.GenAIInputMessagesKey]
		if !ok {
			t.Fatal("expected gen_ai.input.messages to retain hello after file-only message")
		}
		if got.AsString() != `[{"role":"user","parts":[{"type":"text","content":"hello"}]}]` {
			t.Errorf("gen_ai.input.messages = %q", got.AsString())
		}
	})
}

func TestTracer_ToolErrorTerminatedIdempotencyAndZeroTokenNoise(t *testing.T) {
	t.Run("terminated and error tool outcomes record expected outcome and error.type", func(t *testing.T) {
		h := newTestHarness(t)

		failTool := tool.MustNew(tool.Config[struct{}, string]{
			ID: "fail_tool",
			Execute: func(context.Context, struct{}) (string, error) {
				return "", errors.New("boom")
			},
		})
		termTool := tool.MustNew(tool.Config[struct{}, string]{
			ID: "term_tool",
			Execute: func(context.Context, struct{}) (string, error) {
				return "never", nil
			},
		})

		model := &staticModel{
			id:       "m",
			provider: "openai",
			generate: func(context.Context, *llm.Request) (*llm.Response, error) {
				return &llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.Part{
							llm.NewToolCallPart(llm.ToolCall{CallID: "c-err", Name: "fail_tool", Input: json.RawMessage(`{}`)}),
							llm.NewToolCallPart(llm.ToolCall{CallID: "c-term", Name: "term_tool", Input: json.RawMessage(`{}`)}),
						},
					},
					FinishReason: llm.FinishReasonTool,
				}, nil
			},
		}

		a, err := agent.New(agent.Config{
			Name:             "term-agent",
			Model:            model,
			Tools:            []tool.Tool{failTool, termTool},
			Tracer:           h.tracer,
			MaxParallelTools: 1,
			Policy: agent.Hooks{
				OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
					if req.Call.Name == "term_tool" {
						return agent.Terminate, nil
					}
					return agent.Allow, nil
				},
			},
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		_, err = a.Generate(context.Background(), "go")
		if !errors.Is(err, agent.ErrTerminated) {
			t.Fatalf("Generate err = %v, want ErrTerminated", err)
		}

		toolSpans := findSpansByOp(h.recorder.Ended(), "execute_tool")
		if len(toolSpans) != 2 {
			t.Fatalf("execute_tool spans = %d, want 2", len(toolSpans))
		}
		errAttrs := attrMap(toolSpans[0].Attributes())
		assertAttrString(t, errAttrs, attribute.Key("gojent.tool.outcome"), "error")
		if toolSpans[0].Status().Code != codes.Error {
			t.Errorf("fail_tool status = %v, want Error", toolSpans[0].Status().Code)
		}

		termAttrs := attrMap(toolSpans[1].Attributes())
		assertAttrString(t, termAttrs, attribute.Key("gojent.tool.outcome"), "terminated")
		assertAttrString(t, termAttrs, semconv.ErrorTypeKey, "terminated")
		if toolSpans[1].Status().Code != codes.Error {
			t.Errorf("term_tool status = %v, want Error", toolSpans[1].Status().Code)
		}
	})

	t.Run("direct end idempotency, non-streaming TTFT guard, and zero-token skip", func(t *testing.T) {
		h := newTestHarness(t)
		now := time.Now()

		_, endModel := h.tracer.StartModel(context.Background(), agent.ModelTraceStart{
			Streaming: false,
			Model:     "m-1",
			Info:      llm.Info{Provider: "openai", Model: "m-1"},
			StartedAt: now,
		})
		endPayload := agent.ModelTraceEnd{
			Response:     &llm.Response{Usage: llm.Usage{}},
			FirstTokenAt: now.Add(10 * time.Millisecond),
		}
		// Calling end twice must only record once.
		endModel(endPayload)
		endModel(endPayload)

		spans := h.recorder.Ended()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		attrs := attrMap(spans[0].Attributes())
		if _, ok := attrs[semconv.GenAIResponseTimeToFirstChunkKey]; ok {
			t.Error("non-streaming model span unexpectedly recorded TTFT attribute")
		}

		metrics := h.collectMetrics(t)
		if _, ok := metrics["gen_ai.client.token.usage"]; ok {
			t.Error("zero-token response should not record gen_ai.client.token.usage points")
		}
		if _, ok := metrics["gen_ai.client.operation.time_to_first_chunk"]; ok {
			t.Error("non-streaming model should not record TTFT metric")
		}
		durMetric, ok := metrics["gen_ai.client.operation.duration"]
		if !ok {
			t.Fatal("missing gen_ai.client.operation.duration metric")
		}
		hist := durMetric.Data.(metricdata.Histogram[float64])
		var total uint64
		for _, dp := range hist.DataPoints {
			total += dp.Count
		}
		if total != 1 {
			t.Errorf("duration count = %d, want 1 (end must be idempotent)", total)
		}
	})
}
