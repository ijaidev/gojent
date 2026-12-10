package agent

import (
	"fmt"
	"reflect"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

// WithModel overrides the agent model for one run.
func WithModel(model llm.Model) Option {
	return func(cfg *RunOptions) {
		cfg.Model = model
	}
}

// WithTools adds or replaces tools for one run.
func WithTools(tools ...tool.Tool) Option {
	return func(cfg *RunOptions) {
		cfg.Tools = append(cfg.Tools, tools...)
	}
}

// WithReasoning overrides reasoning configuration for one run.
func WithReasoning(reasoning llm.ReasoningConfig) Option {
	return func(cfg *RunOptions) {
		cfg.Reasoning = reasoning.Clone()
	}
}

// WithPromptCache overrides prompt caching configuration for one run.
func WithPromptCache(cache llm.PromptCacheConfig) Option {
	return func(cfg *RunOptions) {
		cfg.PromptCache = cache.Clone()
	}
}

// WithResponseFormat constrains output for one run.
func WithResponseFormat(format *llm.ResponseFormat) Option {
	return func(cfg *RunOptions) {
		cfg.ResponseFormat = format.Clone()
	}
}

// WithOutputSchema constrains output to a strict schema generated from T.
func WithOutputSchema[T any](opts ...tool.SchemaOption) Option {
	return func(cfg *RunOptions) {
		format, err := buildOutputResponseFormat[T](opts...)
		if err != nil {
			cfg.optionErr = err
			return
		}
		cfg.ResponseFormat = format
	}
}

func buildOutputResponseFormat[T any](opts ...tool.SchemaOption) (*llm.ResponseFormat, error) {
	schemaOpts := append([]tool.SchemaOption(nil), opts...)
	schemaOpts = append(schemaOpts, tool.WithStrictSchema(true))
	schema, err := tool.GenerateSchema[T](schemaOpts...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutputSchema, err)
	}

	typ := reflect.TypeFor[T]()
	for typ != nil && typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	name := "StructuredOutput"
	if typ != nil && typ.Name() != "" {
		name = typ.Name()
	}
	return &llm.ResponseFormat{
		Type:   llm.ResponseFormatJSONSchema,
		Name:   name,
		Schema: schema,
		Strict: true,
	}, nil
}

// WithTemperature overrides sampling temperature.
func WithTemperature(temperature float64) Option {
	return func(cfg *RunOptions) {
		cfg.Temperature = &temperature
	}
}

// WithMaxTokens overrides the output token limit.
func WithMaxTokens(tokens int) Option {
	return func(cfg *RunOptions) {
		cfg.MaxTokens = &tokens
	}
}

// WithTopP overrides nucleus sampling.
func WithTopP(topP float64) Option {
	return func(cfg *RunOptions) {
		cfg.TopP = &topP
	}
}

// WithToolChoice constrains tool selection.
func WithToolChoice(choice llm.ToolChoice) Option {
	return func(cfg *RunOptions) {
		cfg.ToolChoice = choice
	}
}

// WithMedia attaches multimodal parts to the trailing user message.
func WithMedia(parts ...llm.Part) Option {
	return func(cfg *RunOptions) {
		cfg.Media = append(cfg.Media, parts...)
	}
}

// WithMaxSteps sets the step budget for one run.
func WithMaxSteps(steps int) Option {
	return func(cfg *RunOptions) {
		cfg.Budget.MaxSteps = steps
	}
}

// WithStore configures conversation persistence for one run.
func WithStore(store session.Store) Option {
	return func(cfg *RunOptions) {
		cfg.Store = store
	}
}

// WithSession configures the conversation identity for one run.
func WithSession(id, resourceID string) Option {
	return func(cfg *RunOptions) {
		cfg.Session = &session.Session{ID: id, ResourceID: resourceID}
	}
}

// WithPolicy sets the run policy, replacing any agent default.
func WithPolicy(policy Policy) Option {
	return func(cfg *RunOptions) {
		cfg.Policy = policy
	}
}

// WithHooks sets a function-field policy, replacing any agent default.
func WithHooks(hooks Hooks) Option {
	return func(cfg *RunOptions) {
		cfg.Policy = hooks
	}
}

// WithSink observes events for one run.
func WithSink(sink Sink) Option {
	return func(cfg *RunOptions) {
		cfg.Sink = sink
	}
}

// WithApprover resolves Ask decisions for one run.
func WithApprover(approver Approver) Option {
	return func(cfg *RunOptions) {
		cfg.Approver = approver
	}
}

// WithBudget sets the run budget.
func WithBudget(budget Budget) Option {
	return func(cfg *RunOptions) {
		cfg.Budget = budget
	}
}

// WithRetry sets the transient-failure retry policy.
func WithRetry(retry RetryPolicy) Option {
	return func(cfg *RunOptions) {
		cfg.Retry = retry
	}
}

// WithToolTimeout sets the per-tool execution timeout. A negative duration
// disables the timeout.
func WithToolTimeout(timeout time.Duration) Option {
	return func(cfg *RunOptions) {
		cfg.ToolTimeout = timeout
	}
}

// WithMaxParallelTools sets the maximum number of local tools executed
// concurrently within a step. Zero inherits the agent default (then
// DefaultMaxParallelTools); 1 forces sequential execution; negative values fall
// back to DefaultMaxParallelTools.
func WithMaxParallelTools(n int) Option {
	return func(cfg *RunOptions) {
		cfg.MaxParallelTools = n
	}
}

// WithMaxSubagentDepth sets the maximum subagent nesting depth for one run.
// Zero inherits the agent or parent default (then DefaultMaxSubagentDepth).
func WithMaxSubagentDepth(depth int) Option {
	return func(cfg *RunOptions) {
		cfg.MaxSubagentDepth = depth
	}
}

// WithIsolateBudget controls whether a nested subagent run shares token and
// tool-call budgets and usage roll-up with its parent run.
func WithIsolateBudget(isolate bool) Option {
	return func(cfg *RunOptions) {
		cfg.IsolateBudget = isolate
	}
}

// WithDisablePolicyInheritance controls whether a nested subagent run inherits
// Policy and Approver from its parent run.
func WithDisablePolicyInheritance(disable bool) Option {
	return func(cfg *RunOptions) {
		cfg.DisablePolicyInheritance = disable
	}
}

// WithDisableEventForwarding controls whether a nested subagent run forwards
// its events to its parent run's Sink.
func WithDisableEventForwarding(disable bool) Option {
	return func(cfg *RunOptions) {
		cfg.DisableEventForwarding = disable
	}
}

// WithTracer sets the run tracer, overriding any agent or parent tracer.
func WithTracer(tracer Tracer) Option {
	return func(cfg *RunOptions) {
		cfg.Tracer = tracer
	}
}

// WithDisableTracerInheritance controls whether a nested subagent run inherits
// Tracer from its parent run.
func WithDisableTracerInheritance(disable bool) Option {
	return func(cfg *RunOptions) {
		cfg.DisableTracerInheritance = disable
	}
}

// WithCompactor overrides the compactor for one run.
func WithCompactor(compactor Compactor) Option {
	return func(cfg *RunOptions) {
		cfg.Compactor = compactor
	}
}
