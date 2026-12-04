package subagent

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

// WorkspaceMode selects how a subagent's working directory is provisioned.
type WorkspaceMode string

const (
	// WorkspaceInherit shares the parent's workspace directory without isolation.
	WorkspaceInherit WorkspaceMode = "inherit"
	// WorkspaceWorktree provisions an isolated git worktree and branch for the subagent.
	WorkspaceWorktree WorkspaceMode = "worktree"
)

func (m WorkspaceMode) valid() bool {
	switch m {
	case "", WorkspaceInherit, WorkspaceWorktree:
		return true
	default:
		return false
	}
}

// Status is the lifecycle state of a managed subagent.
type Status string

const (
	// StatusRunning means the subagent is currently executing or has queued turns.
	StatusRunning Status = "running"
	// StatusCompleted means the subagent finished its latest turn without error.
	StatusCompleted Status = "completed"
	// StatusFailed means the subagent's latest turn terminated with an error.
	StatusFailed Status = "failed"
	// StatusCanceled means the subagent was canceled via Cancel, Close, or parent cancellation.
	StatusCanceled Status = "canceled"
)

// Profile defines a reusable subagent specialization.
type Profile struct {
	// Name uniquely identifies the profile within a Manager. Required.
	Name string
	// Description explains when to delegate to this profile.
	Description string
	// Instructions is the system prompt for subagents using this profile.
	Instructions string
	// Model overrides ManagerConfig.DefaultModel when non-nil.
	Model llm.Model
	// Tools provides explicit tools for the subagent.
	Tools []tool.Tool
	// ToolNames names tools resolved via ToolBuilder or DynamicConfig.AllowedTools.
	ToolNames []string
	// Budget bounds each turn of the subagent.
	Budget agent.Budget
	// Policy enforces per-profile model and tool rules (always combined
	// fail-closed with parent policy).
	Policy agent.Policy
	// Approver resolves Ask decisions when not inherited from parent.
	Approver agent.Approver
	// Retry configures transient model retries.
	Retry agent.RetryPolicy
	// Reasoning overrides reasoning configuration.
	Reasoning *llm.ReasoningConfig
	// Temperature overrides sampling temperature.
	Temperature *float64
	// MaxTokens overrides output token limit.
	MaxTokens *int
	// TopP overrides nucleus sampling.
	TopP *float64
	// Workspace selects WorkspaceInherit (default) or WorkspaceWorktree.
	Workspace WorkspaceMode
	// AllowNested grants the subagent access to this manager's subagent tools,
	// still strictly bounded by MaxDepth.
	AllowNested bool

	isDynamic bool
}

// DynamicConfig enables and bounds capability-attenuated runtime subagent
// definitions via Manager.Define and subagent_define.
type DynamicConfig struct {
	// AllowedTools is an explicit allowlist of tools a dynamic profile may
	// request by name.
	AllowedTools []tool.Tool
	// AllowedToolNames names tools that ToolBuilder may construct for dynamic
	// profiles.
	AllowedToolNames []string
	// MaxProfiles caps the number of dynamically defined profiles (default 16).
	MaxProfiles int
	// MaxBudget caps Budget fields on dynamically defined profiles.
	MaxBudget agent.Budget
	// AllowWorktree permits dynamic profiles to request WorkspaceWorktree.
	AllowWorktree bool
	// AllowNested permits dynamic profiles to request AllowNested.
	AllowNested bool
	// Policy is a ceiling policy always layered onto dynamically defined
	// subagents in addition to any parent policy.
	Policy agent.Policy
}

// Snapshot is a point-in-time view of a managed subagent.
type Snapshot struct {
	SubagentID       string        `json:"subagent_id"`
	ParentSubagentID string        `json:"parent_subagent_id,omitempty"`
	SessionID        string        `json:"session_id,omitempty"`
	ParentSessionID  string        `json:"parent_session_id,omitempty"`
	Profile          string        `json:"profile"`
	Title            string        `json:"title,omitempty"`
	Description      string        `json:"description,omitempty"`
	Status           Status        `json:"status"`
	Promoted         bool          `json:"promoted,omitempty"`
	Turn             int           `json:"turn"`
	QueuedTurns      int           `json:"queued_turns,omitempty"`
	Steps            int           `json:"steps,omitempty"`
	ToolCalls        int           `json:"tool_calls,omitempty"`
	Usage            llm.Usage     `json:"usage"`
	WorkspaceMode    WorkspaceMode `json:"workspace_mode,omitempty"`
	WorkspacePath    string        `json:"workspace_path,omitempty"`
	Branch           string        `json:"branch,omitempty"`
	WorkspaceDirty   bool          `json:"workspace_dirty,omitempty"`
	WorkspaceCommits int           `json:"workspace_commits,omitempty"`
	WorkspaceSummary string        `json:"workspace_summary,omitempty"`
	Output           string        `json:"output,omitempty"`
	Error            string        `json:"error,omitempty"`
	CreatedAt        time.Time     `json:"created_at"`
	UpdatedAt        time.Time     `json:"updated_at"`
	FinishedAt       *time.Time    `json:"finished_at,omitempty"`
}

func cloneProfile(p Profile) Profile {
	out := p
	out.Tools = slices.Clone(p.Tools)
	out.ToolNames = slices.Clone(p.ToolNames)
	out.Reasoning = p.Reasoning.Clone()
	if p.Temperature != nil {
		v := *p.Temperature
		out.Temperature = &v
	}
	if p.MaxTokens != nil {
		v := *p.MaxTokens
		out.MaxTokens = &v
	}
	if p.TopP != nil {
		v := *p.TopP
		out.TopP = &v
	}
	return out
}

func validateProfile(p Profile) (Profile, error) {
	name, err := validateProfileName(p.Name)
	if err != nil {
		return Profile{}, fmt.Errorf("%w: invalid name %q", err, p.Name)
	}
	if !p.Workspace.valid() {
		return Profile{}, fmt.Errorf("%w: invalid workspace mode %q", ErrInvalidProfile, p.Workspace)
	}
	if p.Budget.MaxSteps < 0 || p.Budget.MaxToolCalls < 0 || p.Budget.MaxTotalTokens < 0 || p.Budget.MaxDuration < 0 {
		return Profile{}, fmt.Errorf("%w: budget limits cannot be negative", ErrInvalidProfile)
	}
	if err := validateToolSlice(p.Tools); err != nil {
		return Profile{}, fmt.Errorf("%w: %w", ErrInvalidProfile, err)
	}
	cleanedNames := make([]string, 0, len(p.ToolNames))
	seenNames := make(map[string]struct{}, len(p.ToolNames))
	for _, rawName := range p.ToolNames {
		trimmed := strings.TrimSpace(rawName)
		if trimmed == "" {
			return Profile{}, fmt.Errorf("%w: tool name cannot be blank", ErrInvalidProfile)
		}
		if _, dup := seenNames[trimmed]; dup {
			continue
		}
		seenNames[trimmed] = struct{}{}
		cleanedNames = append(cleanedNames, trimmed)
	}

	out := cloneProfile(p)
	out.Name = name
	out.ToolNames = cleanedNames
	if out.Workspace == "" {
		out.Workspace = WorkspaceInherit
	}
	return out, nil
}

func validateToolSlice(tools []tool.Tool) error {
	seen := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		if tool.IsNilTool(t) {
			return fmt.Errorf("tool cannot be nil")
		}
		name := strings.TrimSpace(t.Spec().Name)
		if name == "" {
			return fmt.Errorf("tool name cannot be empty")
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("duplicate tool name %q", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}
