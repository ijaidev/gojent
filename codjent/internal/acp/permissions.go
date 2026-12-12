package acp

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/ijaidev/gojent/codjent/internal/app"
)

// ACP permission option identifiers. The server always offers all four so a
// client can render per-call and per-session choices.
const (
	permissionAllowOnce    = "allow_once"
	permissionAllowAlways  = "allow_always"
	permissionRejectOnce   = "reject_once"
	permissionRejectAlways = "reject_always"
)

// Session memory values for allow_always and reject_always.
const (
	permissionMemoryAllow  = "allow"
	permissionMemoryReject = "reject"
)

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId"`
}

type permissionResponse struct {
	Outcome permissionOutcome `json:"outcome"`
}

func permissionOptions() []permissionOption {
	return []permissionOption{
		{OptionID: permissionAllowOnce, Name: "Allow once", Kind: permissionAllowOnce},
		{OptionID: permissionAllowAlways, Name: "Always allow in this session", Kind: permissionAllowAlways},
		{OptionID: permissionRejectOnce, Name: "Reject", Kind: permissionRejectOnce},
		{OptionID: permissionRejectAlways, Name: "Always reject in this session", Kind: permissionRejectAlways},
	}
}

func requestPermissionParams(sessionID string, toolCall map[string]any, fallbackTitle string) map[string]any {
	title, _ := toolCall["title"].(string)
	if title == "" {
		title = fallbackTitle
	}
	return map[string]any{
		"sessionId": sessionID,
		"title":     title,
		"subject": map[string]any{
			"type":     "tool_call",
			"toolCall": toolCall,
		},
		"options": permissionOptions(),
	}
}

// runPermissions carries the metadata captured for tool calls in one prompt.
// The run goroutine records calls while the stream goroutine takes completions.
type runPermissions struct {
	planMode bool

	mu      sync.Mutex
	records map[string]*toolCallRecord
}

func newRunPermissions(planMode bool) *runPermissions {
	return &runPermissions{planMode: planMode, records: make(map[string]*toolCallRecord)}
}

func (p *runPermissions) record(id string, record *toolCallRecord) {
	if p == nil || id == "" || record == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records[id] = record
}

// take returns and forgets the record for a completed call.
func (p *runPermissions) take(id string) *toolCallRecord {
	if p == nil || id == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	record := p.records[id]
	delete(p.records, id)
	return record
}

// approveTool resolves one ACP tool call: read/search tools pass silently,
// remembered session decisions apply immediately, and everything else asks the
// client through session/request_permission. A canceled or failed request is a
// denial, never a failed turn.
func (s *Server) approveTool(ctx context.Context, sess *session, permissions *runPermissions, req app.ToolApprovalRequest) (app.ToolApprovalDecision, error) {
	snapshot := sess.snapshotFile(req.Name, req.Arguments)
	identity, _ := sess.mcpIdentity(req.Name)
	record := &toolCallRecord{
		title:     toolTitle(req.Name, req.Arguments),
		kind:      toolKind(req.Name),
		locations: sess.toolLocations(req.Name, req.Arguments, snapshot),
		file:      snapshot,
		newText:   snapshottedText(snapshot, req.Name, toolArguments(req.Arguments)),
		mcp:       identity,
		arguments: toolArguments(req.Arguments),
	}
	if identity != nil {
		record.title = "Run MCP " + identity.server + "." + identity.tool
		record.kind = "other"
	}
	permissions.record(req.ToolCallID, record)

	if permissions.planMode && sess.toolMutates(req.Name, req.Arguments) {
		return app.ToolApprovalDecision{
			Allow: false,
			Note:  "Plan mode is active; mutating tools are blocked until the user switches to Default mode",
		}, nil
	}
	if !sess.toolNeedsPermission(req.Name, req.Arguments) {
		return app.ToolApprovalDecision{Allow: true}, nil
	}
	switch sess.permissionFor(req.Name) {
	case permissionMemoryAllow:
		return app.ToolApprovalDecision{Allow: true}, nil
	case permissionMemoryReject:
		return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
	}

	toolCall := sess.toolCallFields(req.ToolCallID, req.Name, req.Arguments, "pending", snapshot)
	endAction := sess.beginAction(ctx, func() {
		s.notifyState(sess.id, "requires_action")
	})
	result, rpcErr := s.request(ctx, "session/request_permission",
		requestPermissionParams(sess.id, toolCall, record.title))
	endAction(ctx.Err() == nil, func() {
		s.notifyState(sess.id, "running")
	})
	if rpcErr != nil {
		return app.ToolApprovalDecision{Allow: false, Note: "permission request did not complete"}, nil //nolint:nilerr // an unanswered request fails closed
	}

	var response permissionResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return app.ToolApprovalDecision{Allow: false, Note: "permission response was invalid"}, nil //nolint:nilerr // malformed responses fail closed
	}
	switch response.Outcome.Outcome {
	case "selected":
		switch response.Outcome.OptionID {
		case permissionAllowOnce:
			if sess.permissionFor(req.Name) == permissionMemoryReject {
				return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
			}
			return app.ToolApprovalDecision{Allow: true}, nil
		case permissionAllowAlways:
			if !sess.tryRememberAllow(req.Name) {
				return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
			}
			return app.ToolApprovalDecision{Allow: true}, nil
		case permissionRejectAlways:
			sess.rememberPermission(req.Name, permissionMemoryReject)
			return app.ToolApprovalDecision{Allow: false, Note: "rejected for this session"}, nil
		case permissionRejectOnce:
			return app.ToolApprovalDecision{Allow: false, Note: "rejected"}, nil
		default:
			return app.ToolApprovalDecision{Allow: false, Note: "unknown permission option"}, nil
		}
	case "cancelled": //nolint:misspell // ACP defines the British spelling.
		return app.ToolApprovalDecision{Allow: false, Note: "permission request was denied by the client"}, nil
	default:
		return app.ToolApprovalDecision{Allow: false, Note: "permission request returned no outcome"}, nil
	}
}

// toolNeedsPermission applies the built-in mutating-tool policy and uses MCP
// annotations for external tools. Missing or unrecognized MCP metadata is
// treated as non-read-only, matching gojent/mcp's conservative default.
func (sess *session) toolNeedsPermission(name, rawArguments string) bool {
	if _, ok := sess.mcpIdentity(name); ok {
		return !sess.mcpToolReadOnly(name)
	}
	return toolCallNeedsPermission(sess.subagents, name, rawArguments)
}

// permissionFor returns the remembered session decision for a tool, if any.
func (sess *session) permissionFor(tool string) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.permissions[tool]
}

func (sess *session) rememberPermission(tool, decision string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.permissions[tool] = decision
}

// tryRememberAllow records permissionMemoryAllow unless permissionMemoryReject
// was already recorded for tool. It reports whether the tool remains allowed.
func (sess *session) tryRememberAllow(tool string) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.permissions[tool] == permissionMemoryReject {
		return false
	}
	sess.permissions[tool] = permissionMemoryAllow
	return true
}
