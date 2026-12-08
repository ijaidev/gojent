package agent

import (
	"context"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

// ToolTraceOutcome classifies the final outcome of a traced tool call.
type ToolTraceOutcome string

const (
	// ToolOutcomeCompleted indicates the tool executed and produced a canonical result.
	ToolOutcomeCompleted ToolTraceOutcome = "completed"
	// ToolOutcomeError indicates the tool failed due to a policy, execution, or encoding error.
	ToolOutcomeError ToolTraceOutcome = "error"
	// ToolOutcomeDenied indicates the tool call was denied by a policy or approver.
	ToolOutcomeDenied ToolTraceOutcome = "denied"
	// ToolOutcomeTerminated indicates a policy terminated the run before tool execution.
	ToolOutcomeTerminated ToolTraceOutcome = "terminated"
	// ToolOutcomeNotFound indicates the requested tool was not registered.
	ToolOutcomeNotFound ToolTraceOutcome = "not_found"
	// ToolOutcomeBudgetExceeded indicates the tool-call budget was exhausted before execution.
	ToolOutcomeBudgetExceeded ToolTraceOutcome = "budget_exceeded"
)

// RunTraceStart describes the start of an agent run for tracing.
type RunTraceStart struct {
	RunID        string
	Agent        string
	Description  string
	Instructions string
	Input        []llm.Message
	Model        string
	Provider     string
	Session      *session.Session
	Ancestry     RunAncestry
	StartedAt    time.Time
}

// RunTraceEnd describes the completion of an agent run for tracing.
type RunTraceEnd struct {
	Response *Response
	Err      error
}

// ModelTraceStart describes the start of one model attempt for tracing.
type ModelTraceStart struct {
	Step      int
	Attempt   int
	Streaming bool
	Model     string
	Info      llm.Info
	Request   *llm.Request
	StartedAt time.Time
}

// ModelTraceEnd describes the completion of one model attempt for tracing.
type ModelTraceEnd struct {
	Response     *llm.Response
	Err          error
	FirstTokenAt time.Time
}

// ToolTraceStart describes the start of one local tool call for tracing.
type ToolTraceStart struct {
	Step      int
	Call      tool.Call
	Spec      tool.Spec
	StartedAt time.Time
}

// ToolTraceEnd describes the completion of one local tool call for tracing.
type ToolTraceEnd struct {
	Outcome ToolTraceOutcome
	Result  *tool.Result
	Err     error
}

// Tracer instruments run, model-attempt, and tool-call execution boundaries
// while propagating child contexts downstream.
type Tracer interface {
	StartRun(ctx context.Context, info RunTraceStart) (context.Context, func(RunTraceEnd))
	StartModel(ctx context.Context, info ModelTraceStart) (context.Context, func(ModelTraceEnd))
	StartTool(ctx context.Context, info ToolTraceStart) (context.Context, func(ToolTraceEnd))
}

// TracerHooks is a function-field Tracer. Every field is optional; nil
// callbacks return the input context and a nil completion function.
type TracerHooks struct {
	OnStartRun   func(ctx context.Context, info RunTraceStart) (context.Context, func(RunTraceEnd))
	OnStartModel func(ctx context.Context, info ModelTraceStart) (context.Context, func(ModelTraceEnd))
	OnStartTool  func(ctx context.Context, info ToolTraceStart) (context.Context, func(ToolTraceEnd))
}

// StartRun implements Tracer.
func (h TracerHooks) StartRun(ctx context.Context, info RunTraceStart) (traceCtx context.Context, end func(RunTraceEnd)) {
	if h.OnStartRun == nil {
		return ctx, nil
	}
	return h.OnStartRun(ctx, info)
}

// StartModel implements Tracer.
func (h TracerHooks) StartModel(ctx context.Context, info ModelTraceStart) (traceCtx context.Context, end func(ModelTraceEnd)) {
	if h.OnStartModel == nil {
		return ctx, nil
	}
	return h.OnStartModel(ctx, info)
}

// StartTool implements Tracer.
func (h TracerHooks) StartTool(ctx context.Context, info ToolTraceStart) (traceCtx context.Context, end func(ToolTraceEnd)) {
	if h.OnStartTool == nil {
		return ctx, nil
	}
	return h.OnStartTool(ctx, info)
}

func safeStartRun(ctx context.Context, tracer Tracer, info RunTraceStart) (traceCtx context.Context, end func(RunTraceEnd)) {
	if tracer == nil {
		return ctx, nil
	}
	return safeStartTrace(ctx, func(c context.Context, in RunTraceStart) (context.Context, func(RunTraceEnd)) {
		return tracer.StartRun(c, in)
	}, info)
}

func safeStartModel(ctx context.Context, tracer Tracer, info ModelTraceStart) (traceCtx context.Context, end func(ModelTraceEnd)) {
	if tracer == nil {
		return ctx, nil
	}
	return safeStartTrace(ctx, func(c context.Context, in ModelTraceStart) (context.Context, func(ModelTraceEnd)) {
		return tracer.StartModel(c, in)
	}, info)
}

func safeStartTool(ctx context.Context, tracer Tracer, info ToolTraceStart) (traceCtx context.Context, end func(ToolTraceEnd)) {
	if tracer == nil {
		return ctx, nil
	}
	return safeStartTrace(ctx, func(c context.Context, in ToolTraceStart) (context.Context, func(ToolTraceEnd)) {
		return tracer.StartTool(c, in)
	}, info)
}

func safeStartTrace[Start, End any](
	ctx context.Context,
	start func(context.Context, Start) (context.Context, func(End)),
	info Start,
) (traceCtx context.Context, endFn func(End)) {
	var nextCtx context.Context
	var end func(End)
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		nextCtx, end = start(ctx, info)
	}()
	if panicked {
		return ctx, nil
	}
	if nextCtx == nil {
		nextCtx = ctx
	}
	return nextCtx, safeEndTrace(end)
}

func safeEndTrace[End any](end func(End)) func(End) {
	if end == nil {
		return nil
	}
	var once sync.Once
	return func(info End) {
		once.Do(func() {
			defer func() {
				_ = recover()
			}()
			end(info)
		})
	}
}

func cloneAgentResponse(r *Response) *Response {
	if r == nil {
		return nil
	}
	out := *r
	if len(r.ToolCalls) > 0 {
		out.ToolCalls = make([]llm.ToolCall, len(r.ToolCalls))
		for i, c := range r.ToolCalls {
			c.Input = append([]byte(nil), c.Input...)
			out.ToolCalls[i] = c
		}
	}
	out.Messages = llm.CloneMessages(r.Messages)
	return &out
}

func cloneLLMResponse(r *llm.Response) *llm.Response {
	if r == nil {
		return nil
	}
	out := *r
	out.Message = r.Message.Clone()
	out.Provider = r.Provider.Clone()
	return &out
}

func cloneToolResult(r *tool.Result) *tool.Result {
	if r == nil {
		return nil
	}
	out := *r
	out.Content = llm.CloneParts(r.Content)
	out.Data = cloneJSONValue(r.Data)
	return &out
}

func cloneToolSpec(spec tool.Spec) tool.Spec {
	spec.InputSchema = cloneJSONMap(spec.InputSchema)
	return spec
}

func cloneJSONMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneJSONValue(v)
	}
	return out
}

func cloneJSONValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneJSONMap(val)
	case []any:
		if val == nil {
			return nil
		}
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = cloneJSONValue(elem)
		}
		return out
	case []string:
		if val == nil {
			return nil
		}
		out := make([]string, len(val))
		copy(out, val)
		return out
	default:
		return v
	}
}
