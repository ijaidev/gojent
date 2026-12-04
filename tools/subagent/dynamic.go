package subagent

import (
	"context"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/tool"
)

// DefineInput configures a runtime dynamic subagent profile.
type DefineInput struct {
	Name         string        `json:"name"`
	Description  string        `json:"description,omitempty"`
	Instructions string        `json:"instructions"`
	ToolNames    []string      `json:"tool_names,omitempty"`
	Workspace    WorkspaceMode `json:"workspace,omitempty"`
	AllowNested  bool          `json:"allow_nested,omitempty"`
	Budget       agent.Budget  `json:"-"`
}

// Define registers a capability-attenuated dynamic subagent profile at runtime.
// It fails closed when DynamicConfig is nil, when requested tools exceed the
// dynamic allowlist, or when worktree/nesting/budget capabilities exceed the
// configured ceiling.
func (m *Manager) Define(ctx context.Context, input DefineInput) (Profile, error) {
	if err := ctx.Err(); err != nil {
		return Profile{}, err
	}
	if m.cfg.Dynamic == nil {
		return Profile{}, ErrDynamicDisabled
	}

	name, err := validateProfileName(input.Name)
	if err != nil {
		return Profile{}, fmt.Errorf("%w: invalid profile name %q", err, input.Name)
	}
	ws := input.Workspace
	if ws == "" {
		ws = WorkspaceInherit
	}
	if !ws.valid() {
		return Profile{}, fmt.Errorf("%w: invalid workspace mode %q", ErrInvalidProfile, ws)
	}
	if ws == WorkspaceWorktree && !m.cfg.Dynamic.AllowWorktree {
		return Profile{}, fmt.Errorf("%w: worktree workspace is not permitted for dynamic profiles", ErrCapabilityDenied)
	}
	if input.AllowNested && !m.cfg.Dynamic.AllowNested {
		return Profile{}, fmt.Errorf("%w: nested subagents are not permitted for dynamic profiles", ErrCapabilityDenied)
	}
	if input.Budget.MaxSteps < 0 || input.Budget.MaxToolCalls < 0 || input.Budget.MaxTotalTokens < 0 || input.Budget.MaxDuration < 0 {
		return Profile{}, fmt.Errorf("%w: budget limits cannot be negative", ErrInvalidProfile)
	}

	allowedNames := m.dynamicAllowlist()
	requestedNames := make([]string, 0, len(input.ToolNames))
	seen := make(map[string]struct{}, len(input.ToolNames))
	for _, raw := range input.ToolNames {
		toolName := strings.TrimSpace(raw)
		if toolName == "" {
			return Profile{}, fmt.Errorf("%w: tool name cannot be blank", ErrCapabilityDenied)
		}
		if _, ok := allowedNames[toolName]; !ok {
			return Profile{}, fmt.Errorf("%w: tool %q is not in dynamic allowlist", ErrCapabilityDenied, toolName)
		}
		if _, dup := seen[toolName]; dup {
			continue
		}
		seen[toolName] = struct{}{}
		requestedNames = append(requestedNames, toolName)
	}

	cappedBudget := clampBudget(input.Budget, m.cfg.Dynamic.MaxBudget)
	profile := Profile{
		Name:         name,
		Description:  strings.TrimSpace(input.Description),
		Instructions: input.Instructions,
		ToolNames:    requestedNames,
		Budget:       cappedBudget,
		Policy:       m.cfg.Dynamic.Policy,
		Workspace:    ws,
		AllowNested:  input.AllowNested,
		isDynamic:    true,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Profile{}, ErrClosed
	}
	if _, exists := m.profiles[name]; exists {
		return Profile{}, fmt.Errorf("%w: %s", ErrProfileExists, name)
	}
	if _, exists := m.dynamicProfiles[name]; exists {
		return Profile{}, fmt.Errorf("%w: %s", ErrProfileExists, name)
	}
	if len(m.dynamicProfiles) >= m.cfg.Dynamic.MaxProfiles {
		return Profile{}, fmt.Errorf("%w: max %d dynamic profiles", ErrProfileLimit, m.cfg.Dynamic.MaxProfiles)
	}
	m.dynamicProfiles[name] = profile
	return cloneProfile(profile), nil
}

func (m *Manager) dynamicAllowlist() map[string]tool.Tool {
	allowed := make(map[string]tool.Tool)
	if m.cfg.Dynamic == nil {
		return allowed
	}
	for _, t := range m.cfg.Dynamic.AllowedTools {
		if tool.IsNilTool(t) {
			continue
		}
		name := strings.TrimSpace(t.Spec().Name)
		if name != "" {
			allowed[name] = t
		}
	}
	for _, raw := range m.cfg.Dynamic.AllowedToolNames {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, exists := allowed[name]; !exists {
			allowed[name] = nil
		}
	}
	return allowed
}

func clampBudget(requested, ceiling agent.Budget) agent.Budget {
	out := requested
	if ceiling.MaxSteps > 0 && (out.MaxSteps <= 0 || out.MaxSteps > ceiling.MaxSteps) {
		out.MaxSteps = ceiling.MaxSteps
	}
	if ceiling.MaxToolCalls > 0 && (out.MaxToolCalls <= 0 || out.MaxToolCalls > ceiling.MaxToolCalls) {
		out.MaxToolCalls = ceiling.MaxToolCalls
	}
	if ceiling.MaxTotalTokens > 0 && (out.MaxTotalTokens <= 0 || out.MaxTotalTokens > ceiling.MaxTotalTokens) {
		out.MaxTotalTokens = ceiling.MaxTotalTokens
	}
	if ceiling.MaxDuration > 0 && (out.MaxDuration <= 0 || out.MaxDuration > ceiling.MaxDuration) {
		out.MaxDuration = ceiling.MaxDuration
	}
	return out
}
