package subagent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/tool"
)

// SpawnToolInput defines the schema for subagent_spawn.
type SpawnToolInput struct {
	Profile     string        `json:"profile" description:"Name of the registered or dynamically defined subagent profile"`
	Prompt      string        `json:"prompt" description:"Initial task or prompt for the subagent"`
	Title       string        `json:"title,omitempty" description:"Optional short title for the subagent"`
	Description string        `json:"description,omitempty" description:"Optional description of the delegated task"`
	Workspace   WorkspaceMode `json:"workspace,omitempty" description:"Optional workspace mode override: inherit or worktree"`
	Background  bool          `json:"background,omitempty" description:"If true, start immediately in the background and return an active snapshot"`
	WaitSeconds float64       `json:"wait_seconds,omitempty" description:"Optional foreground wait budget in seconds before promoting to background"`
}

// SendToolInput defines the schema for subagent_send.
type SendToolInput struct {
	SubagentID  string  `json:"subagent_id" description:"Subagent ID returned by subagent_spawn"`
	Prompt      string  `json:"prompt" description:"Follow-up message to send to the subagent"`
	Background  bool    `json:"background,omitempty" description:"If true, return immediately while the turn runs or remains queued"`
	WaitSeconds float64 `json:"wait_seconds,omitempty" description:"Optional foreground wait budget in seconds before promoting to background"`
}

// WaitToolInput defines the schema for subagent_wait.
type WaitToolInput struct {
	SubagentIDs    []string `json:"subagent_ids" description:"One or more subagent IDs to wait on"`
	Mode           string   `json:"mode,omitempty" description:"Wait condition: all (default) or any"`
	TimeoutSeconds float64  `json:"timeout_seconds,omitempty" description:"Bounded wait timeout in seconds"`
}

// StatusToolInput defines the schema for subagent_status.
type StatusToolInput struct {
	SubagentID      string `json:"subagent_id,omitempty" description:"Subagent ID to inspect; omit to list subagents"`
	IncludeFinished bool   `json:"include_finished,omitempty" description:"Include completed, failed, and canceled subagents when listing"`
}

// StatusToolOutput is returned by subagent_status.
type StatusToolOutput struct {
	Subagent  *Snapshot  `json:"subagent,omitempty"`
	Subagents []Snapshot `json:"subagents,omitempty"`
	Total     int        `json:"total"`
}

// CancelToolInput defines the schema for subagent_cancel.
type CancelToolInput struct {
	SubagentID string `json:"subagent_id" description:"Subagent ID to cancel (also cancels all descendant subagents)"`
}

// CancelToolOutput is returned by subagent_cancel.
type CancelToolOutput struct {
	Snapshot
	CanceledIDs []string `json:"canceled_ids,omitempty"`
	Note        string   `json:"note,omitempty"`
}

// CleanupToolInput defines the schema for subagent_cleanup.
type CleanupToolInput struct {
	SubagentID string `json:"subagent_id" description:"Subagent ID whose retained workspace should be removed"`
}

// CleanupToolOutput is returned by subagent_cleanup.
type CleanupToolOutput struct {
	Snapshot
	Cleaned bool   `json:"cleaned"`
	Note    string `json:"note,omitempty"`
}

// DefineToolInput defines the schema for subagent_define.
type DefineToolInput struct {
	Name               string        `json:"name" description:"Unique identifier for the new subagent profile"`
	Description        string        `json:"description,omitempty" description:"Short description of this subagent's specialization"`
	Instructions       string        `json:"instructions" description:"System instructions for the subagent"`
	Tools              []string      `json:"tools,omitempty" description:"Tool names requested for this subagent (must be permitted by dynamic allowlist)"`
	Workspace          WorkspaceMode `json:"workspace,omitempty" description:"Workspace mode: inherit (default) or worktree"`
	AllowNested        bool          `json:"allow_nested,omitempty" description:"Whether this subagent can spawn nested subagents"`
	MaxSteps           int           `json:"max_steps,omitempty" description:"Optional maximum model steps per turn"`
	MaxToolCalls       int           `json:"max_tool_calls,omitempty" description:"Optional maximum tool calls per turn"`
	MaxTotalTokens     int           `json:"max_total_tokens,omitempty" description:"Optional maximum total tokens per turn"`
	MaxDurationSeconds float64       `json:"max_duration_seconds,omitempty" description:"Optional maximum turn duration in seconds"`
}

// DefineToolOutput is returned by subagent_define.
type DefineToolOutput struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	ToolNames   []string      `json:"tool_names,omitempty"`
	Workspace   WorkspaceMode `json:"workspace"`
	AllowNested bool          `json:"allow_nested,omitempty"`
	MaxSteps    int           `json:"max_steps,omitempty"`
	Defined     bool          `json:"defined"`
}

// Tools bundles the managed subagent lifecycle tools sharing one Manager.
type Tools struct {
	manager *Manager
	tools   []tool.Tool
}

// NewTools builds the subagent lifecycle tools around m.
func NewTools(m *Manager) (*Tools, error) {
	if m == nil {
		return nil, ErrManagerRequired
	}
	all, err := buildTools(m)
	if err != nil {
		return nil, err
	}
	return &Tools{
		manager: m,
		tools:   all,
	}, nil
}

// All returns the tool set in a stable order.
func (t *Tools) All() []tool.Tool {
	if t == nil {
		return nil
	}
	return append([]tool.Tool(nil), t.tools...)
}

// Manager returns the underlying Manager shared by the tools.
func (t *Tools) Manager() *Manager {
	if t == nil {
		return nil
	}
	return t.manager
}

// Close cancels all active subagents and waits for worker goroutines to exit.
func (t *Tools) Close(ctx context.Context) error {
	if t == nil || t.manager == nil {
		return nil
	}
	return t.manager.Close(ctx)
}

func buildTools(m *Manager) ([]tool.Tool, error) {
	spawn, err := newSpawnTool(m)
	if err != nil {
		return nil, err
	}
	send, err := newSendTool(m)
	if err != nil {
		return nil, err
	}
	wait, err := newWaitTool(m)
	if err != nil {
		return nil, err
	}
	status, err := newStatusTool(m)
	if err != nil {
		return nil, err
	}
	cancel, err := newCancelTool(m)
	if err != nil {
		return nil, err
	}
	cleanup, err := newCleanupTool(m)
	if err != nil {
		return nil, err
	}
	all := []tool.Tool{spawn, send, wait, status, cancel, cleanup}
	if m.cfg.Dynamic != nil {
		define, err := newDefineTool(m)
		if err != nil {
			return nil, err
		}
		all = append(all, define)
	}
	return all, nil
}

func newSpawnTool(m *Manager) (tool.Tool, error) {
	t, err := tool.New(tool.Config[SpawnToolInput, Snapshot]{
		ID:          "subagent_spawn",
		Description: "Spawn a managed subagent using a registered or dynamically defined profile. Set background=true to return immediately, or wait_seconds to promote to background if it exceeds the wait window.",
		Execute: func(ctx context.Context, in SpawnToolInput) (Snapshot, error) {
			wait, err := secondsToDuration(in.WaitSeconds)
			if err != nil {
				return Snapshot{}, fmt.Errorf("subagent_spawn: %w", err)
			}
			return m.Spawn(ctx, SpawnInput{
				Profile:     in.Profile,
				Prompt:      in.Prompt,
				Title:       in.Title,
				Description: in.Description,
				Workspace:   in.Workspace,
				Background:  in.Background,
				Wait:        wait,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	return agent.WithoutDefaultToolTimeout(t), nil
}

func newSendTool(m *Manager) (tool.Tool, error) {
	t, err := tool.New(tool.Config[SendToolInput, Snapshot]{
		ID:          "subagent_send",
		Description: "Send a follow-up prompt to an existing subagent, preserving its conversation history. Queues if currently running or starts a new turn if idle.",
		Execute: func(ctx context.Context, in SendToolInput) (Snapshot, error) {
			wait, err := secondsToDuration(in.WaitSeconds)
			if err != nil {
				return Snapshot{}, fmt.Errorf("subagent_send: %w", err)
			}
			return m.Send(ctx, SendInput{
				SubagentID: in.SubagentID,
				Prompt:     in.Prompt,
				Background: in.Background,
				Wait:       wait,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	return agent.WithoutDefaultToolTimeout(t), nil
}

func newWaitTool(m *Manager) (tool.Tool, error) {
	t, err := tool.New(tool.Config[WaitToolInput, WaitResult]{
		ID:          "subagent_wait",
		Description: "Wait up to timeout_seconds for one or more subagents to finish (mode 'all' or 'any'). Returns a bounded snapshot without failing on timeout.",
		Annotations: tool.Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Execute: func(ctx context.Context, in WaitToolInput) (WaitResult, error) {
			timeout, err := secondsToDuration(in.TimeoutSeconds)
			if err != nil {
				return WaitResult{}, fmt.Errorf("subagent_wait: %w", err)
			}
			return m.Wait(ctx, WaitInput{
				SubagentIDs: in.SubagentIDs,
				Mode:        in.Mode,
				Timeout:     timeout,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	return agent.WithoutDefaultToolTimeout(t), nil
}

func newStatusTool(m *Manager) (tool.Tool, error) {
	return tool.New(tool.Config[StatusToolInput, StatusToolOutput]{
		ID:          "subagent_status",
		Description: "Inspect one subagent by subagent_id, or list tracked subagents when omitted.",
		Annotations: tool.Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Execute: func(_ context.Context, in StatusToolInput) (StatusToolOutput, error) {
			id := strings.TrimSpace(in.SubagentID)
			if id != "" {
				snap, err := m.Status(id)
				if err != nil {
					return StatusToolOutput{}, err
				}
				return StatusToolOutput{Subagent: &snap, Total: 1}, nil
			}
			all := m.List()
			filtered := make([]Snapshot, 0, len(all))
			for i := range all {
				if !in.IncludeFinished && all[i].Status != StatusRunning {
					continue
				}
				filtered = append(filtered, all[i])
			}
			return StatusToolOutput{Subagents: filtered, Total: len(filtered)}, nil
		},
	})
}

func newCancelTool(m *Manager) (tool.Tool, error) {
	return tool.New(tool.Config[CancelToolInput, CancelToolOutput]{
		ID:          "subagent_cancel",
		Description: "Cancel a running subagent and recursively cancel all descendant subagents.",
		Annotations: tool.Annotations{
			Destructive: true,
			Idempotent:  true,
		},
		ExecutionMode: tool.ExecutionSequential,
		Execute: func(_ context.Context, in CancelToolInput) (CancelToolOutput, error) {
			snap, canceledIDs, err := m.cancelTree(in.SubagentID)
			if err != nil {
				return CancelToolOutput{}, err
			}
			note := "Subagent canceled."
			if len(canceledIDs) == 0 && snap.Status != StatusRunning {
				note = "Subagent had already finished."
			}
			return CancelToolOutput{
				Snapshot:    snap,
				CanceledIDs: canceledIDs,
				Note:        note,
			}, nil
		},
	})
}

func newCleanupTool(m *Manager) (tool.Tool, error) {
	return tool.New(tool.Config[CleanupToolInput, CleanupToolOutput]{
		ID:          "subagent_cleanup",
		Description: "Remove a retained isolated workspace and temporary branch for a finished subagent.",
		Annotations: tool.Annotations{
			Destructive: true,
		},
		ExecutionMode: tool.ExecutionSequential,
		Execute: func(ctx context.Context, in CleanupToolInput) (CleanupToolOutput, error) {
			snap, err := m.CleanupWorkspace(ctx, in.SubagentID)
			if err != nil {
				return CleanupToolOutput{}, err
			}
			return CleanupToolOutput{
				Snapshot: snap,
				Cleaned:  true,
				Note:     "Workspace cleaned up.",
			}, nil
		},
	})
}

func newDefineTool(m *Manager) (tool.Tool, error) {
	return tool.New(tool.Config[DefineToolInput, DefineToolOutput]{
		ID:          "subagent_define",
		Description: "Define a new capability-attenuated subagent profile at runtime within the manager's allowed tools, workspace, and budget ceilings.",
		Execute: func(ctx context.Context, in DefineToolInput) (DefineToolOutput, error) {
			maxDuration, err := secondsToDuration(in.MaxDurationSeconds)
			if err != nil {
				return DefineToolOutput{}, fmt.Errorf("subagent_define: %w", err)
			}
			p, err := m.Define(ctx, DefineInput{
				Name:         in.Name,
				Description:  in.Description,
				Instructions: in.Instructions,
				ToolNames:    in.Tools,
				Workspace:    in.Workspace,
				AllowNested:  in.AllowNested,
				Budget: agent.Budget{
					MaxSteps:       in.MaxSteps,
					MaxToolCalls:   in.MaxToolCalls,
					MaxTotalTokens: in.MaxTotalTokens,
					MaxDuration:    maxDuration,
				},
			})
			if err != nil {
				return DefineToolOutput{}, err
			}
			return DefineToolOutput{
				Name:        p.Name,
				Description: p.Description,
				ToolNames:   p.ToolNames,
				Workspace:   p.Workspace,
				AllowNested: p.AllowNested,
				MaxSteps:    p.Budget.MaxSteps,
				Defined:     true,
			}, nil
		},
	})
}

func secondsToDuration(sec float64) (time.Duration, error) {
	if sec < 0 {
		return 0, fmt.Errorf("%w: duration seconds cannot be negative", ErrInvalidInput)
	}
	if sec == 0 {
		return 0, nil
	}
	return time.Duration(sec * float64(time.Second)), nil
}
