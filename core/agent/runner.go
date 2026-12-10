package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

// runner is one agent execution. name and instructions are snapshotted from the
// agent so the loop does not depend on Agent; opts is the normalized run
// configuration and tools is the merged agent and per-run tool set. Everything
// else is mutable state for this run. It stays private so Agent remains the
// public execution surface.
type runner struct {
	name           string
	description    string
	instructions   string
	opts           RunOptions
	tools          *toolRegistry
	approvalLayers []approvalLayer

	runID      string
	steps      int
	budget     *budgetTracker
	sinkMu     sync.Mutex
	calls      []llm.ToolCall
	usedCallID map[string]bool
}

// newRunner resolves and validates the configuration for one execution.
func newRunner(a *Agent, opts RunOptions) (*runner, error) {
	if a == nil {
		return nil, ErrAgentRequired
	}
	opts = opts.snapshot()
	if opts.optionErr != nil {
		return nil, opts.optionErr
	}
	opts = a.ApplyAgentOptions(opts)
	if err := validateTools(opts.Tools); err != nil {
		return nil, err
	}
	if opts.Model == nil {
		return nil, ErrModelRequired
	}
	if opts.Store != nil {
		if opts.Session == nil {
			return nil, ErrSessionRequired
		}
		if opts.Session.ID == "" {
			return nil, ErrSessionIDRequired
		}
	}
	return &runner{
		name:         a.Name(),
		description:  a.Description(),
		instructions: a.Instructions(),
		opts:         opts,
		tools:        newToolRegistry(a.Tools(), opts.Tools),
		usedCallID:   make(map[string]bool),
	}, nil
}

func (r *runner) emit(event Event) {
	if r.opts.Sink == nil {
		return
	}
	r.sinkMu.Lock()
	defer r.sinkMu.Unlock()
	safeEmit(r.opts.Sink, event)
}

func (r *runner) initRuntime(ctx context.Context) (context.Context, RunAncestry, int) {
	r.runID = newRunID()
	parent, hasParent := runtimeFromContext(ctx)

	var ancestry RunAncestry
	var effectiveMaxDepth int
	if hasParent {
		path := make([]string, len(parent.ancestry.AgentPath)+1)
		copy(path, parent.ancestry.AgentPath)
		path[len(path)-1] = r.name
		ancestry = RunAncestry{
			RunID:           r.runID,
			ParentRunID:     parent.ancestry.RunID,
			ParentCallID:    parent.callID,
			ParentSessionID: parent.sessionID,
			AgentPath:       path,
			Depth:           parent.ancestry.Depth + 1,
		}
		effectiveMaxDepth = parent.maxDepth
		if effectiveMaxDepth <= 0 {
			effectiveMaxDepth = DefaultMaxSubagentDepth
		}
		if r.opts.MaxSubagentDepth > 0 && r.opts.MaxSubagentDepth < effectiveMaxDepth {
			effectiveMaxDepth = r.opts.MaxSubagentDepth
		}
	} else {
		ancestry = RunAncestry{
			RunID:     r.runID,
			AgentPath: []string{r.name},
			Depth:     0,
		}
		effectiveMaxDepth = r.opts.MaxSubagentDepth
		if effectiveMaxDepth <= 0 {
			effectiveMaxDepth = DefaultMaxSubagentDepth
		}
	}

	approverEntry := newApproverEntry(r.opts.Approver)
	var layers []approvalLayer
	if hasParent && !r.opts.DisablePolicyInheritance {
		if approverEntry == nil {
			approverEntry = parent.approverEntry
			r.opts.Approver = parent.approver
		}
		layers = slices.Clone(parent.approvalLayers)
		if r.opts.Policy != nil {
			layers = append(layers, approvalLayer{
				policy:   r.opts.Policy,
				approver: approverEntry,
			})
		}
		if parent.policy != nil {
			if r.opts.Policy != nil {
				r.opts.Policy = inheritedPolicy{parent: parent.policy, child: r.opts.Policy}
			} else {
				r.opts.Policy = parent.policy
			}
		}
	} else if r.opts.Policy != nil {
		layers = []approvalLayer{{
			policy:   r.opts.Policy,
			approver: approverEntry,
		}}
	}
	r.approvalLayers = layers

	var parentBudget *budgetTracker
	if hasParent && !r.opts.IsolateBudget {
		parentBudget = parent.budget
	}
	r.budget = newBudgetTracker(parentBudget, r.opts.Budget)

	if hasParent && !r.opts.DisableTracerInheritance && r.opts.Tracer == nil {
		r.opts.Tracer = parent.tracer
	}

	if hasParent && !r.opts.DisableEventForwarding && parent.emit != nil {
		forward := SinkFunc(func(event Event) {
			parent.emit(SubagentEvent{
				ParentRunID:  ancestry.ParentRunID,
				ParentCallID: ancestry.ParentCallID,
				RunID:        ancestry.RunID,
				Agent:        r.name,
				AgentPath:    slices.Clone(ancestry.AgentPath),
				Depth:        ancestry.Depth,
				Session:      cloneSession(r.opts.Session),
				Event:        event,
			})
		})
		if r.opts.Sink != nil {
			r.opts.Sink = multiSink{r.opts.Sink, forward}
		} else {
			r.opts.Sink = forward
		}
	}

	var sessionID string
	if r.opts.Session != nil {
		sessionID = r.opts.Session.ID
	}
	var childEmit func(Event)
	if r.opts.Sink != nil {
		childEmit = r.emit
	}
	ctx = withRunState(ctx, runRuntime{
		ancestry:       ancestry,
		sessionID:      sessionID,
		maxDepth:       effectiveMaxDepth,
		budget:         r.budget,
		policy:         r.opts.Policy,
		approver:       r.opts.Approver,
		approverEntry:  approverEntry,
		approvalLayers: layers,
		tracer:         r.opts.Tracer,
		emit:           childEmit,
	})
	return ctx, ancestry, effectiveMaxDepth
}

func (r *runner) run(ctx context.Context, input ...llm.Message) (resp *Response, err error) {
	if r.opts.Session != nil {
		ctx = session.NewContext(ctx, *r.opts.Session)
	}
	ctx, ancestry, effectiveMaxDepth := r.initRuntime(ctx)
	input = mergeMedia(input, r.opts.Media)
	started := time.Now()
	r.emit(RunStart{RunID: r.runID, Agent: r.name, Session: cloneSession(r.opts.Session), At: started})
	var endRunTrace func(RunTraceEnd)
	defer func() {
		r.emit(RunEnd{Response: resp, Err: err})
	}()
	defer func() {
		if endRunTrace != nil {
			endRunTrace(RunTraceEnd{Response: cloneAgentResponse(resp), Err: err})
		}
	}()
	// A panic in a dependency must not escape an asynchronous run. Convert it
	// to an error before RunEnd so observers see the failure.
	defer func() {
		if recovered := recover(); recovered != nil {
			resp = nil
			err = &PanicError{Value: recovered, Stack: debug.Stack()}
		}
	}()

	var budgetCtx context.Context
	var cancel context.CancelFunc
	if r.opts.Budget.MaxDuration > 0 {
		budgetCtx, cancel = context.WithTimeoutCause(ctx, r.opts.Budget.MaxDuration, errDurationBudget)
		defer cancel()
	} else {
		budgetCtx = ctx
	}

	budgetCtx, endRunTrace = r.startRunTrace(budgetCtx, ancestry, input, started)

	if ancestry.Depth > effectiveMaxDepth {
		return nil, fmt.Errorf("%w: depth %d exceeds max %d", ErrMaxDepthExceeded, ancestry.Depth, effectiveMaxDepth)
	}

	conversation, err := r.load(budgetCtx)
	if err != nil {
		return nil, err
	}
	if len(input) > 0 {
		conversation = append(conversation, llm.CloneMessages(input)...)
		if err := r.append(budgetCtx, input...); err != nil {
			return nil, err
		}
	}

	maxSteps := r.opts.Budget.steps()
	finish := llm.FinishReasonStop
	var lastUsage llm.Usage

	for step := 0; ; step++ {
		if err := budgetCtx.Err(); err != nil {
			return r.response(conversation, finish), r.contextError(budgetCtx)
		}
		if tokens, exceeded := r.budget.tokenBudgetExceeded(); exceeded {
			return r.response(conversation, finish), fmt.Errorf("%w: %d tokens", ErrBudgetExceeded, tokens)
		}
		if step >= maxSteps {
			return r.response(conversation, llm.FinishReasonLength), ErrMaxSteps
		}

		r.emit(StepStart{Step: step})
		if r.opts.Compactor != nil {
			updated, compacted, compactErr := r.compact(budgetCtx, step, CompactionProactive, lastUsage, conversation)
			if compactErr != nil {
				r.emit(StepEnd{Step: step, Err: compactErr})
				return nil, compactErr
			}
			if compacted {
				conversation = updated
			}
			if err := budgetCtx.Err(); err != nil {
				ctxErr := r.contextError(budgetCtx)
				r.emit(StepEnd{Step: step, Err: ctxErr})
				return nil, ctxErr
			}
			if tokens, exceeded := r.budget.tokenBudgetExceeded(); exceeded {
				budgetErr := fmt.Errorf("%w: %d tokens", ErrBudgetExceeded, tokens)
				r.emit(StepEnd{Step: step, Err: budgetErr})
				return r.response(conversation, finish), budgetErr
			}
		}

		request := r.request(conversation)
		response, producedVisible, modelErr := r.modelStep(budgetCtx, request, step)
		if modelErr != nil && r.opts.Compactor != nil && !producedVisible && isContextOverflow(modelErr) {
			updated, compacted, compactErr := r.compact(budgetCtx, step, CompactionReactive, lastUsage, conversation)
			if compactErr != nil {
				r.emit(StepEnd{Step: step, Err: compactErr})
				return nil, compactErr
			}
			if compacted {
				conversation = updated
			}
			if err := budgetCtx.Err(); err != nil {
				ctxErr := r.contextError(budgetCtx)
				r.emit(StepEnd{Step: step, Err: ctxErr})
				return nil, ctxErr
			}
			if tokens, exceeded := r.budget.tokenBudgetExceeded(); exceeded {
				budgetErr := fmt.Errorf("%w: %d tokens", ErrBudgetExceeded, tokens)
				r.emit(StepEnd{Step: step, Err: budgetErr})
				return r.response(conversation, finish), budgetErr
			}
			if compacted {
				request = r.request(conversation)
				response, _, modelErr = r.modelStep(budgetCtx, request, step)
			}
		}
		if modelErr != nil {
			r.emit(StepEnd{Step: step, Err: modelErr})
			return nil, modelErr
		}

		assistant := response.Message
		conversation = append(conversation, assistant)
		r.budget.recordUsage(response.Usage)
		lastUsage = response.Usage
		r.calls = append(r.calls, assistant.ToolCalls()...)
		r.steps = step + 1
		finish = response.FinishReason

		if len(assistant.ToolCalls()) == 0 {
			if err := r.append(budgetCtx, assistant); err != nil {
				return nil, err
			}
			r.emit(StepEnd{Step: step, Usage: response.Usage})
			if tokens, exceeded := r.budget.tokenBudgetExceeded(); exceeded {
				return r.response(conversation, finish), fmt.Errorf("%w: %d tokens", ErrBudgetExceeded, tokens)
			}
			return r.response(conversation, finish), nil
		}

		results, budgetExceeded, toolsErr := r.runTools(budgetCtx, assistant, step)
		if toolsErr != nil {
			r.emit(StepEnd{Step: step, Usage: response.Usage, Err: toolsErr})
			return nil, toolsErr
		}

		batch := make([]llm.Message, 0, 2)
		batch = append(batch, assistant)
		if len(results.Content) > 0 {
			batch = append(batch, results)
			conversation = append(conversation, results)
		}
		if err := r.append(budgetCtx, batch...); err != nil {
			return nil, err
		}
		r.emit(StepEnd{Step: step, Usage: response.Usage})
		if len(results.Content) == 0 {
			// Every call was provider-hosted; there is nothing local to
			// execute or return to the model.
			return r.response(conversation, finish), nil
		}

		if budgetExceeded || r.budget.isToolExceeded() {
			return r.response(conversation, llm.FinishReasonLength), fmt.Errorf("%w: %d tool calls", ErrBudgetExceeded, r.budget.snapshotToolCalls())
		}
		if tokens, exceeded := r.budget.tokenBudgetExceeded(); exceeded {
			return r.response(conversation, finish), fmt.Errorf("%w: %d tokens", ErrBudgetExceeded, tokens)
		}
		// Replay defense: a hung tool must not outlive its run.
		if err := budgetCtx.Err(); err != nil {
			return r.response(conversation, finish), r.contextError(budgetCtx)
		}
	}
}

func (r *runner) startRunTrace(ctx context.Context, ancestry RunAncestry, input []llm.Message, started time.Time) (traceCtx context.Context, end func(RunTraceEnd)) {
	if r.opts.Tracer == nil {
		return ctx, nil
	}
	return safeStartRun(ctx, r.opts.Tracer, RunTraceStart{
		RunID:        r.runID,
		Agent:        r.name,
		Description:  r.description,
		Instructions: r.instructions,
		Input:        llm.CloneMessages(input),
		Model:        r.opts.Model.ModelID(),
		Provider:     r.opts.Model.Info().Provider,
		Session:      cloneSession(r.opts.Session),
		Ancestry:     cloneAncestry(ancestry),
		StartedAt:    started,
	})
}

func (r *runner) load(ctx context.Context) ([]llm.Message, error) {
	if r.opts.Store == nil || r.opts.Session == nil {
		return nil, nil
	}
	messages, err := r.opts.Store.Load(ctx, *r.opts.Session)
	if err != nil {
		return nil, fmt.Errorf("agent: load session: %w", err)
	}
	return messages, nil
}

func (r *runner) append(ctx context.Context, messages ...llm.Message) error {
	if r.opts.Store == nil || r.opts.Session == nil || len(messages) == 0 {
		return nil
	}
	if err := r.opts.Store.Append(ctx, *r.opts.Session, messages...); err != nil {
		return fmt.Errorf("agent: append session: %w", err)
	}
	return nil
}

func (r *runner) request(conversation []llm.Message) *llm.Request {
	messages := make([]llm.Message, 0, len(conversation)+1)
	if r.instructions != "" {
		messages = append(messages, llm.SystemMessage(r.instructions))
	}
	for i := range conversation {
		message := conversation[i].Clone()
		message.Content = llm.NonEmptyParts(message.Content)
		if isEmptyAssistant(message) {
			continue
		}
		messages = append(messages, message)
	}
	return &llm.Request{
		Messages:       messages,
		Tools:          r.tools.definitions(),
		ToolChoice:     r.opts.ToolChoice,
		Reasoning:      r.opts.Reasoning.Clone(),
		PromptCache:    r.opts.PromptCache.Clone(),
		ResponseFormat: r.opts.ResponseFormat.Clone(),
		Temperature:    cloneFloat(r.opts.Temperature),
		MaxTokens:      cloneInt(r.opts.MaxTokens),
		TopP:           cloneFloat(r.opts.TopP),
	}
}

// isEmptyAssistant reports whether an assistant message carries nothing a
// provider can replay. Persisted empty responses are harmless, but sending
// them back to a provider is not portable.
func isEmptyAssistant(message llm.Message) bool {
	return message.Role == llm.RoleAssistant &&
		len(message.Content) == 0 &&
		len(message.Provider) == 0
}

func (r *runner) response(conversation []llm.Message, finish llm.FinishReason) *Response {
	// A run can stop on tool results at a budget or step boundary. Look past
	// them so the last assistant message is still reported.
	text := ""
	thinking := ""
	for i := len(conversation) - 1; i >= 0; i-- {
		message := conversation[i]
		if message.Role != llm.RoleAssistant {
			continue
		}
		text = message.Text()
		thinking = reasoningText(message)
		break
	}
	display := make([]llm.Message, 0, len(conversation)+1)
	if r.instructions != "" {
		display = append(display, llm.SystemMessage(r.instructions))
	}
	display = append(display, llm.CloneMessages(conversation)...)
	var usage llm.Usage
	if r.budget != nil {
		usage = r.budget.snapshotUsage()
	}
	return &Response{
		RunID:        r.runID,
		Text:         text,
		Thinking:     thinking,
		ToolCalls:    append([]llm.ToolCall(nil), r.calls...),
		Messages:     display,
		FinishReason: finish,
		Steps:        r.steps,
		Usage:        usage,
	}
}

// addUsage accumulates terminal per-call snapshots into a run total.
func addUsage(total, call llm.Usage) llm.Usage {
	return llm.Usage{
		PromptTokens:     total.PromptTokens + call.PromptTokens,
		CompletionTokens: total.CompletionTokens + call.CompletionTokens,
		TotalTokens:      total.TotalTokens + call.TotalTokens,
		ReasoningTokens:  total.ReasoningTokens + call.ReasoningTokens,
		CachedTokens:     total.CachedTokens + call.CachedTokens,
		CacheWriteTokens: total.CacheWriteTokens + call.CacheWriteTokens,
	}
}

// reasoningText joins readable reasoning and summaries in part order.
func reasoningText(message llm.Message) string {
	var out strings.Builder
	for _, part := range message.Content {
		reasoning, ok := part.(*llm.ReasoningPart)
		if !ok {
			continue
		}
		out.WriteString(reasoning.Text)
		for _, summary := range reasoning.Summary {
			out.WriteString(summary)
		}
	}
	return out.String()
}

func (r *runner) contextError(ctx context.Context) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, errDurationBudget) {
		return fmt.Errorf("%w: duration %s", ErrBudgetExceeded, r.opts.Budget.MaxDuration)
	}
	if cause != nil {
		return cause
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrRunCanceled
}

func newRunID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("run_%d", time.Now().UnixNano())
	}
	return "run_" + hex.EncodeToString(buf[:])
}
