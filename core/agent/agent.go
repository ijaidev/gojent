// Package agent provides the agent runtime: one streaming-first execution
// loop, typed tools, provider-neutral models, optional sessions, policy and
// event seams.
package agent

import (
	"cmp"
	"slices"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

// Agent is reusable behavior: instructions, a model, tools, and optional
// defaults for policy, persistence, and run options. It does not own per-run
// execution state. ApplyAgentOptions layers those defaults over one run's
// RunOptions.
type Agent struct {
	name         string
	description  string
	instructions string
	model        llm.Model
	tools        []tool.Tool

	policy           Policy
	approver         Approver
	tracer           Tracer
	compactor        Compactor
	store            session.Store
	budget           Budget
	retry            RetryPolicy
	toolTimeout      time.Duration
	maxParallelTools int
	maxSubagentDepth int
	reasoning        *llm.ReasoningConfig
	promptCache      *llm.PromptCacheConfig
	responseFormat   *llm.ResponseFormat
	temperature      *float64
	maxTokens        *int
	topP             *float64
	toolChoice       llm.ToolChoice
}

// Config configures an Agent.
type Config struct {
	// Name uniquely identifies the agent. Required.
	Name string
	// Description explains the agent's purpose, especially when exposed as a
	// tool for subagents.
	Description string
	// Instructions is the system prompt.
	Instructions string
	// Model powers the agent. Required.
	Model llm.Model
	// Tools are the capabilities available to the model.
	Tools []tool.Tool
	// Policy is the agent's default policy. A RunOptions policy may override it.
	Policy Policy
	// Approver resolves Ask decisions. A run approver replaces it.
	Approver Approver
	// Tracer observes run, model, and tool execution boundaries. A run
	// tracer may override it.
	Tracer Tracer
	// Compactor optionally compacts the active conversation before model calls
	// and on context-overflow errors. A run compactor may override it. It is
	// not inherited across subagent boundaries.
	Compactor Compactor
	// Store persists conversations. The session identity remains per-run: a
	// run without a Session fails with ErrSessionRequired.
	Store session.Store
	// Budget bounds each run. Non-zero run budget fields override individual
	// values.
	Budget Budget
	// Retry configures transient model retries. Non-zero run fields override
	// individual values; set MaxAttempts to 1 in RunOptions to disable
	// inherited retries.
	Retry RetryPolicy
	// ToolTimeout bounds each tool execution. Zero uses DefaultToolTimeout; a
	// negative value disables the timeout.
	ToolTimeout time.Duration
	// MaxParallelTools bounds concurrent local tool executions within a step.
	// Zero uses DefaultMaxParallelTools; 1 executes all tools sequentially.
	// Negative values fall back to DefaultMaxParallelTools.
	MaxParallelTools int
	// MaxSubagentDepth bounds nested subagent delegation depth. Zero uses
	// DefaultMaxSubagentDepth (or the parent's ceiling when nested). Negative
	// values fall back to the default.
	MaxSubagentDepth int

	// Reasoning configures reasoning.
	Reasoning *llm.ReasoningConfig
	// PromptCache configures prompt caching.
	PromptCache *llm.PromptCacheConfig
	// ResponseFormat constrains structured output.
	ResponseFormat *llm.ResponseFormat
	// Temperature sets sampling temperature.
	Temperature *float64
	// MaxTokens sets the output token limit.
	MaxTokens *int
	// TopP sets nucleus sampling.
	TopP *float64
	// ToolChoice constrains tool selection.
	ToolChoice llm.ToolChoice
}

// New creates an immutable Agent.
func New(cfg Config) (*Agent, error) {
	if cfg.Name == "" {
		return nil, ErrNameRequired
	}
	if cfg.Model == nil {
		return nil, ErrModelRequired
	}

	if err := validateTools(cfg.Tools); err != nil {
		return nil, err
	}
	tools := slices.Clone(cfg.Tools)
	slices.SortFunc(tools, func(a, b tool.Tool) int {
		return cmp.Compare(a.Spec().Name, b.Spec().Name)
	})

	return &Agent{
		name:             cfg.Name,
		description:      cfg.Description,
		instructions:     cfg.Instructions,
		model:            cfg.Model,
		tools:            tools,
		policy:           cfg.Policy,
		approver:         cfg.Approver,
		tracer:           cfg.Tracer,
		compactor:        cfg.Compactor,
		store:            cfg.Store,
		budget:           cfg.Budget,
		retry:            cfg.Retry,
		toolTimeout:      cfg.ToolTimeout,
		maxParallelTools: cfg.MaxParallelTools,
		maxSubagentDepth: cfg.MaxSubagentDepth,
		reasoning:        cfg.Reasoning.Clone(),
		promptCache:      cfg.PromptCache.Clone(),
		responseFormat:   cfg.ResponseFormat.Clone(),
		temperature:      cloneFloat(cfg.Temperature),
		maxTokens:        cloneInt(cfg.MaxTokens),
		topP:             cloneFloat(cfg.TopP),
		toolChoice:       cfg.ToolChoice,
	}, nil
}

// Name returns the agent name.
func (a *Agent) Name() string {
	if a == nil {
		return ""
	}
	return a.name
}

// Description returns the agent description.
func (a *Agent) Description() string {
	if a == nil {
		return ""
	}
	return a.description
}

// Instructions returns the system instructions.
func (a *Agent) Instructions() string {
	if a == nil {
		return ""
	}
	return a.instructions
}

// Tools returns a copy of the tool list, sorted by name.
func (a *Agent) Tools() []tool.Tool {
	if a == nil {
		return nil
	}
	return slices.Clone(a.tools)
}
