package subagent

import "context"

// WorkspaceRequest describes a workspace provisioning request for a subagent.
type WorkspaceRequest struct {
	SubagentID string
	Profile    string
	Mode       WorkspaceMode
}

// WorkspaceHandle identifies a provisioned workspace for a subagent.
type WorkspaceHandle struct {
	Mode         WorkspaceMode `json:"mode"`
	Path         string        `json:"path,omitempty"`
	ResolvedPath string        `json:"resolved_path,omitempty"`
	WorktreeRoot string        `json:"worktree_root,omitempty"`
	Branch       string        `json:"branch,omitempty"`
	BaseCommit   string        `json:"base_commit,omitempty"`
	Isolated     bool          `json:"isolated"`
	Retained     bool          `json:"retained,omitempty"`
}

// WorkspaceSummary reports the inspection result of a subagent workspace.
type WorkspaceSummary struct {
	Path         string   `json:"path,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	BaseCommit   string   `json:"base_commit,omitempty"`
	Dirty        bool     `json:"dirty,omitempty"`
	CommitsAhead int      `json:"commits_ahead,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	Summary      string   `json:"summary,omitempty"`
}

// WorkspaceProvider provisions, inspects, and cleans up subagent workspaces.
type WorkspaceProvider interface {
	Prepare(ctx context.Context, req WorkspaceRequest) (WorkspaceHandle, error)
	Inspect(ctx context.Context, handle WorkspaceHandle) (WorkspaceSummary, error)
	Cleanup(ctx context.Context, handle WorkspaceHandle) error
}
