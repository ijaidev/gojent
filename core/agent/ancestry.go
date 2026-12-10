package agent

import (
	"context"
	"slices"
)

// DefaultMaxSubagentDepth is the maximum subagent nesting depth used when no
// explicit depth limit is configured.
const DefaultMaxSubagentDepth = 4

// RunAncestry describes a run's position in a parent-child delegation tree.
type RunAncestry struct {
	RunID           string   `json:"run_id"`
	ParentRunID     string   `json:"parent_run_id,omitempty"`
	ParentCallID    string   `json:"parent_call_id,omitempty"`
	ParentSessionID string   `json:"parent_session_id,omitempty"`
	AgentPath       []string `json:"agent_path"`
	Depth           int      `json:"depth"`
}

type ancestryContextKey struct{}
type runtimeContextKey struct{}

// runRuntime carries immutable parent-run metadata and shared runtime handles
// across tool boundaries so nested subagent runs can derive ancestry, enforce
// depth and shared budgets, inherit policies, and forward events.
type runRuntime struct {
	ancestry       RunAncestry
	callID         string
	sessionID      string
	maxDepth       int
	budget         *budgetTracker
	policy         Policy
	approver       Approver
	approverEntry  *approverEntry
	approvalLayers []approvalLayer
	tracer         Tracer
	emit           func(Event)
}

func cloneAncestry(a RunAncestry) RunAncestry {
	a.AgentPath = slices.Clone(a.AgentPath)
	return a
}

func withRunState(ctx context.Context, rt runRuntime) context.Context {
	ancestry := cloneAncestry(rt.ancestry)
	rt.ancestry = ancestry
	rt.approvalLayers = slices.Clone(rt.approvalLayers)
	ctx = context.WithValue(ctx, ancestryContextKey{}, ancestry)
	return context.WithValue(ctx, runtimeContextKey{}, rt)
}

func withActiveCallID(ctx context.Context, callID string) context.Context {
	rt, ok := runtimeFromContext(ctx)
	if !ok {
		return ctx
	}
	rt.callID = callID
	return context.WithValue(ctx, runtimeContextKey{}, rt)
}

func withCompactionBudget(ctx context.Context) (context.Context, *budgetTracker) {
	compactBudget := newBudgetTracker(nil, Budget{})
	rt, ok := runtimeFromContext(ctx)
	if !ok {
		return ctx, compactBudget
	}
	rt.budget = compactBudget
	return context.WithValue(ctx, runtimeContextKey{}, rt), compactBudget
}

func runtimeFromContext(ctx context.Context) (runRuntime, bool) {
	if ctx == nil {
		return runRuntime{}, false
	}
	rt, ok := ctx.Value(runtimeContextKey{}).(runRuntime)
	return rt, ok
}

// AncestryFromContext returns a defensive copy of the RunAncestry attached to
// ctx, if any.
func AncestryFromContext(ctx context.Context) (RunAncestry, bool) {
	if ctx == nil {
		return RunAncestry{}, false
	}
	ancestry, ok := ctx.Value(ancestryContextKey{}).(RunAncestry)
	if !ok {
		return RunAncestry{}, false
	}
	return cloneAncestry(ancestry), true
}

// CallIDFromContext returns the active tool call ID inside a tool execution or
// policy/approver callback, if any.
func CallIDFromContext(ctx context.Context) (string, bool) {
	rt, ok := runtimeFromContext(ctx)
	if !ok || rt.callID == "" {
		return "", false
	}
	return rt.callID, true
}
