package agent

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

// DefaultToolTimeout bounds a single tool execution when
// RunOptions.ToolTimeout is zero.
const DefaultToolTimeout = 2 * time.Minute

// DefaultMaxParallelTools is the maximum number of parallel-safe local tools
// executed concurrently within a step when MaxParallelTools is zero or
// negative.
const DefaultMaxParallelTools = 8

type defaultTimeoutExempter interface {
	skipDefaultToolTimeout() bool
}

type noDefaultTimeoutTool struct {
	tool.Tool
}

func (noDefaultTimeoutTool) skipDefaultToolTimeout() bool { return true }

// WithoutDefaultToolTimeout wraps t so the runner does not apply
// DefaultToolTimeout or RunOptions.ToolTimeout to it. Enclosing run deadlines
// such as Budget.MaxDuration and context cancellation still apply.
func WithoutDefaultToolTimeout(t tool.Tool) tool.Tool {
	if tool.IsNilTool(t) {
		return nil
	}
	if isToolTimeoutExempt(t) {
		return t
	}
	return noDefaultTimeoutTool{Tool: t}
}

func isToolTimeoutExempt(t tool.Tool) bool {
	exempter, ok := t.(defaultTimeoutExempter)
	return ok && exempter.skipDefaultToolTimeout()
}

type localToolCall struct {
	call  tool.Call
	impl  tool.Tool
	found bool
	spec  tool.Spec
}

func (r *runner) maxParallelTools() int {
	if r.opts.MaxParallelTools <= 0 {
		return DefaultMaxParallelTools
	}
	return r.opts.MaxParallelTools
}

// runTools partitions locally-runnable calls into contiguous batches (parallel
// batches of parallel-safe tools separated by sequential barrier calls) and
// groups every result into one user message in exact original call order.
// Server calls are recorded in the assistant message and never executed.
func (r *runner) runTools(ctx context.Context, assistant llm.Message, step int) (llm.Message, bool, error) {
	calls := make([]localToolCall, 0, len(assistant.ToolCalls()))
	for index, part := range assistant.Content {
		callPart, ok := part.(*llm.ToolCallPart)
		if !ok {
			continue
		}
		raw := callPart.ToolCall
		if raw.EffectiveKind() == llm.ToolKindServer {
			continue
		}
		call := tool.Call{
			ID:             raw.CallID,
			Index:          index,
			Name:           raw.Name,
			Kind:           raw.EffectiveKind(),
			Arguments:      append([]byte(nil), raw.Input...),
			IdempotencyKey: raw.CallID,
		}
		var spec tool.Spec
		impl, found := r.tools.byName[call.Name]
		if found {
			spec = impl.Spec()
		}
		calls = append(calls, localToolCall{
			call:  call,
			impl:  impl,
			found: found,
			spec:  spec,
		})
	}
	if len(calls) == 0 {
		return llm.Message{}, false, nil
	}

	outcomes := make([]toolCallOutcome, len(calls))
	for start := 0; start < len(calls); {
		end := start + 1
		if calls[start].spec.ExecutionMode != tool.ExecutionSequential {
			for end < len(calls) && calls[end].spec.ExecutionMode != tool.ExecutionSequential {
				end++
			}
		}
		if err := r.runToolBatch(ctx, calls[start:end], outcomes[start:end], step); err != nil {
			return llm.Message{}, false, err
		}
		start = end
	}

	results := make([]llm.ToolResult, 0, len(calls))
	budgetExceeded := false
	for i := range outcomes {
		if outcomes[i].hasResult {
			results = append(results, outcomes[i].result)
		}
		budgetExceeded = budgetExceeded || outcomes[i].budgetExceeded
	}

	if len(results) == 0 {
		return llm.Message{}, budgetExceeded, nil
	}
	return llm.ToolResultsMessage(results...), budgetExceeded, nil
}

func (r *runner) runToolBatch(ctx context.Context, batch []localToolCall, outcomes []toolCallOutcome, step int) error {
	parallel := r.maxParallelTools()
	if remaining, hasLimit := r.budget.remainingToolCalls(); hasLimit && remaining > 0 && remaining < parallel {
		parallel = remaining
	}

	if len(batch) == 1 || parallel <= 1 {
		for i := range batch {
			item := batch[i]
			r.emit(ToolStart{Step: step, Call: item.call, Spec: item.spec})
			outcome := r.runToolCall(ctx, item.impl, item.found, item.call, item.spec, step)
			outcomes[i] = outcome
			r.emitToolEnd(step, item.call, outcome)
			if outcome.fatal != nil {
				return outcome.fatal
			}
		}
		return nil
	}

	batchCtx, cancelBatch := context.WithCancelCause(ctx)
	defer cancelBatch(nil)

	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range batch {
		wg.Add(1)
		go func(idx int, item localToolCall) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-batchCtx.Done():
				return
			}
			if batchCtx.Err() != nil {
				return
			}

			r.emit(ToolStart{Step: step, Call: item.call, Spec: item.spec})
			outcome := r.runToolCall(batchCtx, item.impl, item.found, item.call, item.spec, step)
			outcomes[idx] = outcome
			r.emitToolEnd(step, item.call, outcome)
			if outcome.fatal != nil {
				cancelBatch(outcome.fatal)
			}
		}(i, batch[i])
	}
	wg.Wait()

	for i := range outcomes {
		if outcomes[i].fatal != nil {
			return outcomes[i].fatal
		}
	}
	for i := range outcomes {
		if !outcomes[i].hasResult {
			return r.contextError(ctx)
		}
	}
	return nil
}

func (r *runner) emitToolEnd(step int, call tool.Call, outcome toolCallOutcome) {
	var message *llm.Message
	if outcome.hasResult {
		observed := resultMessage(outcome.result)
		message = &observed
	}
	r.emit(ToolEnd{
		Step:    step,
		Call:    call,
		Result:  outcome.raw,
		Message: message,
		Err:     outcome.err,
	})
}

// toolCallOutcome is the result of one tool call. fatal aborts the run before
// a result can be recorded. raw is the tool package result for policy hooks.
type toolCallOutcome struct {
	result         llm.ToolResult
	hasResult      bool
	raw            *tool.Result
	err            error
	fatal          error
	budgetExceeded bool
}

func (r *runner) startToolTrace(ctx context.Context, step int, call tool.Call, spec tool.Spec) (traceCtx context.Context, end func(ToolTraceEnd)) {
	if r.opts.Tracer == nil {
		return ctx, nil
	}
	call.Arguments = append([]byte(nil), call.Arguments...)
	return safeStartTool(ctx, r.opts.Tracer, ToolTraceStart{
		Step:      step,
		Call:      call,
		Spec:      cloneToolSpec(spec),
		StartedAt: time.Now(),
	})
}

// runToolCall applies the tool budget and policy, executes the tool, and
// encodes its result. Fatal policy failures still return an outcome so the
// caller can close the ToolStart/ToolEnd pair.
func (r *runner) runToolCall(ctx context.Context, impl tool.Tool, found bool, call tool.Call, spec tool.Spec, step int) (outcome toolCallOutcome) {
	callCtx := withActiveCallID(ctx, call.ID)
	callCtx, endTool := r.startToolTrace(callCtx, step, call, spec)
	outcomeKind := ToolOutcomeError
	defer func() {
		if endTool != nil {
			endTool(ToolTraceEnd{
				Outcome: outcomeKind,
				Result:  cloneToolResult(outcome.raw),
				Err:     outcome.err,
			})
		}
	}()

	if r.budget.toolBudgetExhausted() {
		outcomeKind = ToolOutcomeBudgetExceeded
		err := fmt.Errorf("%w: tool call budget exceeded", ErrBudgetExceeded)
		return toolCallOutcome{
			result:         toolErrorResult(call, llm.ToolStatusError, err),
			hasResult:      true,
			err:            err,
			budgetExceeded: true,
		}
	}

	decision, policyErr := r.beforeTool(callCtx, step, call, spec)
	if policyErr != nil {
		outcomeKind = ToolOutcomeError
		return toolCallOutcome{err: policyErr, fatal: policyErr}
	}
	if decision == Terminate {
		outcomeKind = ToolOutcomeTerminated
		return toolCallOutcome{err: ErrTerminated, fatal: ErrTerminated}
	}
	if decision != Allow {
		outcomeKind = ToolOutcomeDenied
		// Deny, an unresolved Ask, and unknown decisions all fail closed.
		return toolCallOutcome{
			result:    toolErrorResult(call, llm.ToolStatusDenied, ErrToolDenied),
			hasResult: true,
			err:       ErrToolDenied,
		}
	}

	if !found {
		err := fmt.Errorf("agent: tool %q not found", call.Name)
		if afterErr := r.afterTool(callCtx, step, call, nil, err); afterErr != nil {
			outcomeKind = ToolOutcomeError
			return toolCallOutcome{err: afterErr, fatal: afterErr}
		}
		outcomeKind = ToolOutcomeNotFound
		return toolCallOutcome{
			result:    toolErrorResult(call, llm.ToolStatusError, err),
			hasResult: true,
			err:       err,
		}
	}

	if !r.budget.reserveToolCall() {
		outcomeKind = ToolOutcomeBudgetExceeded
		err := fmt.Errorf("%w: tool call budget exceeded", ErrBudgetExceeded)
		return toolCallOutcome{
			result:         toolErrorResult(call, llm.ToolStatusError, err),
			hasResult:      true,
			err:            err,
			budgetExceeded: true,
		}
	}

	result, execErr := r.executeTool(callCtx, impl, call)
	if afterErr := r.afterTool(callCtx, step, call, &result, execErr); afterErr != nil {
		outcomeKind = ToolOutcomeError
		return toolCallOutcome{raw: &result, err: afterErr, fatal: afterErr}
	}
	if execErr != nil {
		outcomeKind = ToolOutcomeError
		return toolCallOutcome{
			result:    toolErrorResult(call, llm.ToolStatusError, execErr),
			hasResult: true,
			raw:       &result,
			err:       execErr,
		}
	}

	canonical, encodeErr := canonicalResult(call, result, llm.ToolStatusCompleted)
	if encodeErr != nil {
		outcomeKind = ToolOutcomeError
		return toolCallOutcome{
			result:    toolErrorResult(call, llm.ToolStatusError, encodeErr),
			hasResult: true,
			raw:       &result,
			err:       encodeErr,
		}
	}
	outcomeKind = ToolOutcomeCompleted
	return toolCallOutcome{result: canonical, hasResult: true, raw: &result}
}

func (r *runner) beforeTool(ctx context.Context, step int, call tool.Call, spec tool.Spec) (Decision, error) {
	layers := r.approvalLayers
	if len(layers) == 0 && r.opts.Policy != nil {
		layers = []approvalLayer{{
			policy:   r.opts.Policy,
			approver: newApproverEntry(r.opts.Approver),
		}}
	}
	if len(layers) == 0 {
		return Allow, nil
	}

	req := ToolRequest{Step: step, Call: call, Spec: spec}
	decisions := make([]Decision, len(layers))
	worst := Allow
	for i, layer := range layers {
		if layer.policy == nil {
			decisions[i] = Allow
			continue
		}
		var decision Decision
		err := callPolicy(func() error {
			var policyErr error
			decision, policyErr = layer.policy.BeforeTool(ctx, &req)
			return policyErr
		})
		if err != nil {
			return Deny, err
		}
		decisions[i] = decision
		if decision.strictSeverity() > worst.strictSeverity() {
			worst = decision
		}
	}

	if worst == Terminate {
		return Terminate, nil
	}
	if worst != Allow && worst != Ask {
		return Deny, nil
	}
	if worst == Allow {
		return Allow, nil
	}

	var approved []*approverEntry
	for i, layer := range layers {
		if decisions[i] != Ask {
			continue
		}
		if layer.approver == nil || layer.approver.approver == nil {
			return Deny, nil
		}
		if hasApprover(approved, layer.approver) {
			continue
		}
		ok, approveErr := callApprove(func() (bool, error) {
			return layer.approver.approver.Approve(ctx, req)
		})
		if approveErr != nil {
			return Deny, approveErr
		}
		if !ok {
			return Deny, nil
		}
		approved = append(approved, layer.approver)
	}
	return Allow, nil
}

func hasApprover(list []*approverEntry, target *approverEntry) bool {
	for _, item := range list {
		if sameApprover(item, target) {
			return true
		}
	}
	return false
}

func (r *runner) afterTool(ctx context.Context, step int, call tool.Call, result *tool.Result, err error) error {
	if r.opts.Policy == nil {
		return nil
	}
	return callPolicy(func() error {
		return r.opts.Policy.AfterTool(ctx, &ToolResult{Step: step, Call: call, Result: result, Err: err})
	})
}

func (r *runner) executeTool(ctx context.Context, impl tool.Tool, call tool.Call) (tool.Result, error) {
	ctx = tool.WithCallID(ctx, call.ID)
	if isToolTimeoutExempt(impl) {
		return callTool(ctx, impl, call)
	}
	timeout := r.opts.ToolTimeout
	if timeout == 0 {
		timeout = DefaultToolTimeout
	}
	if timeout <= 0 {
		return callTool(ctx, impl, call)
	}

	toolCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type outcome struct {
		result tool.Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				done <- outcome{err: &PanicError{Value: recovered, Stack: debug.Stack()}}
			}
		}()
		result, err := impl.Execute(toolCtx, call)
		done <- outcome{result: result, err: err}
	}()

	select {
	case out := <-done:
		return out.result, out.err
	case <-toolCtx.Done():
		return tool.Result{}, fmt.Errorf("agent: tool %q: %w", call.Name, toolCtx.Err())
	}
}
