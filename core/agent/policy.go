package agent

import (
	"context"
	"reflect"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

// Decision is a policy's verdict for a tool call.
type Decision int

const (
	// DecisionUnknown is the zero value. It is treated as Deny so a policy
	// that fails to return a decision fails closed.
	DecisionUnknown Decision = iota
	// Allow executes the tool.
	Allow
	// Deny skips the tool and reports the denial to the model.
	Deny
	// Ask requires an approver. Without one, the call is denied.
	Ask
	// Terminate aborts the run.
	Terminate
)

// String renders a decision.
func (d Decision) String() string {
	switch d {
	case Allow:
		return "allow"
	case Deny:
		return "deny"
	case Ask:
		return "ask"
	case Terminate:
		return "terminate"
	default:
		return "unknown"
	}
}

// severity ranks decisions by restrictiveness. Unrecognized values, including
// DecisionUnknown, rank with Deny so a policy cannot accidentally allow a call
// by returning an out-of-range value.
func (d Decision) severity() int {
	switch d {
	case Terminate:
		return 4
	case Ask:
		return 3
	case Allow:
		return 1
	default:
		return 2
	}
}

// ModelRequest is passed to Policy.BeforeModel.
type ModelRequest struct {
	Step    int
	Request *llm.Request
}

// ModelResult is passed to Policy.AfterModel.
type ModelResult struct {
	Step     int
	Request  *llm.Request
	Response *llm.Response
	Err      error
}

// ToolRequest is passed to Policy.BeforeTool.
type ToolRequest struct {
	Step int
	Call tool.Call
	Spec tool.Spec
}

// ToolResult is passed to Policy.AfterTool.
type ToolResult struct {
	Step   int
	Call   tool.Call
	Result *tool.Result
	Err    error
}

// Policy controls a run. Sinks observe; policies decide.
//
// BeforeModel and AfterModel may mutate the request/response. Returning an
// error aborts the run. BeforeTool returns a Decision; Deny tells the model,
// Ask delegates to an Approver, and Terminate aborts.
type Policy interface {
	BeforeModel(ctx context.Context, req *ModelRequest) error
	AfterModel(ctx context.Context, result *ModelResult) error
	BeforeTool(ctx context.Context, req *ToolRequest) (Decision, error)
	AfterTool(ctx context.Context, result *ToolResult) error
}

// Hooks is a function-field Policy. Every field is optional.
type Hooks struct {
	OnBeforeModel func(ctx context.Context, req *ModelRequest) error
	OnAfterModel  func(ctx context.Context, result *ModelResult)
	OnBeforeTool  func(ctx context.Context, req *ToolRequest) (Decision, error)
	OnAfterTool   func(ctx context.Context, result *ToolResult)
}

// BeforeModel implements Policy.
func (h Hooks) BeforeModel(ctx context.Context, req *ModelRequest) error {
	if h.OnBeforeModel == nil {
		return nil
	}
	return h.OnBeforeModel(ctx, req)
}

// AfterModel implements Policy.
func (h Hooks) AfterModel(ctx context.Context, result *ModelResult) error {
	if h.OnAfterModel != nil {
		h.OnAfterModel(ctx, result)
	}
	return nil
}

// BeforeTool implements Policy.
func (h Hooks) BeforeTool(ctx context.Context, req *ToolRequest) (Decision, error) {
	if h.OnBeforeTool == nil {
		return Allow, nil
	}
	return h.OnBeforeTool(ctx, req)
}

// AfterTool implements Policy.
func (h Hooks) AfterTool(ctx context.Context, result *ToolResult) error {
	if h.OnAfterTool != nil {
		h.OnAfterTool(ctx, result)
	}
	return nil
}

// Approver resolves Ask decisions. An approval request contains the same call
// metadata a policy sees.
type Approver interface {
	Approve(ctx context.Context, req ToolRequest) (bool, error)
}

// ApproverFunc adapts a function to Approver.
type ApproverFunc func(ctx context.Context, req ToolRequest) (bool, error)

// Approve implements Approver.
func (f ApproverFunc) Approve(ctx context.Context, req ToolRequest) (bool, error) {
	return f(ctx, req)
}

// PolicyChain composes policies in order. Before hooks run in order and
// After hooks run in reverse order.
type PolicyChain []Policy

// BeforeModel implements Policy.
func (c PolicyChain) BeforeModel(ctx context.Context, req *ModelRequest) error {
	for _, policy := range c {
		if policy == nil {
			continue
		}
		if err := policy.BeforeModel(ctx, req); err != nil {
			return err
		}
	}
	return nil
}

// AfterModel implements Policy. After hooks run in reverse order.
func (c PolicyChain) AfterModel(ctx context.Context, result *ModelResult) error {
	for i := len(c) - 1; i >= 0; i-- {
		if c[i] == nil {
			continue
		}
		if err := c[i].AfterModel(ctx, result); err != nil {
			return err
		}
	}
	return nil
}

// BeforeTool implements Policy. The most restrictive decision wins:
// Terminate, then Ask, then Deny (including DecisionUnknown).
func (c PolicyChain) BeforeTool(ctx context.Context, req *ToolRequest) (Decision, error) {
	decision := Allow
	for _, policy := range c {
		if policy == nil {
			continue
		}
		next, err := policy.BeforeTool(ctx, req)
		if err != nil {
			return Deny, err
		}
		if next.severity() > decision.severity() {
			decision = next
		}
	}
	return decision, nil
}

// AfterTool implements Policy. After hooks run in reverse order.
func (c PolicyChain) AfterTool(ctx context.Context, result *ToolResult) error {
	for i := len(c) - 1; i >= 0; i-- {
		if c[i] == nil {
			continue
		}
		if err := c[i].AfterTool(ctx, result); err != nil {
			return err
		}
	}
	return nil
}

// strictSeverity ranks decisions for fail-closed parent/child policy
// inheritance: Terminate > Deny / DecisionUnknown > Ask > Allow.
func (d Decision) strictSeverity() int {
	switch d {
	case Terminate:
		return 4
	case Ask:
		return 2
	case Allow:
		return 1
	default:
		return 3
	}
}

// inheritedPolicy combines a parent policy and a child policy so a child can
// narrow permissions but never relax a parent's Deny or Terminate verdict.
type inheritedPolicy struct {
	parent Policy
	child  Policy
}

func (p inheritedPolicy) BeforeModel(ctx context.Context, req *ModelRequest) error {
	if p.parent != nil {
		if err := p.parent.BeforeModel(ctx, req); err != nil {
			return err
		}
	}
	if p.child != nil {
		if err := p.child.BeforeModel(ctx, req); err != nil {
			return err
		}
	}
	return nil
}

func (p inheritedPolicy) AfterModel(ctx context.Context, result *ModelResult) error {
	if p.child != nil {
		if err := p.child.AfterModel(ctx, result); err != nil {
			return err
		}
	}
	if p.parent != nil {
		if err := p.parent.AfterModel(ctx, result); err != nil {
			return err
		}
	}
	return nil
}

func (p inheritedPolicy) BeforeTool(ctx context.Context, req *ToolRequest) (Decision, error) {
	decision := Allow
	for _, policy := range []Policy{p.parent, p.child} {
		if policy == nil {
			continue
		}
		next, err := policy.BeforeTool(ctx, req)
		if err != nil {
			return Deny, err
		}
		if next.strictSeverity() > decision.strictSeverity() {
			decision = next
		}
	}
	return decision, nil
}

func (p inheritedPolicy) AfterTool(ctx context.Context, result *ToolResult) error {
	if p.child != nil {
		if err := p.child.AfterTool(ctx, result); err != nil {
			return err
		}
	}
	if p.parent != nil {
		if err := p.parent.AfterTool(ctx, result); err != nil {
			return err
		}
	}
	return nil
}

// approverEntry tracks a distinct Approver instance by pointer identity when
// inherited across layers, avoiding runtime panics on uncomparable Approver
// implementations such as ApproverFunc.
type approverEntry struct {
	approver Approver
}

func newApproverEntry(approver Approver) *approverEntry {
	if approver == nil {
		return nil
	}
	return &approverEntry{approver: approver}
}

func sameApprover(a, b *approverEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a == b {
		return true
	}
	va, vb := reflect.ValueOf(a.approver), reflect.ValueOf(b.approver)
	if !va.IsValid() || !vb.IsValid() || va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return va.Pointer() == vb.Pointer()
	}
	return false
}

type approvalLayer struct {
	policy   Policy
	approver *approverEntry
}
