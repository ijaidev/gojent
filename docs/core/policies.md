---
title: Policies & Approvals
description: Enforce fail-closed runtime guardrails, human-in-the-loop approvals, and ordered policy chains using agent.Policy and agent.Approver.
section: core
order: 4
pkg: core/agent
---

Gojent policies (`agent.Policy`) govern model and tool calls at runtime with fail-closed semantics: once a policy is installed, any unrecognized decision or unapproved `agent.Ask` verdict resolves to `agent.Deny`. Use policies together with `agent.Approver` to require human confirmation for destructive operations, enforce security boundaries, or abort a run immediately.

## How fail-closed enforcement works

Without a policy configured on `agent.Config` or `agent.RunOptions`, tool calls execute directly. As soon as a policy is attached, the runner enforces every verdict defensively:

- `agent.DecisionUnknown` (the zero value) and any out-of-range `Decision` value are treated as `agent.Deny`.
- `agent.Ask` delegates to the configured `agent.Approver`. If no approver is configured, or if the approver returns `false` or an error, the call is denied.
- Denied tool calls never invoke the tool handler; the runtime records a denied tool result (`llm.ToolStatusDenied`) so the model can recover without leaving unanswered tool calls in the session transcript.
- `agent.Terminate` aborts the run immediately with `agent.ErrTerminated` and prevents dangling assistant tool-call messages from being persisted.

## Tool decisions

`BeforeTool` inspects the step index, requested `tool.Call`, and tool metadata (`tool.Spec`, including `tool.Annotations`) and returns one of four explicit decisions:

| Decision | Effect |
| --- | --- |
| `agent.Allow` | Execute the tool handler. |
| `agent.Deny` | Skip execution and report the denial to the model. |
| `agent.Ask` | Require `Approver.Approve` to return `true`; deny if no approver is attached. |
| `agent.Terminate` | Abort the run immediately with `agent.ErrTerminated`. |

## Gate destructive tools with Hooks and Approver

`agent.Hooks` implements `agent.Policy` using optional function fields, making it concise for single-purpose gates such as requiring approval whenever a tool declares `Annotations.Destructive`:

```go
opts := agent.RunOptions{
	Policy: agent.Hooks{
		OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
			if req.Spec.Annotations.Destructive {
				return agent.Ask, nil
			}
			return agent.Allow, nil
		},
	},
	Approver: agent.ApproverFunc(func(ctx context.Context, req agent.ToolRequest) (bool, error) {
		// Present req.Call and req.Spec to a human operator and return their choice.
		return confirmWithUser(ctx, req.Call)
	}),
}

response, err := assistant.GenerateWith(ctx, "Clean up the build directory.", opts)
```

Because approval is evaluated inside the runtime loop rather than exposed as a tool, a model cannot bypass or spoof the approval check.

## Compose policies with PolicyChain

Use `agent.PolicyChain` to layer multiple independent policies (for example, an organization-wide deny list followed by a workspace approval hook):

```go
chain := agent.PolicyChain{
	denyNetworkToolsPolicy,
	approveDestructiveToolsPolicy,
}
```

`PolicyChain` applies strict composition rules:

- `BeforeModel` and `BeforeTool` execute in slice order.
- `AfterModel` and `AfterTool` execute in reverse order, matching standard middleware unwinding.
- For `BeforeTool`, the **most restrictive decision wins** in precedence order: `agent.Terminate` > `agent.Ask` > `agent.Deny` (including `DecisionUnknown`) > `agent.Allow`.
- If any policy returns an error from `BeforeTool`, `PolicyChain` immediately returns `agent.Deny` alongside the error.

## Inspect model requests and responses

A full `agent.Policy` implementation also intercepts model turns via `BeforeModel` and `AfterModel`:

```go
type Policy interface {
	BeforeModel(ctx context.Context, req *ModelRequest) error
	AfterModel(ctx context.Context, result *ModelResult) error
	BeforeTool(ctx context.Context, req *ToolRequest) (Decision, error)
	AfterTool(ctx context.Context, result *ToolResult) error
}
```

`BeforeModel` and `AfterModel` may inspect or rewrite `req.Request` and `result.Response`, or return an error to abort the run. Keep observation-only telemetry in `agent.Sink` rather than in a policy: sinks observe events without altering execution, whereas policies decide.
