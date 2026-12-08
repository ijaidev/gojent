package telemetry

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/semconv/v1.41.0/genaiconv"
	"go.opentelemetry.io/otel/trace"
)

const (
	tokenTypeCacheRead     genaiconv.TokenTypeAttr = "cache_read"
	tokenTypeCacheCreation genaiconv.TokenTypeAttr = "cache_creation"
	tokenTypeReasoning     genaiconv.TokenTypeAttr = "reasoning"
)

var _ agent.Tracer = (*Tracer)(nil)

// Tracer implements agent.Tracer using OpenTelemetry GenAI semantic
// conventions for traces and metrics.
type Tracer struct {
	tracer           trace.Tracer
	opDuration       genaiconv.ClientOperationDuration
	tokenUsage       genaiconv.ClientTokenUsage
	timeToFirstChunk genaiconv.ClientOperationTimeToFirstChunk
	captureContent   bool
	maxContentBytes  int
}

// New constructs an OpenTelemetry-backed Tracer configured with opts.
func New(opts ...Option) (*Tracer, error) {
	cfg := resolveConfig(opts...)
	meter := newMeter(cfg)

	opDuration, err := genaiconv.NewClientOperationDuration(meter)
	if err != nil {
		return nil, err
	}
	tokenUsage, err := genaiconv.NewClientTokenUsage(meter)
	if err != nil {
		return nil, err
	}
	ttft, err := genaiconv.NewClientOperationTimeToFirstChunk(meter)
	if err != nil {
		return nil, err
	}

	return &Tracer{
		tracer:           newTraceTracer(cfg),
		opDuration:       opDuration,
		tokenUsage:       tokenUsage,
		timeToFirstChunk: ttft,
		captureContent:   cfg.captureContent,
		maxContentBytes:  cfg.maxContentBytes,
	}, nil
}

// MustNew constructs a Tracer like New and panics if metric instrument
// initialization fails.
func MustNew(opts ...Option) *Tracer {
	t, err := New(opts...)
	if err != nil {
		panic(err)
	}
	return t
}

// StartRun starts an invoke_agent span for one agent execution.
func (t *Tracer) StartRun(ctx context.Context, info agent.RunTraceStart) (traceCtx context.Context, end func(agent.RunTraceEnd)) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t == nil || t.tracer == nil {
		return ctx, nil
	}

	startedAt := info.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}

	spanName := "invoke_agent"
	if info.Agent != "" {
		spanName = "invoke_agent " + info.Agent
	}

	provider := normalizeProvider(info.Provider)
	attrs := make([]attribute.KeyValue, 0, 10)
	attrs = append(attrs,
		semconv.GenAIOperationNameInvokeAgent,
		attribute.Int("gojent.agent.depth", info.Ancestry.Depth),
	)
	if info.Agent != "" {
		attrs = append(attrs, semconv.GenAIAgentName(info.Agent))
	}
	if info.Description != "" {
		attrs = append(attrs, semconv.GenAIAgentDescription(info.Description))
	}
	if provider != "" {
		attrs = append(attrs, semconv.GenAIProviderNameKey.String(provider))
	}
	if info.Model != "" {
		attrs = append(attrs, semconv.GenAIRequestModel(info.Model))
	}
	if info.Session != nil && info.Session.ID != "" {
		attrs = append(attrs, semconv.GenAIConversationID(info.Session.ID))
	}
	if info.RunID != "" {
		attrs = append(attrs, attribute.String("gojent.run.id", info.RunID))
	}
	if t.captureContent {
		if instJSON := extractSystemInstructionsJSON(t.maxContentBytes, info.Instructions); instJSON != "" {
			attrs = append(attrs, semconv.GenAISystemInstructionsKey.String(instJSON))
		}
		if inputJSON := extractMessagesJSON(t.maxContentBytes, info.Input...); inputJSON != "" {
			attrs = append(attrs, semconv.GenAIInputMessagesKey.String(inputJSON))
		}
	}

	traceCtx, span := t.tracer.Start(ctx, spanName,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)

	var once sync.Once
	return traceCtx, func(endInfo agent.RunTraceEnd) {
		once.Do(func() {
			duration := max(time.Since(startedAt).Seconds(), 0)

			endAttrs := make([]attribute.KeyValue, 0, 10)
			if endInfo.Response != nil {
				endAttrs = appendUsageAttrs(endAttrs, endInfo.Response.Usage)
				if endInfo.Response.FinishReason != "" {
					endAttrs = append(endAttrs, semconv.GenAIResponseFinishReasons(string(endInfo.Response.FinishReason)))
				}
				endAttrs = append(endAttrs, attribute.Int("gojent.agent.steps", endInfo.Response.Steps))
				if t.captureContent {
					if outputJSON := extractRunOutputJSON(t.maxContentBytes, endInfo.Response); outputJSON != "" {
						endAttrs = append(endAttrs, semconv.GenAIOutputMessagesKey.String(outputJSON))
					}
				}
			}

			errType := recordSpanError(span, endInfo.Err, t.captureContent, t.maxContentBytes, &endAttrs)
			if len(endAttrs) > 0 {
				span.SetAttributes(endAttrs...)
			}

			metricAttrs := make([]attribute.KeyValue, 0, 5)
			metricAttrs = append(metricAttrs, semconv.GenAIOperationNameInvokeAgent)
			if info.Agent != "" {
				metricAttrs = append(metricAttrs, semconv.GenAIAgentName(info.Agent))
			}
			if provider != "" {
				metricAttrs = append(metricAttrs, semconv.GenAIProviderNameKey.String(provider))
			}
			if info.Model != "" {
				metricAttrs = append(metricAttrs, semconv.GenAIRequestModel(info.Model))
			}
			if errType != "" {
				metricAttrs = append(metricAttrs, semconv.ErrorTypeKey.String(errType))
			}
			t.opDuration.RecordSet(traceCtx, duration, attribute.NewSet(metricAttrs...))

			span.End()
		})
	}
}

// StartModel starts a chat client span for one model attempt.
func (t *Tracer) StartModel(ctx context.Context, info agent.ModelTraceStart) (traceCtx context.Context, end func(agent.ModelTraceEnd)) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t == nil || t.tracer == nil {
		return ctx, nil
	}

	startedAt := info.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}

	reqModel := info.Model
	if reqModel == "" {
		reqModel = info.Info.Model
	}
	spanName := "chat"
	if reqModel != "" {
		spanName = "chat " + reqModel
	}

	provider := normalizeProvider(info.Info.Provider)
	attrs := make([]attribute.KeyValue, 0, 10)
	attrs = append(attrs,
		semconv.GenAIOperationNameChat,
		attribute.Int("gojent.step", info.Step),
		attribute.Int("gojent.attempt", info.Attempt),
		attribute.Bool("gojent.streaming", info.Streaming),
	)
	if provider != "" {
		attrs = append(attrs, semconv.GenAIProviderNameKey.String(provider))
	}
	if reqModel != "" {
		attrs = append(attrs, semconv.GenAIRequestModel(reqModel))
	}
	if info.Request != nil {
		if info.Request.Temperature != nil {
			attrs = append(attrs, semconv.GenAIRequestTemperature(*info.Request.Temperature))
		}
		if info.Request.MaxTokens != nil {
			attrs = append(attrs, semconv.GenAIRequestMaxTokens(*info.Request.MaxTokens))
		}
		if info.Request.TopP != nil {
			attrs = append(attrs, semconv.GenAIRequestTopP(*info.Request.TopP))
		}
		if t.captureContent {
			if inputJSON := extractMessagesJSON(t.maxContentBytes, info.Request.Messages...); inputJSON != "" {
				attrs = append(attrs, semconv.GenAIInputMessagesKey.String(inputJSON))
			}
		}
	}

	traceCtx, span := t.tracer.Start(ctx, spanName,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)

	var once sync.Once
	return traceCtx, func(endInfo agent.ModelTraceEnd) {
		once.Do(func() {
			duration := max(time.Since(startedAt).Seconds(), 0)

			endAttrs := make([]attribute.KeyValue, 0, 12)
			var respModel string
			if endInfo.Response != nil {
				if endInfo.Response.ID != "" {
					endAttrs = append(endAttrs, semconv.GenAIResponseID(endInfo.Response.ID))
				}
				if endInfo.Response.Model != "" {
					respModel = endInfo.Response.Model
					endAttrs = append(endAttrs, semconv.GenAIResponseModel(respModel))
				}
				if endInfo.Response.FinishReason != "" {
					endAttrs = append(endAttrs, semconv.GenAIResponseFinishReasons(string(endInfo.Response.FinishReason)))
				}
				endAttrs = appendUsageAttrs(endAttrs, endInfo.Response.Usage)
				if t.captureContent {
					if outputJSON := extractMessagesJSON(t.maxContentBytes, endInfo.Response.Message); outputJSON != "" {
						endAttrs = append(endAttrs, semconv.GenAIOutputMessagesKey.String(outputJSON))
					}
				}
			}

			var ttftSeconds float64
			hasTTFT := info.Streaming && !endInfo.FirstTokenAt.IsZero()
			if hasTTFT {
				ttftSeconds = max(endInfo.FirstTokenAt.Sub(startedAt), 0).Seconds()
				endAttrs = append(endAttrs, semconv.GenAIResponseTimeToFirstChunkKey.Float64(ttftSeconds))
			}

			errType := recordSpanError(span, endInfo.Err, t.captureContent, t.maxContentBytes, &endAttrs)
			if len(endAttrs) > 0 {
				span.SetAttributes(endAttrs...)
			}

			modelMetricAttrs := make([]attribute.KeyValue, 0, 5)
			modelMetricAttrs = append(modelMetricAttrs, semconv.GenAIOperationNameChat)
			if provider != "" {
				modelMetricAttrs = append(modelMetricAttrs, semconv.GenAIProviderNameKey.String(provider))
			}
			if reqModel != "" {
				modelMetricAttrs = append(modelMetricAttrs, semconv.GenAIRequestModel(reqModel))
			}
			if respModel != "" {
				modelMetricAttrs = append(modelMetricAttrs, semconv.GenAIResponseModel(respModel))
			}

			if hasTTFT {
				t.timeToFirstChunk.RecordSet(traceCtx, ttftSeconds, attribute.NewSet(modelMetricAttrs...))
			}

			if endInfo.Response != nil {
				t.recordTokenUsage(traceCtx, modelMetricAttrs, endInfo.Response.Usage)
			}

			durAttrs := modelMetricAttrs
			if errType != "" {
				durAttrs = append(durAttrs, semconv.ErrorTypeKey.String(errType))
			}
			t.opDuration.RecordSet(traceCtx, duration, attribute.NewSet(durAttrs...))

			span.End()
		})
	}
}

// StartTool starts an execute_tool span for one local tool invocation.
func (t *Tracer) StartTool(ctx context.Context, info agent.ToolTraceStart) (traceCtx context.Context, end func(agent.ToolTraceEnd)) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t == nil || t.tracer == nil {
		return ctx, nil
	}

	startedAt := info.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now()
	}

	spanName := "execute_tool"
	if info.Call.Name != "" {
		spanName = "execute_tool " + info.Call.Name
	}

	attrs := make([]attribute.KeyValue, 0, 5)
	attrs = append(attrs, semconv.GenAIOperationNameExecuteTool)
	if info.Call.Name != "" {
		attrs = append(attrs, semconv.GenAIToolName(info.Call.Name))
	}
	if info.Call.ID != "" {
		attrs = append(attrs, semconv.GenAIToolCallID(info.Call.ID))
	}
	if info.Spec.Description != "" {
		attrs = append(attrs, semconv.GenAIToolDescription(info.Spec.Description))
	}
	if t.captureContent {
		if args := extractToolCallArgs(t.maxContentBytes, info.Call.Arguments); args != "" {
			attrs = append(attrs, semconv.GenAIToolCallArgumentsKey.String(args))
		}
	}

	traceCtx, span := t.tracer.Start(ctx, spanName,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)

	var once sync.Once
	return traceCtx, func(endInfo agent.ToolTraceEnd) {
		once.Do(func() {
			duration := max(time.Since(startedAt).Seconds(), 0)

			endAttrs := make([]attribute.KeyValue, 0, 3)
			if endInfo.Outcome != "" {
				endAttrs = append(endAttrs, attribute.String("gojent.tool.outcome", string(endInfo.Outcome)))
			}
			if t.captureContent {
				if resultText := extractToolResultText(t.maxContentBytes, endInfo.Result); resultText != "" {
					endAttrs = append(endAttrs, semconv.GenAIToolCallResultKey.String(resultText))
				}
			}

			errType := recordToolError(span, endInfo.Outcome, endInfo.Err, t.captureContent, t.maxContentBytes, &endAttrs)
			if len(endAttrs) > 0 {
				span.SetAttributes(endAttrs...)
			}

			metricAttrs := make([]attribute.KeyValue, 0, 3)
			metricAttrs = append(metricAttrs, semconv.GenAIOperationNameExecuteTool)
			if info.Call.Name != "" {
				metricAttrs = append(metricAttrs, semconv.GenAIToolName(info.Call.Name))
			}
			if errType != "" {
				metricAttrs = append(metricAttrs, semconv.ErrorTypeKey.String(errType))
			}
			t.opDuration.RecordSet(traceCtx, duration, attribute.NewSet(metricAttrs...))

			span.End()
		})
	}
}

func (t *Tracer) recordTokenUsage(ctx context.Context, baseAttrs []attribute.KeyValue, usage llm.Usage) {
	record := func(tokenType genaiconv.TokenTypeAttr, count int) {
		attrs := make([]attribute.KeyValue, len(baseAttrs)+1)
		copy(attrs, baseAttrs)
		attrs[len(baseAttrs)] = semconv.GenAITokenTypeKey.String(string(tokenType))
		t.tokenUsage.RecordSet(ctx, int64(count), attribute.NewSet(attrs...))
	}

	if usage.PromptTokens > 0 {
		record(genaiconv.TokenTypeInput, usage.PromptTokens)
	}
	if usage.CompletionTokens > 0 {
		record(genaiconv.TokenTypeOutput, usage.CompletionTokens)
	}
	if usage.CachedTokens > 0 {
		record(tokenTypeCacheRead, usage.CachedTokens)
	}
	if usage.CacheWriteTokens > 0 {
		record(tokenTypeCacheCreation, usage.CacheWriteTokens)
	}
	if usage.ReasoningTokens > 0 {
		record(tokenTypeReasoning, usage.ReasoningTokens)
	}
}

func appendUsageAttrs(attrs []attribute.KeyValue, usage llm.Usage) []attribute.KeyValue {
	attrs = append(attrs,
		semconv.GenAIUsageInputTokens(usage.PromptTokens),
		semconv.GenAIUsageOutputTokens(usage.CompletionTokens),
	)
	if usage.CachedTokens > 0 {
		attrs = append(attrs, semconv.GenAIUsageCacheReadInputTokens(usage.CachedTokens))
	}
	if usage.CacheWriteTokens > 0 {
		attrs = append(attrs, semconv.GenAIUsageCacheCreationInputTokens(usage.CacheWriteTokens))
	}
	if usage.ReasoningTokens > 0 {
		attrs = append(attrs, semconv.GenAIUsageReasoningOutputTokens(usage.ReasoningTokens))
	}
	return attrs
}

func recordToolError(span trace.Span, outcome agent.ToolTraceOutcome, err error, captureContent bool, maxContentBytes int, attrs *[]attribute.KeyValue) string {
	if err == nil {
		return ""
	}
	errType := errorType(err)
	if outcome == agent.ToolOutcomeNotFound && (errType == "" || errType == string(genaiconv.ErrorTypeOther)) {
		errType = "tool_not_found"
	}
	return applySpanError(span, err, errType, captureContent, maxContentBytes, attrs)
}

func recordSpanError(span trace.Span, err error, captureContent bool, maxContentBytes int, attrs *[]attribute.KeyValue) string {
	if err == nil {
		return ""
	}
	return applySpanError(span, err, errorType(err), captureContent, maxContentBytes, attrs)
}

func applySpanError(span trace.Span, err error, errType string, captureContent bool, maxContentBytes int, attrs *[]attribute.KeyValue) string {
	if errType != "" {
		*attrs = append(*attrs, semconv.ErrorTypeKey.String(errType))
	}
	if captureContent {
		msg := truncateUTF8(err.Error(), maxContentBytes)
		span.RecordError(errors.New(msg))
		span.SetStatus(codes.Error, msg)
	} else {
		span.SetStatus(codes.Error, errType)
	}
	return errType
}

func normalizeProvider(provider string) string {
	switch provider {
	case "openai":
		return semconv.GenAIProviderNameOpenAI.Value.AsString()
	case "anthropic":
		return semconv.GenAIProviderNameAnthropic.Value.AsString()
	case "google":
		return semconv.GenAIProviderNameGCPGemini.Value.AsString()
	default:
		return provider
	}
}

func errorType(err error) string {
	if err == nil {
		return ""
	}
	if llmErr, ok := llm.AsError(err); ok {
		if normalized := normalizeLLMErrorKind(llmErr.Kind); normalized != "" {
			return normalized
		}
		return string(genaiconv.ErrorTypeOther)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, agent.ErrToolDenied):
		return "tool_denied"
	case errors.Is(err, agent.ErrTerminated):
		return "terminated"
	case errors.Is(err, agent.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, agent.ErrMaxSteps):
		return "max_steps"
	case errors.Is(err, agent.ErrMaxDepthExceeded):
		return "max_depth_exceeded"
	case errors.Is(err, llm.ErrUnsupported):
		return "unsupported"
	default:
		return string(genaiconv.ErrorTypeOther)
	}
}

func normalizeLLMErrorKind(kind llm.Kind) string {
	switch kind {
	case llm.KindAuth,
		llm.KindRateLimit,
		llm.KindOverloaded,
		llm.KindInvalid,
		llm.KindContextOverflow,
		llm.KindSafety,
		llm.KindTimeout,
		llm.KindCanceled,
		llm.KindProvider:
		return string(kind)
	default:
		return ""
	}
}
