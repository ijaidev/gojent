package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/harness"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/exec"
	"github.com/ijaidev/gojent/tools/fs"
	"github.com/ijaidev/gojent/tools/subagent"
)

const (
	subagentProfileExplorer = "explorer"
	subagentProfileWorker   = "worker"
	maxDynamicProfiles      = 16
)

var explorerToolNames = []string{
	"read_file",
	"list_files",
	"glob_files",
	"grep_files",
	"load_skill",
}

var workerToolNames = []string{
	"read_file",
	"write_file",
	"edit_file",
	"list_files",
	"glob_files",
	"grep_files",
	"load_skill",
	"execute_command",
	"process_status",
	"read_process_output",
	"wait_process",
	"kill_process",
}

// ChildToolApprovalRequest describes a tool call inside a child subagent run
// that must be checked by a transport approval policy.
type ChildToolApprovalRequest struct {
	SessionID       string   `json:"session_id"`
	ParentSessionID string   `json:"parent_session_id"`
	SubagentID      string   `json:"subagent_id"`
	Cwd             string   `json:"cwd"`
	AdditionalDirs  []string `json:"additional_dirs,omitempty"`
	ToolCallID      string   `json:"tool_call_id"`
	Name            string   `json:"name"`
	Arguments       string   `json:"arguments"`
}

// ChildToolApprovalFunc gates tool calls inside child subagent runs.
type ChildToolApprovalFunc func(ctx context.Context, req ChildToolApprovalRequest) (ToolApprovalDecision, error)

// ChildProcessEvent is a live managed-process event from a child subagent's
// execute_command tool, tagged with the child subagent and session IDs.
type ChildProcessEvent struct {
	SubagentID string
	SessionID  string
	ProcessEvent
}

// ChildProcessObserver receives live lifecycle and output events for processes
// started inside child subagents. It is called synchronously on the process
// output path and must return promptly.
type ChildProcessObserver func(ChildProcessEvent)

// SessionSubagentConfig configures a session-scoped subagent host.
type SessionSubagentConfig struct {
	ParentThreadID  string
	Cwd             string
	AdditionalDirs  []string
	Observer        subagent.Observer
	ProcessObserver ChildProcessObserver
	Approval        ChildToolApprovalFunc
}

// SessionSubagents owns the session-scoped subagent manager, lifecycle tools,
// and per-worktree exec tool sets for one parent session or thread.
type SessionSubagents struct {
	manager *subagent.Manager
	tools   *subagent.Tools

	mu             sync.Mutex
	closed         bool
	execTools      []*exec.Tools
	contextWindows map[string]int
	childTrackers  map[string]*harness.ScopedInstructionsTracker

	closeStartOnce sync.Once
	closeDone      chan struct{}
	closeErr       error
}

// NewSessionSubagents constructs a session-scoped subagent host using built-in
// code-defined profiles and capability-attenuated dynamic definitions.
func (s *Service) NewSessionSubagents(cfg SessionSubagentConfig) (*SessionSubagents, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	parentCwd, err := s.resolveCwd(cfg.Cwd)
	if err != nil {
		return nil, err
	}
	additionalDirs, err := s.resolveAdditionalDirs(cfg.AdditionalDirs, parentCwd)
	if err != nil {
		return nil, err
	}
	parentThreadID := strings.TrimSpace(cfg.ParentThreadID)

	worktreeProvider, err := subagent.NewGitWorktreeProvider(subagent.GitWorktreeConfig{
		RepoDir: parentCwd,
	})
	if err != nil {
		return nil, fmt.Errorf("app: create worktree provider: %w", err)
	}
	scopedWorkspace := &scopedWorkspaceProvider{
		base:  worktreeProvider,
		store: s.store,
	}

	host := &SessionSubagents{
		contextWindows: make(map[string]int),
		childTrackers:  make(map[string]*harness.ScopedInstructionsTracker),
	}

	profiles := []subagent.Profile{
		{
			Name:         subagentProfileExplorer,
			Description:  "Read-only codebase researcher for inspecting files, searching symbols, and gathering context.",
			Instructions: "You are a read-only explorer subagent. Inspect the codebase using read_file, list_files, glob_files, and grep_files, and report accurate findings concisely.",
			ToolNames:    slices.Clone(explorerToolNames),
			Workspace:    subagent.WorkspaceInherit,
			AllowNested:  false,
		},
		{
			Name:         subagentProfileWorker,
			Description:  "General coding subagent capable of reading, editing, running commands, and delegating subtasks.",
			Instructions: "You are a coding worker subagent. Implement the assigned task carefully using the available tools, verify your changes when practical, and report exact results concisely.",
			ToolNames:    slices.Clone(workerToolNames),
			Workspace:    subagent.WorkspaceInherit,
			AllowNested:  true,
		},
	}

	manager, err := subagent.NewManager(subagent.ManagerConfig{
		Profiles: profiles,
		Store:    &threadSessionStore{store: s.store},
		SessionFactory: func(ctx context.Context, req subagent.SessionCreateRequest) (session.Session, error) {
			return s.createSubagentSession(ctx, parentThreadID, req)
		},
		SessionCleanup: func(ctx context.Context, sess session.Session) error {
			err := s.store.DeleteThread(ctx, sess.ID)
			if errors.Is(err, ErrThreadNotFound) {
				return nil
			}
			return err
		},
		Workspace: scopedWorkspace,
		ToolBuilder: func(ctx context.Context, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
			return host.buildTools(ctx, s.store, parentThreadID, parentCwd, additionalDirs, s.userHome, cfg.ProcessObserver, req)
		},
		RunHooks: func(ctx context.Context, meta subagent.RunMeta) subagent.RunHooksResult {
			return s.subagentRunHooks(ctx, host, parentThreadID, cfg.Approval, meta)
		},
		Observer: cfg.Observer,
		Dynamic: &subagent.DynamicConfig{
			AllowedToolNames: slices.Clone(workerToolNames),
			AllowWorktree:    true,
			AllowNested:      true,
			MaxProfiles:      maxDynamicProfiles,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("app: create subagent manager: %w", err)
	}

	tools, err := subagent.NewTools(manager)
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = manager.Close(closeCtx)
		cancel()
		return nil, fmt.Errorf("app: create subagent tools: %w", err)
	}

	host.manager = manager
	host.tools = tools
	return host, nil
}

// Tools returns the subagent lifecycle tools bound to this session host.
func (h *SessionSubagents) Tools() []tool.Tool {
	if h == nil || h.tools == nil {
		return nil
	}
	return h.tools.All()
}

// Manager returns the underlying subagent Manager.
func (h *SessionSubagents) Manager() *subagent.Manager {
	if h == nil {
		return nil
	}
	return h.manager
}

// EffectiveWorkspace resolves the effective workspace mode for profileName
// with an optional requested override.
func (h *SessionSubagents) EffectiveWorkspace(profileName string, requested subagent.WorkspaceMode) (subagent.WorkspaceMode, bool) {
	if h == nil || h.manager == nil {
		return "", false
	}
	return h.manager.EffectiveWorkspace(profileName, requested)
}

// SendRequiresWorktreePrepare reports whether sending to subagentID may
// provision or mutate an isolated git worktree.
func (h *SessionSubagents) SendRequiresWorktreePrepare(subagentID string) bool {
	if h == nil || h.manager == nil {
		return false
	}
	return h.manager.SendRequiresWorktreePrepare(subagentID)
}

// ContextWindow returns the last observed model context window for a child
// session ID, or zero if unknown.
func (h *SessionSubagents) ContextWindow(sessionID string) int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.contextWindows[sessionID]
}

// CancelProcess accepts cancellation of one running process started by any
// child subagent owned by this host.
func (h *SessionSubagents) CancelProcess(processID string) error {
	if h == nil {
		return ErrProcessNotRunning
	}
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return ErrProcessNotRunning
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrClosed
	}
	sets := slices.Clone(h.execTools)
	h.mu.Unlock()

	for _, set := range sets {
		if set == nil {
			continue
		}
		if err := cancelManagedProcess(set.Manager(), processID); err == nil {
			return nil
		}
	}
	return ErrProcessNotRunning
}

// Close cancels all active subagents, waits for worker goroutines to exit, and
// closes all per-child exec managers.
func (h *SessionSubagents) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.closeStartOnce.Do(func() {
		h.mu.Lock()
		if h.closeDone == nil {
			h.closeDone = make(chan struct{})
		}
		h.closed = true
		execSets := h.execTools
		h.execTools = nil
		done := h.closeDone
		h.mu.Unlock()

		go func() {
			var (
				wg       sync.WaitGroup
				toolsErr error
				execErr  error
			)

			wg.Add(1)
			go func() {
				defer wg.Done()
				if h.tools != nil {
					toolsErr = h.tools.Close(context.Background())
				} else if h.manager != nil {
					toolsErr = h.manager.Close(context.Background())
				}
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, set := range execSets {
					if set != nil {
						execErr = errors.Join(execErr, set.Close(context.Background()))
					}
				}
			}()

			wg.Wait()
			h.closeErr = errors.Join(toolsErr, execErr)
			close(done)
		}()
	})

	h.mu.Lock()
	done := h.closeDone
	h.mu.Unlock()

	select {
	case <-done:
		return h.closeErr
	default:
	}

	select {
	case <-done:
		return h.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *SessionSubagents) isCloseDone() bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	done := h.closeDone
	h.mu.Unlock()
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (h *SessionSubagents) setContextWindow(sessionID string, window int) {
	if h == nil || sessionID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if window <= 0 {
		delete(h.contextWindows, sessionID)
		return
	}
	if h.contextWindows == nil {
		h.contextWindows = make(map[string]int)
	}
	h.contextWindows[sessionID] = window
}

func (h *SessionSubagents) buildTools(ctx context.Context, store Store, rootThreadID, parentCwd string, parentAdditionalDirs []string, userHome string, processObserver ChildProcessObserver, req subagent.ToolBuildRequest) ([]tool.Tool, error) {
	if len(req.RequestedTools) == 0 {
		return nil, nil
	}

	cwd := strings.TrimSpace(req.Workspace.ResolvedPath)
	if cwd == "" {
		cwd = strings.TrimSpace(req.Workspace.Path)
	}
	if cwd == "" {
		cwd = parentCwd
	}

	var additionalDirs []string
	if !req.Workspace.Isolated {
		parentID := strings.TrimSpace(req.ParentSessionID)
		if parentID != "" && parentID != rootThreadID {
			parentThread, err := store.GetThread(ctx, parentID)
			if err != nil {
				return nil, fmt.Errorf("app: resolve parent thread %q: %w", parentID, err)
			}
			additionalDirs = slices.Clone(parentThread.AdditionalDirs)
		} else {
			additionalDirs = slices.Clone(parentAdditionalDirs)
		}
	}

	tools, execTools, err := newToolsForNames(cwd, additionalDirs, userHome, req.RequestedTools, req.SubagentID, processObserver)
	if err != nil {
		return nil, err
	}
	if execTools != nil {
		h.mu.Lock()
		closed := h.closed
		if !closed {
			h.execTools = append(h.execTools, execTools)
		}
		h.mu.Unlock()
		if closed {
			_ = execTools.Close(context.Background())
			return nil, ErrClosed
		}
	}
	return tools, nil
}

func newToolsForNames(workspace string, additionalDirs []string, userHome string, requested []string, subagentID string, processObserver ChildProcessObserver) ([]tool.Tool, *exec.Tools, error) {
	fsConfig := fs.Config{BaseDir: workspace, AdditionalDirs: additionalDirs}

	var (
		execTools *exec.Tools
		needExec  bool
	)
	for _, name := range requested {
		switch name {
		case "execute_command", "process_status", "read_process_output", "wait_process", "kill_process":
			needExec = true
		}
	}

	execByName := make(map[string]tool.Tool)
	if needExec {
		var hub *processHub
		var mgrObserver exec.ProcessObserver
		if processObserver != nil {
			hub = newProcessHub()
			mgrObserver = hub.observe
		}
		manager, err := exec.NewManager(exec.ManagerConfig{
			BaseDir:        workspace,
			AdditionalDirs: additionalDirs,
			Observer:       mgrObserver,
		})
		if err != nil {
			return nil, nil, err
		}
		created, err := exec.NewTools(manager)
		if err != nil {
			_ = manager.Close(context.Background())
			return nil, nil, err
		}
		execTools = created
		for _, candidate := range created.All() {
			if hub != nil && candidate.Spec().Name == "execute_command" {
				candidate = &childObservedTool{
					inner:      candidate,
					hub:        hub,
					subagentID: subagentID,
					observer:   processObserver,
				}
			}
			execByName[candidate.Spec().Name] = candidate
		}
	}

	closeExecOnErr := func() {
		if execTools != nil {
			_ = execTools.Close(context.Background())
		}
	}

	built := make([]tool.Tool, 0, len(requested))
	for _, name := range requested {
		var (
			builtTool tool.Tool
			err       error
		)
		switch name {
		case "read_file":
			builtTool, err = fs.NewReadFileTool(fsConfig)
		case "write_file":
			builtTool, err = fs.NewWriteFileTool(fsConfig)
		case "edit_file":
			builtTool, err = fs.NewEditFileTool(fsConfig)
		case "list_files":
			builtTool, err = fs.NewListFilesTool(fsConfig)
		case "glob_files":
			builtTool, err = fs.NewGlobFilesTool(fsConfig)
		case "grep_files":
			builtTool, err = fs.NewGrepFilesTool(fsConfig)
		case "load_skill":
			catalog := harness.DiscoverSkills(harness.SkillsConfig{
				Cwd:            workspace,
				AdditionalDirs: additionalDirs,
				UserHome:       userHome,
			})
			builtTool, err = harness.NewLoadSkillTool(catalog)
		case "execute_command", "process_status", "read_process_output", "wait_process", "kill_process":
			var ok bool
			builtTool, ok = execByName[name]
			if !ok {
				err = fmt.Errorf("app: unknown exec tool %q", name)
			}
		default:
			err = fmt.Errorf("app: disallowed subagent tool %q", name)
		}
		if err != nil {
			closeExecOnErr()
			return nil, nil, err
		}
		built = append(built, builtTool)
	}
	return built, execTools, nil
}

// childObservedTool wraps a child subagent's execute_command tool so every
// process it starts is tagged with the child subagent ID, session ID, and
// tool call ID before forwarding to the session's ChildProcessObserver.
type childObservedTool struct {
	inner      tool.Tool
	hub        *processHub
	subagentID string
	observer   ChildProcessObserver
}

func (t *childObservedTool) Spec() tool.Spec {
	return t.inner.Spec()
}

func (t *childObservedTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	sessionID := ""
	if activeSess, ok := session.FromContext(ctx); ok {
		sessionID = activeSess.ID
	}
	wrapped := &observedTool{
		inner: t.inner,
		hub:   t.hub,
		observer: func(ev ProcessEvent) {
			t.observer(ChildProcessEvent{
				SubagentID:   t.subagentID,
				SessionID:    sessionID,
				ProcessEvent: ev,
			})
		},
	}
	return wrapped.Execute(ctx, call)
}

func (s *Service) createSubagentSession(ctx context.Context, fallbackParentID string, req subagent.SessionCreateRequest) (session.Session, error) {
	parentID := strings.TrimSpace(req.ParentSessionID)
	if parentID == "" {
		parentID = fallbackParentID
	}
	if parentID == "" {
		return session.Session{}, fmt.Errorf("%w: parent thread ID is required for subagent session", ErrInvalidInput)
	}

	parentThread, err := s.store.GetThread(ctx, parentID)
	if err != nil {
		return session.Session{}, err
	}
	s.normalizeThread(parentThread)

	cwd := strings.TrimSpace(req.Workspace.ResolvedPath)
	if cwd == "" {
		cwd = strings.TrimSpace(req.Workspace.Path)
	}
	if cwd == "" {
		cwd = parentThread.Cwd
	}

	var additionalDirs []string
	if !req.Workspace.Isolated {
		additionalDirs = slices.Clone(parentThread.AdditionalDirs)
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = strings.TrimSpace(req.Profile)
	}

	childThread, err := s.CreateThread(ctx, CreateThreadInput{
		Title:               title,
		Provider:            parentThread.Provider,
		Model:               parentThread.Model,
		Cwd:                 cwd,
		AdditionalDirs:      additionalDirs,
		ReasoningLevel:      parentThread.ReasoningLevel,
		CollaborationMode:   parentThread.CollaborationMode,
		ParentThreadID:      parentThread.ID,
		SubagentProfile:     req.Profile,
		SubagentDescription: req.Description,
		SubagentBranch:      req.Workspace.Branch,
	})
	if err != nil {
		return session.Session{}, err
	}
	return session.Session{ID: childThread.ID}, nil
}

func (s *Service) subagentRunHooks(
	ctx context.Context,
	host *SessionSubagents,
	fallbackParentID string,
	approval ChildToolApprovalFunc,
	meta subagent.RunMeta,
) subagent.RunHooksResult {
	childThread, err := s.store.GetThread(ctx, meta.Session.ID)
	if err != nil {
		return subagent.RunHooksResult{
			Policy: agent.Hooks{
				OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
					return agent.Deny, nil
				},
			},
		}
	}
	s.normalizeThread(childThread)

	planMode := childThread.CollaborationMode == CollaborationPlan
	parentID := strings.TrimSpace(meta.ParentSessionID)
	if parentID == "" {
		parentID = fallbackParentID
	}
	if !planMode && parentID != "" {
		if parentThread, parentErr := s.store.GetThread(ctx, parentID); parentErr == nil && parentThread != nil {
			s.normalizeThread(parentThread)
			planMode = parentThread.CollaborationMode == CollaborationPlan
		}
	}

	model, modelErr := s.models.NewModel(ctx, childThread.Provider, childThread.Model)
	if modelErr == nil && model != nil {
		host.setContextWindow(meta.Session.ID, model.Info().Limits.ContextWindow)
		effectiveReasoning := childThread.ReasoningLevel
		if effectiveReasoning != "" && !s.validReasoningLevelForModel(childThread.Provider, childThread.Model, effectiveReasoning) {
			effectiveReasoning = ""
		}
		if reasoning := s.reasoningConfigForModel(childThread.Provider, childThread.Model, model, effectiveReasoning); reasoning != nil {
			model = wrapDefaultReasoning(model, reasoning)
		}
		if promptCache := promptCacheForModel(model, meta.Session.ID); promptCache != nil {
			model = wrapDefaultPromptCache(model, promptCache)
		}
	}

	cwd := strings.TrimSpace(meta.Workspace.ResolvedPath)
	if cwd == "" {
		cwd = childThread.Cwd
	}
	var childDirs []string
	if !meta.Workspace.Isolated {
		childDirs = slices.Clone(childThread.AdditionalDirs)
	}

	instructions := strings.TrimSpace(meta.Profile.Instructions)
	if cwd != "" {
		if instructions != "" {
			instructions += "\n\n"
		}
		instructions += "Working directory: " + cwd
		if meta.Workspace.Branch != "" {
			instructions += "\nGit branch: " + meta.Workspace.Branch
		}
	}

	subBundle := harness.LoadStartupInstructions(harness.InstructionsConfig{
		Cwd:            cwd,
		AdditionalDirs: childDirs,
		UserHome:       s.userHome,
		MaxBytes:       s.projectDocMaxBytes,
	})
	subSkills := harness.DiscoverSkills(harness.SkillsConfig{
		Cwd:            cwd,
		AdditionalDirs: childDirs,
		UserHome:       s.userHome,
	})
	extraInstructions := make([]string, 0, 2)
	if agentsText := subBundle.Format(); agentsText != "" {
		extraInstructions = append(extraInstructions, agentsText)
	}
	if skillsText := subSkills.FormatPromptIndex(); skillsText != "" {
		extraInstructions = append(extraInstructions, skillsText)
	}
	instructions = appendInstructions(instructions, extraInstructions)

	host.mu.Lock()
	childTracker := host.childTrackers[meta.Session.ID]
	if childTracker == nil {
		childTracker = subBundle.NewScopedTracker()
		host.childTrackers[meta.Session.ID] = childTracker
	}
	host.mu.Unlock()

	return subagent.RunHooksResult{
		Model:        model,
		Instructions: instructions,
		Policy: agent.Hooks{
			OnAfterTool: func(toolCtx context.Context, res *agent.ToolResult) {
				if activeSess, ok := session.FromContext(toolCtx); ok && activeSess.ID != "" && activeSess.ID != meta.Session.ID {
					return
				}
				attachScopedInstructions(childTracker, res)
			},
			OnBeforeTool: func(toolCtx context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				args := string(req.Call.Arguments)
				if args == "" {
					args = "{}"
				}
				// Grandchild runs inherit this policy via agent ancestry; let the
				// grandchild's own RunHooks policy handle its tool gating with
				// its own session ID while still enforcing plan mode here.
				if activeSess, ok := session.FromContext(toolCtx); ok && activeSess.ID != "" && activeSess.ID != meta.Session.ID {
					if planMode && isMutatingTool(host, req.Call.Name, args) {
						return agent.Deny, nil
					}
					return agent.Allow, nil
				}

				if planMode && isMutatingTool(host, req.Call.Name, args) {
					return agent.Deny, nil
				}
				if approval != nil {
					decision, approveErr := approval(toolCtx, ChildToolApprovalRequest{
						SessionID:       meta.Session.ID,
						ParentSessionID: parentID,
						SubagentID:      meta.SubagentID,
						Cwd:             cwd,
						AdditionalDirs:  slices.Clone(childDirs),
						ToolCallID:      req.Call.ID,
						Name:            req.Call.Name,
						Arguments:       args,
					})
					if approveErr != nil {
						return agent.Deny, fmt.Errorf("tool approval: %w", approveErr)
					}
					if !decision.Allow {
						return agent.Deny, nil
					}
					return agent.Allow, nil
				}
				if isMutatingTool(host, req.Call.Name, args) || req.Call.Name == "subagent_cancel" {
					return agent.Deny, nil
				}
				return agent.Allow, nil
			},
		},
	}
}

// SubagentToolMutates reports whether a subagent lifecycle tool call may
// provision or mutate an isolated git worktree. It fails closed when JSON
// arguments are invalid or a spawn profile's effective workspace cannot be
// resolved.
func SubagentToolMutates(subagents *SessionSubagents, name, rawArguments string) bool {
	switch name {
	case "subagent_spawn":
		return subagentSpawnRequiresWorktree(subagents, rawArguments)
	case "subagent_send":
		return subagentSendRequiresWorktree(subagents, rawArguments)
	default:
		return false
	}
}

func isMutatingTool(subagents *SessionSubagents, name, rawArguments string) bool {
	if name == "subagent_spawn" || name == "subagent_send" {
		return SubagentToolMutates(subagents, name, rawArguments)
	}
	switch name {
	case "write_file", "edit_file", "execute_command", "kill_process", "subagent_cleanup":
		return true
	default:
		return false
	}
}

func subagentSpawnRequiresWorktree(subagents *SessionSubagents, rawArguments string) bool {
	if strings.TrimSpace(rawArguments) == "" {
		return true
	}
	var input subagent.SpawnToolInput
	if err := json.Unmarshal([]byte(rawArguments), &input); err != nil {
		return true
	}
	switch input.Workspace {
	case "", subagent.WorkspaceInherit, subagent.WorkspaceWorktree:
	default:
		return true
	}
	if subagents == nil {
		return input.Workspace != subagent.WorkspaceInherit
	}
	effective, ok := subagents.EffectiveWorkspace(input.Profile, input.Workspace)
	if !ok {
		return true
	}
	return effective == subagent.WorkspaceWorktree
}

func subagentSendRequiresWorktree(subagents *SessionSubagents, rawArguments string) bool {
	if subagents == nil {
		return false
	}
	if strings.TrimSpace(rawArguments) == "" {
		return true
	}
	var input subagent.SendToolInput
	if err := json.Unmarshal([]byte(rawArguments), &input); err != nil {
		return true
	}
	return subagents.SendRequiresWorktreePrepare(input.SubagentID)
}

func wrapDefaultReasoning(model llm.Model, reasoning *llm.ReasoningConfig) llm.Model {
	if model == nil || reasoning == nil {
		return model
	}
	cloned := reasoning.Clone()
	return wrapDefaultRequest(
		model,
		func(req *llm.Request) bool { return req == nil || req.Reasoning == nil },
		func(req *llm.Request) { req.Reasoning = cloned.Clone() },
	)
}

func wrapDefaultPromptCache(model llm.Model, cache *llm.PromptCacheConfig) llm.Model {
	if model == nil || cache == nil {
		return model
	}
	cloned := cache.Clone()
	return wrapDefaultRequest(
		model,
		func(req *llm.Request) bool { return req == nil || req.PromptCache == nil },
		func(req *llm.Request) { req.PromptCache = cloned.Clone() },
	)
}

func wrapDefaultRequest(model llm.Model, needsDefault func(*llm.Request) bool, setDefault func(*llm.Request)) llm.Model {
	base := defaultRequestModel{
		inner:        model,
		needsDefault: needsDefault,
		setDefault:   setDefault,
	}
	if streamer, ok := model.(llm.Streamer); ok {
		return &defaultRequestStreamer{
			defaultRequestModel: base,
			streamer:            streamer,
		}
	}
	return &base
}

type defaultRequestModel struct {
	inner        llm.Model
	needsDefault func(*llm.Request) bool
	setDefault   func(*llm.Request)
}

func (m *defaultRequestModel) ModelID() string { return m.inner.ModelID() }
func (m *defaultRequestModel) Info() llm.Info  { return m.inner.Info() }

func (m *defaultRequestModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return m.inner.Generate(ctx, m.apply(req))
}

func (m *defaultRequestModel) apply(req *llm.Request) *llm.Request {
	if !m.needsDefault(req) {
		return req
	}
	var cloned *llm.Request
	if req == nil {
		cloned = &llm.Request{}
	} else {
		cloned = req.Clone()
	}
	m.setDefault(cloned)
	return cloned
}

type defaultRequestStreamer struct {
	defaultRequestModel
	streamer llm.Streamer
}

func (m *defaultRequestStreamer) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	return m.streamer.Stream(ctx, m.apply(req))
}

func hasToolNamed(tools []tool.Tool, name string) bool {
	for _, candidate := range tools {
		if !tool.IsNilTool(candidate) && candidate.Spec().Name == name {
			return true
		}
	}
	return false
}

func (s *Service) hasActiveDrainingSubagents(threadID string) bool {
	s.subagentsMu.Lock()
	defer s.subagentsMu.Unlock()
	return s.hasActiveDrainingSubagentsLocked(threadID)
}

func (s *Service) hasActiveDrainingSubagentsLocked(threadID string) bool {
	draining := s.drainingSubagents[threadID]
	if len(draining) == 0 {
		return false
	}
	kept := draining[:0]
	for _, host := range draining {
		if !host.isCloseDone() {
			kept = append(kept, host)
		}
	}
	if len(kept) > 0 {
		s.drainingSubagents[threadID] = kept
		return true
	}
	delete(s.drainingSubagents, threadID)
	return false
}

func (s *Service) subagentsForThread(thread *Thread) (*SessionSubagents, error) {
	s.mu.RLock()
	closed := s.closed
	busy := s.deleting[thread.ID] || s.updating[thread.ID]
	s.mu.RUnlock()
	if closed {
		return nil, ErrClosed
	}
	if busy {
		return nil, ErrThreadBusy
	}

	s.subagentsMu.Lock()
	if s.hasActiveDrainingSubagentsLocked(thread.ID) {
		s.subagentsMu.Unlock()
		return nil, ErrThreadBusy
	}
	existing := s.subagents[thread.ID]
	s.subagentsMu.Unlock()
	if existing != nil {
		return existing, nil
	}

	created, err := s.NewSessionSubagents(SessionSubagentConfig{
		ParentThreadID: thread.ID,
		Cwd:            thread.Cwd,
		AdditionalDirs: thread.AdditionalDirs,
	})
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	s.subagentsMu.Lock()
	if s.isClosed() {
		s.subagentsMu.Unlock()
		s.mu.RUnlock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = created.Close(closeCtx)
		cancel()
		return nil, ErrClosed
	}
	if s.deleting[thread.ID] || s.updating[thread.ID] || s.hasActiveDrainingSubagentsLocked(thread.ID) {
		s.subagentsMu.Unlock()
		s.mu.RUnlock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = created.Close(closeCtx)
		cancel()
		return nil, ErrThreadBusy
	}
	if existing = s.subagents[thread.ID]; existing != nil {
		s.subagentsMu.Unlock()
		s.mu.RUnlock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = created.Close(closeCtx)
		cancel()
		return existing, nil
	}
	s.subagents[thread.ID] = created
	s.subagentsMu.Unlock()
	s.mu.RUnlock()
	return created, nil
}

func (s *Service) detachThreadSubagents(threadID string) *SessionSubagents {
	s.subagentsMu.Lock()
	defer s.subagentsMu.Unlock()
	sub := s.subagents[threadID]
	delete(s.subagents, threadID)
	return sub
}

// detachThreadSubagentsForCloseLocked moves a thread's subagent hosts from
// s.subagents and s.drainingSubagents to s.closingSubagents and registers the
// operation on s.wg so Service.Close waits for the in-progress close and still
// closes/reports the hosts if it fails or shutdown proceeds early. Caller must
// hold s.mu.
func (s *Service) detachThreadSubagentsForCloseLocked(threadID string) []*SessionSubagents {
	s.subagentsMu.Lock()
	defer s.subagentsMu.Unlock()
	sub := s.subagents[threadID]
	draining := s.drainingSubagents[threadID]
	if sub == nil && len(draining) == 0 {
		return nil
	}
	delete(s.subagents, threadID)
	delete(s.drainingSubagents, threadID)
	if s.closingSubagents == nil {
		s.closingSubagents = make(map[*SessionSubagents]struct{})
	}
	hosts := make([]*SessionSubagents, 0, len(draining)+1)
	seen := make(map[*SessionSubagents]struct{}, len(draining)+1)
	if sub != nil {
		seen[sub] = struct{}{}
		s.closingSubagents[sub] = struct{}{}
		hosts = append(hosts, sub)
	}
	for _, host := range draining {
		if host == nil {
			continue
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		s.closingSubagents[host] = struct{}{}
		hosts = append(hosts, host)
	}
	if len(hosts) == 0 {
		return nil
	}
	s.wg.Add(1)
	return hosts
}

// finishClosingThreadSubagentsLocked settles a detached host after Close
// returns. On success, it forgets the host. On failure while the service is
// still open, it moves the host into s.drainingSubagents so future runs reject
// with ErrThreadBusy until the close finishes rather than reusing a closed
// host. On failure after Service.Close began, it leaves the host in
// s.closingSubagents so closeAllThreadSubagents retries closing it and reports
// any error. Caller must hold s.mu.
func (s *Service) finishClosingThreadSubagentsLocked(threadID string, sub *SessionSubagents, closeErr error) {
	if sub == nil {
		return
	}
	s.subagentsMu.Lock()
	defer s.subagentsMu.Unlock()
	if closeErr == nil {
		delete(s.closingSubagents, sub)
		return
	}
	if !s.closed {
		delete(s.closingSubagents, sub)
		if s.drainingSubagents == nil {
			s.drainingSubagents = make(map[string][]*SessionSubagents)
		}
		if !slices.Contains(s.drainingSubagents[threadID], sub) {
			s.drainingSubagents[threadID] = append(s.drainingSubagents[threadID], sub)
		}
	}
}

func (s *Service) reattachThreadSubagents(threadID string, sub *SessionSubagents) {
	if sub == nil {
		return
	}
	s.subagentsMu.Lock()
	defer s.subagentsMu.Unlock()
	if _, exists := s.subagents[threadID]; !exists {
		s.subagents[threadID] = sub
	}
}

func (s *Service) closeAllThreadSubagents(ctx context.Context) error {
	s.subagentsMu.Lock()
	total := len(s.subagents) + len(s.closingSubagents)
	for _, draining := range s.drainingSubagents {
		total += len(draining)
	}
	seen := make(map[*SessionSubagents]struct{}, total)
	hosts := make([]*SessionSubagents, 0, total)
	addHost := func(host *SessionSubagents) {
		if host == nil {
			return
		}
		if _, ok := seen[host]; !ok {
			seen[host] = struct{}{}
			hosts = append(hosts, host)
		}
	}
	for _, host := range s.subagents {
		addHost(host)
	}
	for _, draining := range s.drainingSubagents {
		for _, host := range draining {
			addHost(host)
		}
	}
	for host := range s.closingSubagents {
		addHost(host)
	}
	s.subagents = make(map[string]*SessionSubagents)
	s.drainingSubagents = make(map[string][]*SessionSubagents)
	s.closingSubagents = make(map[*SessionSubagents]struct{})
	s.subagentsMu.Unlock()

	return errors.Join(closeSubagentHosts(ctx, hosts)...)
}

func closeSubagentHosts(ctx context.Context, hosts []*SessionSubagents) []error {
	if len(hosts) == 0 {
		return nil
	}
	errs := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Add(1)
		go func(idx int, h *SessionSubagents) {
			defer wg.Done()
			errs[idx] = h.Close(ctx)
		}(i, host)
	}
	wg.Wait()
	return errs
}

// threadSessionStore adapts app.Store onto core/session.Store so subagent runs
// persist directly into child threads and messages.
type threadSessionStore struct {
	store Store
}

var _ session.Store = (*threadSessionStore)(nil)

func (s *threadSessionStore) Load(ctx context.Context, sess session.Session) ([]llm.Message, error) {
	if err := sess.Validate(); err != nil {
		return nil, err
	}
	stored, err := s.store.ListMessages(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	messages := make([]llm.Message, 0, len(stored))
	for _, message := range stored {
		if message != nil {
			messages = append(messages, message.ToLLM())
		}
	}
	return messages, nil
}

func (s *threadSessionStore) Append(ctx context.Context, sess session.Session, messages ...llm.Message) error {
	if err := sess.Validate(); err != nil {
		return err
	}
	if len(messages) == 0 {
		return session.ErrMessagesRequired
	}
	now := nowUTC()
	converted := make([]*Message, 0, len(messages))
	for i := range messages {
		if msg := messageFromLLM(sess.ID, &messages[i], now); msg != nil {
			converted = append(converted, msg)
		}
	}
	if len(converted) == 0 {
		return nil
	}
	return s.store.AppendMessages(ctx, converted...)
}

// scopedWorkspaceProvider ensures nested WorkspaceInherit subagents inherit
// their immediate parent thread's Cwd (for example, a parent worker's isolated
// worktree) instead of falling back to the root repository directory.
type scopedWorkspaceProvider struct {
	base  subagent.WorkspaceProvider
	store Store
}

func (p *scopedWorkspaceProvider) Prepare(ctx context.Context, req subagent.WorkspaceRequest) (subagent.WorkspaceHandle, error) {
	mode := req.Mode
	if mode == "" {
		mode = subagent.WorkspaceInherit
	}
	if mode == subagent.WorkspaceInherit {
		if sess, ok := session.FromContext(ctx); ok && sess.ID != "" {
			if parentThread, err := p.store.GetThread(ctx, sess.ID); err == nil && parentThread != nil && strings.TrimSpace(parentThread.Cwd) != "" {
				resolved, err := filepath.EvalSymlinks(parentThread.Cwd)
				if err == nil {
					return subagent.WorkspaceHandle{
						Mode:         subagent.WorkspaceInherit,
						Path:         resolved,
						ResolvedPath: resolved,
						Isolated:     false,
					}, nil
				}
			}
		}
	}
	return p.base.Prepare(ctx, req)
}

func (p *scopedWorkspaceProvider) Inspect(ctx context.Context, handle subagent.WorkspaceHandle) (subagent.WorkspaceSummary, error) {
	return p.base.Inspect(ctx, handle)
}

func (p *scopedWorkspaceProvider) Cleanup(ctx context.Context, handle subagent.WorkspaceHandle) error {
	return p.base.Cleanup(ctx, handle)
}
