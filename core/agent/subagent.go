package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

// SubagentInput is the input schema for an agent exposed as a tool.
type SubagentInput struct {
	Prompt string `json:"prompt" description:"The task or question to delegate to the subagent"`
}

// SubagentResult is the compact summary returned by default from AsTool and
// AsToolWith. It omits the full child message transcript to avoid quadratic
// context growth across delegation chains.
type SubagentResult struct {
	Text         string           `json:"text"`
	RunID        string           `json:"run_id"`
	SessionID    string           `json:"session_id,omitempty"`
	Agent        string           `json:"agent"`
	FinishReason llm.FinishReason `json:"finish_reason"`
	Steps        int              `json:"steps"`
	ToolCalls    int              `json:"tool_calls"`
	Usage        llm.Usage        `json:"usage"`
}

// AsToolConfig configures an agent tool.
type AsToolConfig struct {
	// Name overrides the tool name. Defaults to the sanitized agent name.
	Name string
	// Description overrides the tool description. Defaults to the agent
	// description.
	Description string
	// Options configures the subagent run. Defaults to zero-value options.
	Options RunOptions
	// FormatResult optionally overrides the default compact SubagentResult
	// output built from the subagent response.
	FormatResult func(ctx context.Context, resp *Response, summary SubagentResult) (tool.Result, error)
	// MaxDepth optionally overrides the maximum subagent nesting depth for
	// runs started by this tool (still bounded by any parent ceiling).
	MaxDepth int
	// IsolateBudget disables sharing token/tool budgets and usage roll-up with
	// the parent run.
	IsolateBudget bool
	// DisablePolicyInheritance disables inheriting the parent run's Policy and
	// Approver.
	DisablePolicyInheritance bool
	// DisableEventForwarding disables forwarding child events to the parent
	// run's Sink.
	DisableEventForwarding bool
	// DisableTracerInheritance disables inheriting the parent run's Tracer.
	DisableTracerInheritance bool
}

// TypedSubagentConfig configures a typed structured-output subagent tool.
type TypedSubagentConfig[In, Out any] struct {
	// Name overrides the tool name. Defaults to the sanitized agent name.
	Name string
	// Description overrides the tool description. Defaults to the agent
	// description.
	Description string
	// InputSchemaOptions configures JSON Schema generation for In.
	InputSchemaOptions []tool.SchemaOption
	// OutputSchemaOptions configures strict JSON Schema generation for Out.
	OutputSchemaOptions []tool.SchemaOption
	// Prompt formats the validated In value into the child's prompt. Defaults
	// to JSON-marshaling In.
	Prompt func(In) (string, error)
	// FormatResult optionally overrides the default tool output built from the
	// decoded Out value.
	FormatResult func(ctx context.Context, out Out, resp *Response, summary SubagentResult) (tool.Result, error)
	// Options configures the subagent run.
	Options RunOptions
	// MaxDepth optionally overrides the maximum subagent nesting depth for
	// runs started by this tool (still bounded by any parent ceiling).
	MaxDepth int
	// IsolateBudget disables sharing token/tool budgets and usage roll-up with
	// the parent run.
	IsolateBudget bool
	// DisablePolicyInheritance disables inheriting the parent run's Policy and
	// Approver.
	DisablePolicyInheritance bool
	// DisableEventForwarding disables forwarding child events to the parent
	// run's Sink.
	DisableEventForwarding bool
	// DisableTracerInheritance disables inheriting the parent run's Tracer.
	DisableTracerInheritance bool
}

// AsTool exposes the agent as a tool with default configuration so another
// agent can delegate to it.
func (a *Agent) AsTool() tool.Tool {
	return a.AsToolWith(AsToolConfig{})
}

// AsToolWith exposes the agent as a tool so another agent can delegate to it.
func (a *Agent) AsToolWith(cfg AsToolConfig) tool.Tool {
	name, description := resolveSubagentMeta(a, cfg.Name, cfg.Description)

	t := tool.MustNew(tool.Config[SubagentInput, tool.Result]{
		ID:            name,
		Description:   description,
		ExecutionMode: subagentExecutionMode(cfg.Options),
		Execute: func(ctx context.Context, input SubagentInput) (tool.Result, error) {
			opts := mergeSubagentOptions(
				cfg.Options,
				cfg.MaxDepth,
				cfg.IsolateBudget,
				cfg.DisablePolicyInheritance,
				cfg.DisableEventForwarding,
				cfg.DisableTracerInheritance,
			)
			r, resp, err := runSubagent(ctx, a, opts, input.Prompt)
			if err != nil {
				return tool.Result{}, err
			}
			summary := newSubagentSummary(r, resp)
			if cfg.FormatResult != nil {
				return cfg.FormatResult(ctx, resp, summary)
			}
			result := tool.Result{Data: summary}
			if resp.Text != "" {
				result.Content = []llm.Part{llm.NewTextPart(resp.Text)}
			}
			return result, nil
		},
	})
	return WithoutDefaultToolTimeout(t)
}

// AsTypedTool exposes an agent as a schema-validated, structured-output tool.
// Inputs are validated against the generated In schema (and any tool.Validator
// implemented by In) before invoking the child run, and child output is
// constrained with WithOutputSchema[Out] and validated against the Out schema
// before decoding into Out.
func AsTypedTool[In, Out any](a *Agent, cfg TypedSubagentConfig[In, Out]) (tool.Tool, error) {
	if a == nil {
		return nil, ErrAgentRequired
	}
	format, err := buildOutputResponseFormat[Out](cfg.OutputSchemaOptions...)
	if err != nil {
		return nil, err
	}
	name, description := resolveSubagentMeta(a, cfg.Name, cfg.Description)

	t, err := tool.New(tool.Config[In, tool.Result]{
		ID:            name,
		Description:   description,
		ExecutionMode: subagentExecutionMode(cfg.Options),
		SchemaOptions: cfg.InputSchemaOptions,
		Execute: func(ctx context.Context, input In) (tool.Result, error) {
			var prompt string
			if cfg.Prompt != nil {
				var promptErr error
				prompt, promptErr = cfg.Prompt(input)
				if promptErr != nil {
					return tool.Result{}, promptErr
				}
			} else {
				encoded, marshalErr := json.Marshal(input)
				if marshalErr != nil {
					return tool.Result{}, fmt.Errorf("%w: %w", tool.ErrOutputEncode, marshalErr)
				}
				prompt = string(encoded)
			}

			opts := mergeSubagentOptions(
				cfg.Options,
				cfg.MaxDepth,
				cfg.IsolateBudget,
				cfg.DisablePolicyInheritance,
				cfg.DisableEventForwarding,
				cfg.DisableTracerInheritance,
			)
			opts.ResponseFormat = format.Clone()

			r, resp, runErr := runSubagent(ctx, a, opts, prompt)
			if runErr != nil {
				return tool.Result{}, runErr
			}

			cleaned := cleanJSONText(resp.Text)
			if cleaned == "" {
				return tool.Result{}, fmt.Errorf("agent: subagent %s produced empty structured output", a.Name())
			}
			if err := tool.Validate(format.Schema, []byte(cleaned)); err != nil {
				return tool.Result{}, err
			}
			var out Out
			if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
				return tool.Result{}, fmt.Errorf("%w: %w", tool.ErrInvalidInput, err)
			}
			if err := validateTypedOutput(out); err != nil {
				return tool.Result{}, fmt.Errorf("%w: %w", tool.ErrInvalidInput, err)
			}

			summary := newSubagentSummary(r, resp)
			if cfg.FormatResult != nil {
				return cfg.FormatResult(ctx, out, resp, summary)
			}
			return tool.Result{
				Data:    out,
				Content: []llm.Part{llm.NewTextPart(resp.Text)},
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return WithoutDefaultToolTimeout(t), nil
}

func subagentExecutionMode(opts RunOptions) tool.ExecutionMode {
	if opts.Session != nil {
		return tool.ExecutionSequential
	}
	return tool.ExecutionParallel
}

func resolveSubagentMeta(a *Agent, name, description string) (resolvedName, resolvedDesc string) {
	if name == "" {
		name = sanitizeToolName(a.Name())
	}
	if description == "" {
		description = a.Description()
	}
	if description == "" {
		description = "Delegate a task to the " + a.Name() + " agent."
	}
	return name, description
}

func mergeSubagentOptions(opts RunOptions, maxDepth int, isolateBudget, disablePolicyInheritance, disableEventForwarding, disableTracerInheritance bool) RunOptions {
	if maxDepth > 0 {
		opts.MaxSubagentDepth = maxDepth
	}
	if isolateBudget {
		opts.IsolateBudget = true
	}
	if disablePolicyInheritance {
		opts.DisablePolicyInheritance = true
	}
	if disableEventForwarding {
		opts.DisableEventForwarding = true
	}
	if disableTracerInheritance {
		opts.DisableTracerInheritance = true
	}
	return opts
}

func runSubagent(ctx context.Context, a *Agent, opts RunOptions, prompt string) (*runner, *Response, error) {
	r, err := newRunner(a, opts)
	if err != nil {
		return nil, nil, err
	}
	resp, err := r.run(ctx, llm.UserMessage(prompt))
	if err != nil {
		return nil, nil, err
	}
	return r, resp, nil
}

func newSubagentSummary(r *runner, resp *Response) SubagentResult {
	var sessionID string
	if r != nil && r.opts.Session != nil {
		sessionID = r.opts.Session.ID
	}
	return SubagentResult{
		Text:         resp.Text,
		RunID:        resp.RunID,
		SessionID:    sessionID,
		Agent:        r.name,
		FinishReason: resp.FinishReason,
		Steps:        resp.Steps,
		ToolCalls:    len(resp.ToolCalls),
		Usage:        resp.Usage,
	}
}

func validateTypedOutput[Out any](out Out) error {
	if validator, ok := any(out).(tool.Validator); ok {
		return validator.Validate()
	}
	if validator, ok := any(&out).(tool.Validator); ok {
		return validator.Validate()
	}
	return nil
}

func sanitizeToolName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "agent"
	}
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r
		case r >= 'A' && r <= 'Z':
			return r
		case r >= '0' && r <= '9':
			return r
		case r == '_' || r == '-':
			return r
		default:
			return '_'
		}
	}, trimmed)
	return cleaned
}
