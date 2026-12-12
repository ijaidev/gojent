package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/harness"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/tools/exec"
	"github.com/ijaidev/gojent/tools/fs"
)

const defaultInstructions = `You are codjent, a pragmatic coding agent working in the repository at %s.

Use the available file tools to inspect and edit code. Use execute_command to run commands. For long-running commands such as dev servers, watchers, and long builds, set background=true; manage them with process_status, read_process_output, wait_process, and kill_process. Do not append '&' to a command. For focused exploration or parallel coding work, you can delegate to subagents via subagent_spawn (built-in profiles: "explorer" for read-only research and "worker" for coding, with optional workspace="worktree" for isolated git branches), continue them with subagent_send, wait with subagent_wait, inspect with subagent_status, stop with subagent_cancel, remove retained worktrees with subagent_cleanup, or define custom capability-bounded profiles with subagent_define. Keep changes focused and consistent with the existing code. Verify your work with tests or builds when practical. Never claim that a command or change succeeded unless a tool result confirms it. If a tool call is denied or fails, report that honestly instead of working around it. User messages may include image attachments such as screenshots, diagrams, or photos; inspect them when they are relevant to the request.`

// Config configures a codjent application service.
type Config struct {
	Store              Store
	Checkpoints        compaction.CheckpointStore
	MCPStore           mcpcfg.Store
	Models             provider.ModelSource
	Workspace          string
	Instructions       string
	DefaultProvider    string
	DefaultModel       string
	MaxSteps           int
	DisableAutoCompact bool
	ProjectDocMaxBytes int
	MCPDeferThreshold  int
	DisableMCPDefer    bool
	// UserHome optionally overrides the user home directory for ~/.agents
	// discovery (primarily for deterministic tests).
	UserHome string
}

type threadHarnessState struct {
	cwd            string
	additionalDirs []string
	bundle         harness.InstructionBundle
	tracker        *harness.ScopedInstructionsTracker
}

// Service owns threads, runs, approvals, and the agent loop.
type Service struct {
	store              Store
	checkpoints        compaction.CheckpointStore
	mcpStore           mcpcfg.Store
	models             provider.ModelSource
	workspace          string
	instructions       string
	customInstructions bool

	defaultProvider    string
	defaultModel       string
	maxSteps           int
	disableAutoCompact bool
	projectDocMaxBytes int
	mcpDeferThreshold  int
	userHome           string

	ctx    context.Context
	cancel context.CancelFunc

	mu             sync.RWMutex
	closed         bool
	closedFlag     atomic.Bool
	runs           map[string]*run
	activeByThread map[string]string
	deleting       map[string]bool
	updating       map[string]bool
	threadHarness  map[string]*threadHarnessState
	wg             sync.WaitGroup
	closeOnce      sync.Once
	closeErr       error

	workspaceMu sync.Mutex
	workspaces  map[workspaceKey]*workspaceTools

	// Lock order: always acquire s.mu before s.subagentsMu; never acquire s.mu
	// while holding s.subagentsMu, and never call SessionSubagents.Close while
	// holding either lock.
	subagentsMu          sync.Mutex
	subagents            map[string]*SessionSubagents
	drainingSubagents    map[string][]*SessionSubagents
	closingSubagents     map[*SessionSubagents]struct{}
	subagentCloseTimeout time.Duration

	processes *processHub
}

// workspaceKey identifies one session's effective root set. The ordered
// additional directories are part of the identity because tools cache per set.
type workspaceKey struct {
	cwd  string
	dirs string
}

// workspaceTools is one workspace's tool set and its managed exec processes.
type workspaceTools struct {
	tools     []tool.Tool
	execTools *exec.Tools
}

// New validates dependencies and constructs a service.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("app: store is required")
	}
	if cfg.Models == nil {
		return nil, errors.New("app: model source is required")
	}

	infos := cfg.Models.List()

	workspace := strings.TrimSpace(cfg.Workspace)
	if workspace == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("app: resolve workspace: %w", err)
		}
		workspace = cwd
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("app: resolve workspace: %w", err)
	}
	info, err := os.Stat(workspace)
	if err != nil {
		return nil, fmt.Errorf("app: workspace: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("app: workspace %q is not a directory", workspace)
	}

	// A fresh install has no providers. The service still starts so the UI can
	// open settings; thread creation fails until a provider is configured.
	defaultProvider := strings.TrimSpace(cfg.DefaultProvider)
	defaultModel := strings.TrimSpace(cfg.DefaultModel)
	if len(infos) > 0 {
		if defaultProvider == "" {
			defaultProvider = infos[0].ID
		}
		providerInfo, ok := findProvider(infos, defaultProvider)
		if !ok {
			providerInfo = infos[0]
			defaultProvider = providerInfo.ID
		}
		if defaultModel == "" || !hasModel(providerInfo, defaultModel) {
			defaultModel = providerInfo.DefaultModel
		}
	}

	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		// The core treats zero as its own small default, so pass an
		// effectively unbounded budget when codjent is configured for
		// unlimited steps.
		maxSteps = math.MaxInt
	}

	processes := newProcessHub()
	tools, execTools, err := newTools(workspace, nil, processes.observe)
	if err != nil {
		return nil, fmt.Errorf("app: create tools: %w", err)
	}

	instructions := strings.TrimSpace(cfg.Instructions)
	customInstructions := instructions != ""

	checkpoints := cfg.Checkpoints
	if checkpoints == nil {
		if storeCP, ok := cfg.Store.(compaction.CheckpointStore); ok {
			checkpoints = storeCP
		} else {
			checkpoints = compaction.NewMemoryCheckpointStore()
		}
	}

	mcpStore := cfg.MCPStore
	if mcpStore == nil {
		if storeMCP, ok := cfg.Store.(mcpcfg.Store); ok {
			mcpStore = storeMCP
		}
	}

	projectDocMaxBytes := cfg.ProjectDocMaxBytes
	if projectDocMaxBytes <= 0 {
		projectDocMaxBytes = harness.DefaultProjectDocMaxBytes
	}

	mcpDeferThreshold := mcpcfg.DefaultDeferThreshold
	if cfg.DisableMCPDefer {
		mcpDeferThreshold = 0
	} else if cfg.MCPDeferThreshold > 0 {
		mcpDeferThreshold = cfg.MCPDeferThreshold
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		store:              cfg.Store,
		checkpoints:        checkpoints,
		mcpStore:           mcpStore,
		models:             cfg.Models,
		workspace:          workspace,
		instructions:       instructions,
		customInstructions: customInstructions,
		defaultProvider:    defaultProvider,
		defaultModel:       defaultModel,
		maxSteps:           maxSteps,
		disableAutoCompact: cfg.DisableAutoCompact,
		projectDocMaxBytes: projectDocMaxBytes,
		mcpDeferThreshold:  mcpDeferThreshold,
		userHome:           strings.TrimSpace(cfg.UserHome),
		ctx:                ctx,
		cancel:             cancel,
		runs:               make(map[string]*run),
		activeByThread:     make(map[string]string),
		deleting:           make(map[string]bool),
		updating:           make(map[string]bool),
		threadHarness:      make(map[string]*threadHarnessState),
		workspaces: map[workspaceKey]*workspaceTools{
			{cwd: workspace}: {tools: tools, execTools: execTools},
		},
		subagents:         make(map[string]*SessionSubagents),
		drainingSubagents: make(map[string][]*SessionSubagents),
		closingSubagents:  make(map[*SessionSubagents]struct{}),
		processes:         processes,
	}, nil
}

// Providers returns the configured provider catalog.
func (s *Service) Providers() []provider.Info {
	return s.models.List()
}

// ReloadProviders refreshes the model source when backed by a persisted store
// so external writes (such as from the TUI) become visible without restarting.
func (s *Service) ReloadProviders(ctx context.Context) error {
	switch source := s.models.(type) {
	case interface{ Sync(context.Context) error }:
		return source.Sync(ctx)
	case interface{ Reload(context.Context) error }:
		return source.Reload(ctx)
	default:
		return nil
	}
}

// Workspace returns the absolute workspace root used by tools.
func (s *Service) Workspace() string {
	return s.workspace
}

// ProjectDocMaxBytes returns the configured combined byte cap for AGENTS.md
// instruction files.
func (s *Service) ProjectDocMaxBytes() int {
	return s.projectDocMaxBytes
}

// MCPStore returns the optional persistent MCP configuration/trust/OAuth store.
func (s *Service) MCPStore() mcpcfg.Store {
	return s.mcpStore
}

// MCPDeferThreshold returns the active MCP tool count above which deferred MCP
// tool search is used (0 means disabled).
func (s *Service) MCPDeferThreshold() int {
	return s.mcpDeferThreshold
}

// UserHome returns the optional user-home override configured on the service
// (empty means os.UserHomeDir).
func (s *Service) UserHome() string {
	return s.userHome
}

// harnessForThreadLocked returns the cached startup instruction bundle and
// session-scoped lazy nested-instruction tracker for thread, rebuilding when
// the thread's workspace root set changes. Caller must hold s.mu.
func (s *Service) harnessForThreadLocked(thread *Thread) *threadHarnessState {
	if existing := s.threadHarness[thread.ID]; existing != nil &&
		existing.cwd == thread.Cwd && slices.Equal(existing.additionalDirs, thread.AdditionalDirs) {
		return existing
	}
	bundle := harness.LoadStartupInstructions(harness.InstructionsConfig{
		Cwd:            thread.Cwd,
		AdditionalDirs: thread.AdditionalDirs,
		UserHome:       s.userHome,
		MaxBytes:       s.projectDocMaxBytes,
	})
	state := &threadHarnessState{
		cwd:            thread.Cwd,
		additionalDirs: slices.Clone(thread.AdditionalDirs),
		bundle:         bundle,
		tracker:        bundle.NewScopedTracker(),
	}
	s.threadHarness[thread.ID] = state
	return state
}

// CreateThread persists a new thread.
func (s *Service) CreateThread(ctx context.Context, input CreateThreadInput) (*Thread, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}

	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = defaultThreadTitle
	}
	rawProvider := strings.TrimSpace(input.Provider)
	rawModel := strings.TrimSpace(input.Model)
	var providerID, modelID string
	if input.AllowUnconfiguredProvider && rawProvider == "" && rawModel == "" && len(s.models.List()) == 0 {
		// Defer provider resolution until a provider is configured and a turn runs.
	} else {
		var err error
		providerID, modelID, err = s.resolveSelection(rawProvider, rawModel)
		if err != nil {
			return nil, err
		}
	}
	cwd, err := s.resolveCwd(input.Cwd)
	if err != nil {
		return nil, err
	}
	additionalDirs, err := s.resolveAdditionalDirs(input.AdditionalDirs, cwd)
	if err != nil {
		return nil, err
	}
	mode := input.CollaborationMode
	if mode == "" {
		mode = DefaultCollaborationMode
	}
	if !mode.Valid() {
		return nil, fmt.Errorf("%w: collaboration mode %q", ErrInvalidInput, mode)
	}
	if !s.validReasoningLevelForModel(providerID, modelID, input.ReasoningLevel) {
		return nil, fmt.Errorf("%w: reasoning level %q", ErrInvalidInput, input.ReasoningLevel)
	}

	parentThreadID := strings.TrimSpace(input.ParentThreadID)
	if parentThreadID != "" {
		if _, err := s.store.GetThread(ctx, parentThreadID); err != nil {
			if errors.Is(err, ErrThreadNotFound) {
				return nil, fmt.Errorf("%w: parent thread %q: %w", ErrInvalidInput, parentThreadID, err)
			}
			return nil, err
		}
	}

	now := nowUTC()
	thread := &Thread{
		ID:                  newID("th"),
		Title:               title,
		Provider:            providerID,
		Model:               modelID,
		Cwd:                 cwd,
		AdditionalDirs:      additionalDirs,
		ReasoningLevel:      input.ReasoningLevel,
		CollaborationMode:   mode,
		ParentThreadID:      parentThreadID,
		SubagentProfile:     strings.TrimSpace(input.SubagentProfile),
		SubagentDescription: strings.TrimSpace(input.SubagentDescription),
		SubagentBranch:      strings.TrimSpace(input.SubagentBranch),
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := s.store.CreateThread(ctx, thread); err != nil {
		if errors.Is(err, ErrThreadNotFound) && parentThreadID != "" {
			return nil, fmt.Errorf("%w: parent thread %q: %w", ErrInvalidInput, parentThreadID, err)
		}
		return nil, err
	}
	return thread, nil
}

// ListThreads returns threads most recently updated first.
func (s *Service) ListThreads(ctx context.Context) ([]*Thread, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	threads, err := s.store.ListThreads(ctx)
	if err != nil {
		return nil, err
	}
	for _, thread := range threads {
		s.normalizeThread(thread)
	}
	return threads, nil
}

// ListThreadsFiltered returns one page of threads, optionally filtered by cwd.
func (s *Service) ListThreadsFiltered(ctx context.Context, filter ThreadFilter) (*ThreadPage, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	if cwd := strings.TrimSpace(filter.Cwd); cwd != "" {
		absolute, err := filepath.Abs(cwd)
		if err != nil {
			return nil, fmt.Errorf("%w: cwd %q: %w", ErrInvalidInput, filter.Cwd, err)
		}
		filter.Cwd = absolute
		// Legacy rows have no cwd and resolve to the service workspace, so a
		// workspace filter must include them.
		filter.IncludeUnassigned = absolute == s.workspace
	}
	page, err := s.store.ListThreadsFiltered(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, thread := range page.Threads {
		s.normalizeThread(thread)
	}
	return page, nil
}

// GetThread returns a thread and its transcript.
func (s *Service) GetThread(ctx context.Context, id string) (*ThreadDetail, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	thread, err := s.store.GetThread(ctx, id)
	if err != nil {
		return nil, err
	}
	s.normalizeThread(thread)
	messages, err := s.store.ListMessages(ctx, id)
	if err != nil {
		return nil, err
	}
	detail := &ThreadDetail{Thread: thread, Messages: messages}

	s.mu.RLock()
	if runID := s.activeByThread[id]; runID != "" {
		if active := s.runs[runID]; active != nil {
			detail.ActiveRun = active.info()
		}
	}
	s.mu.RUnlock()

	return detail, nil
}

// UpdateThread applies a partial update to a thread.
func (s *Service) UpdateThread(ctx context.Context, id string, input UpdateThreadInput) (*Thread, error) {
	s.mu.Lock()
	thread, workspaceChanged, err := s.prepareThreadUpdateLocked(ctx, id, input)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var staleSubagents []*SessionSubagents
	if workspaceChanged {
		delete(s.threadHarness, id)
		staleSubagents = s.detachThreadSubagentsForCloseLocked(id)
	}
	if len(staleSubagents) == 0 {
		err = s.store.UpdateThread(ctx, thread)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return thread, nil
	}
	s.updating[id] = true
	s.mu.Unlock()

	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.updating, id)
		s.mu.Unlock()
	}()

	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.closeTimeout())
	closeErrs := closeSubagentHosts(closeCtx, staleSubagents)
	closeErr := errors.Join(closeErrs...)
	cancel()

	s.mu.Lock()
	for i, sub := range staleSubagents {
		s.finishClosingThreadSubagentsLocked(id, sub, closeErrs[i])
	}
	if closeErr != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("app: close thread subagents: %w", closeErr)
	}
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	s.clearFinishedActiveLocked(id)
	if s.activeByThread[id] != "" || s.deleting[id] {
		s.mu.Unlock()
		return nil, ErrThreadBusy
	}
	err = s.store.UpdateThread(ctx, thread)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return thread, nil
}

func (s *Service) prepareThreadUpdateLocked(ctx context.Context, id string, input UpdateThreadInput) (*Thread, bool, error) {
	if s.closed {
		return nil, false, ErrClosed
	}
	s.clearFinishedActiveLocked(id)
	if s.activeByThread[id] != "" || s.deleting[id] || s.updating[id] {
		return nil, false, ErrThreadBusy
	}

	thread, err := s.store.GetThread(ctx, id)
	if err != nil {
		return nil, false, err
	}
	s.normalizeThread(thread)
	prevCwd := thread.Cwd
	prevDirs := slices.Clone(thread.AdditionalDirs)

	if input.Title != nil {
		title := strings.TrimSpace(*input.Title)
		if title == "" {
			return nil, false, fmt.Errorf("%w: title cannot be empty", ErrInvalidInput)
		}
		thread.Title = title
	}
	if input.Provider != nil {
		thread.Provider = strings.TrimSpace(*input.Provider)
	}
	if input.Model != nil {
		thread.Model = strings.TrimSpace(*input.Model)
	}
	if input.Cwd != nil {
		cwd, err := s.resolveCwd(*input.Cwd)
		if err != nil {
			return nil, false, err
		}
		thread.Cwd = cwd
	}
	if input.AdditionalDirs != nil {
		dirs, err := s.resolveAdditionalDirs(*input.AdditionalDirs, thread.Cwd)
		if err != nil {
			return nil, false, err
		}
		thread.AdditionalDirs = dirs
	}
	if input.ReasoningLevel != nil {
		thread.ReasoningLevel = *input.ReasoningLevel
	}
	if input.CollaborationMode != nil {
		mode := *input.CollaborationMode
		if mode == "" {
			mode = DefaultCollaborationMode
		}
		if !mode.Valid() {
			return nil, false, fmt.Errorf("%w: collaboration mode %q", ErrInvalidInput, mode)
		}
		thread.CollaborationMode = mode
	}
	s.normalizeThread(thread)
	if thread.Provider == "" {
		thread.Provider = s.defaultProvider
	}
	if thread.Model == "" {
		thread.Model = s.defaultModel
	}
	if input.Provider == nil && input.Model == nil && thread.Provider == "" && thread.Model == "" && len(s.models.List()) == 0 {
		// Keep an unconfigured ACP session editable while no providers exist.
	} else {
		providerID, modelID, err := s.resolveSelection(thread.Provider, thread.Model)
		if err != nil {
			return nil, false, err
		}
		thread.Provider = providerID
		thread.Model = modelID
	}
	if input.ReasoningLevel != nil {
		if !s.validReasoningLevelForModel(thread.Provider, thread.Model, thread.ReasoningLevel) {
			return nil, false, fmt.Errorf("%w: reasoning level %q", ErrInvalidInput, thread.ReasoningLevel)
		}
	} else if (input.Provider != nil || input.Model != nil) && thread.ReasoningLevel != "" &&
		!s.validReasoningLevelForModel(thread.Provider, thread.Model, thread.ReasoningLevel) {
		// Switching to a model that does not support the previous reasoning level
		// resets to the model default rather than keeping an unsupported level.
		thread.ReasoningLevel = ""
	}

	thread.UpdatedAt = nowUTC()
	workspaceChanged := thread.Cwd != prevCwd || !slices.Equal(thread.AdditionalDirs, prevDirs)
	return thread, workspaceChanged, nil
}

func (s *Service) validReasoningLevelForModel(providerID, modelID string, level llm.ReasoningLevel) bool {
	if level == "" {
		return true
	}
	if s.models != nil && providerID != "" && modelID != "" {
		for _, info := range s.models.List() {
			if info.ID != providerID {
				continue
			}
			for _, model := range info.Models {
				if model.ID == modelID && len(model.ReasoningLevels) > 0 {
					return slices.Contains(model.ReasoningLevels, string(level))
				}
			}
		}
	}
	return validReasoningLevel(level)
}

// ForkThread clones a thread and its messages into a new thread. The clone is
// independent: later turns and edits do not affect the source thread.
func (s *Service) ForkThread(ctx context.Context, id string) (*Thread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	s.clearFinishedActiveLocked(id)
	if s.activeByThread[id] != "" || s.deleting[id] || s.updating[id] {
		return nil, ErrThreadBusy
	}

	source, err := s.store.GetThread(ctx, id)
	if err != nil {
		return nil, err
	}
	s.normalizeThread(source)

	now := nowUTC()
	clone := *source
	clone.ID = newID("th")
	clone.ParentThreadID = ""
	clone.SubagentProfile = ""
	clone.SubagentDescription = ""
	clone.SubagentBranch = ""
	clone.CreatedAt = now
	clone.UpdatedAt = now
	if err := s.store.CloneThread(ctx, id, &clone); err != nil {
		return nil, err
	}
	return &clone, nil
}

// DeleteThread removes a thread and its messages.
func (s *Service) DeleteThread(ctx context.Context, id string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	s.clearFinishedActiveLocked(id)
	if s.activeByThread[id] != "" || s.deleting[id] || s.updating[id] {
		s.mu.Unlock()
		return ErrThreadBusy
	}
	s.deleting[id] = true
	subs := s.detachThreadSubagentsForCloseLocked(id)
	s.mu.Unlock()

	if len(subs) > 0 {
		defer s.wg.Done()
	}
	defer func() {
		s.mu.Lock()
		delete(s.deleting, id)
		s.mu.Unlock()
	}()

	if len(subs) > 0 {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.closeTimeout())
		closeErrs := closeSubagentHosts(closeCtx, subs)
		closeErr := errors.Join(closeErrs...)
		cancel()
		s.mu.Lock()
		for i, sub := range subs {
			s.finishClosingThreadSubagentsLocked(id, sub, closeErrs[i])
		}
		if closeErr != nil {
			s.mu.Unlock()
			return fmt.Errorf("app: close thread subagents: %w", closeErr)
		}
	} else {
		s.mu.Lock()
	}

	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	s.clearFinishedActiveLocked(id)
	if s.activeByThread[id] != "" {
		s.mu.Unlock()
		return ErrThreadBusy
	}
	if leftover := s.detachThreadSubagents(id); leftover != nil {
		if !s.closed {
			s.reattachThreadSubagents(id, leftover)
		}
		s.mu.Unlock()
		return ErrThreadBusy
	}
	err := s.store.DeleteThread(ctx, id)
	if err == nil {
		delete(s.threadHarness, id)
	}
	s.mu.Unlock()
	return err
}

// ReleaseWorkspace closes and forgets the cached tool set for one root set
// without touching persisted threads. It is a no-op while a run uses the same
// roots, so closing one session cannot pull tools or managed processes out from
// under another. A later run rebuilds the set on demand.
func (s *Service) ReleaseWorkspace(ctx context.Context, workspace string, additionalDirs []string) error {
	key := workspaceKey{
		cwd:  filepath.Clean(workspace),
		dirs: strings.Join(additionalDirs, "\x00"),
	}

	// Lock order matches toolsFor: workspaceMu, then mu.
	s.workspaceMu.Lock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.workspaceMu.Unlock()
		return ErrClosed
	}
	inUse := false
	for _, r := range s.runs {
		if r.terminal() {
			continue
		}
		if r.thread.Cwd == key.cwd && strings.Join(r.thread.AdditionalDirs, "\x00") == key.dirs {
			inUse = true
			break
		}
	}
	if inUse {
		s.mu.Unlock()
		s.workspaceMu.Unlock()
		return nil
	}
	set := s.workspaces[key]
	delete(s.workspaces, key)
	s.mu.Unlock()
	s.workspaceMu.Unlock()

	if set == nil || set.execTools == nil {
		return nil
	}
	return set.execTools.Close(ctx)
}

// CancelProcess accepts cancellation of one running managed process for the
// given workspace root set. It validates that the process is still running and
// triggers termination asynchronously; callers observe completion through the
// process observer's exit event.
func (s *Service) CancelProcess(workspace string, additionalDirs []string, processID string) error {
	if s.isClosed() {
		return ErrClosed
	}
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return ErrProcessNotRunning
	}
	key := workspaceKey{
		cwd:  filepath.Clean(workspace),
		dirs: strings.Join(additionalDirs, "\x00"),
	}
	s.workspaceMu.Lock()
	set := s.workspaces[key]
	s.workspaceMu.Unlock()
	if set == nil || set.execTools == nil {
		return ErrProcessNotRunning
	}
	return cancelManagedProcess(set.execTools.Manager(), processID)
}

func cancelManagedProcess(manager *exec.Manager, processID string) error {
	if manager == nil || processID == "" {
		return ErrProcessNotRunning
	}
	snap, err := manager.Status(processID)
	if err != nil || snap.Status != exec.ProcessRunning {
		return ErrProcessNotRunning
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _, _ = manager.Kill(ctx, processID, exec.SignalTerm, 0)
	}()
	return nil
}

// Close cancels active runs, waits for them to stop, and closes the store.
func (s *Service) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.closeErr = s.close(ctx)
	})
	return s.closeErr
}

func (s *Service) close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.closedFlag.Store(true)
		s.cancel()
	}
	runs := make([]*run, 0, len(s.runs))
	for _, r := range s.runs {
		runs = append(runs, r)
	}
	s.mu.Unlock()

	for _, r := range runs {
		r.cancel()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}

	subCloseCtx, subCancel := context.WithTimeout(context.WithoutCancel(ctx), s.closeTimeout())
	defer subCancel()
	subErr := s.closeAllThreadSubagents(subCloseCtx)

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	s.workspaceMu.Lock()
	sets := make([]*workspaceTools, 0, len(s.workspaces))
	for _, set := range s.workspaces {
		sets = append(sets, set)
	}
	s.workspaces = make(map[workspaceKey]*workspaceTools)
	s.workspaceMu.Unlock()

	var execErr error
	for _, set := range sets {
		if set != nil && set.execTools != nil {
			execErr = errors.Join(execErr, set.execTools.Close(cleanupCtx))
		}
	}
	return errors.Join(subErr, execErr, s.store.Close())
}

// normalizeThread fills defaults for threads persisted before per-thread
// metadata existed. Empty cwd means the service workspace.
func (s *Service) normalizeThread(thread *Thread) {
	if thread == nil {
		return
	}
	if thread.Cwd == "" {
		thread.Cwd = s.workspace
	}
	if thread.CollaborationMode == "" {
		thread.CollaborationMode = DefaultCollaborationMode
	}
	thread.AdditionalDirs = slices.Clone(thread.AdditionalDirs)
}

// resolveCwd validates an explicit thread workspace, defaulting to the service
// workspace when empty.
func (s *Service) resolveCwd(cwd string) (string, error) {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return s.workspace, nil
	}
	absolute, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("%w: cwd %q: %w", ErrInvalidInput, cwd, err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", fmt.Errorf("%w: cwd %q: %w", ErrInvalidInput, cwd, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: cwd %q is not a directory", ErrInvalidInput, cwd)
	}
	return absolute, nil
}

// resolveAdditionalDirs validates extra session roots, defaults nothing, and
// drops duplicates and entries equal to cwd. Paths must already be absolute
// when they come from ACP, but relative process paths are resolved here for
// callers that build threads directly.
func (s *Service) resolveAdditionalDirs(input []string, cwd string) ([]string, error) {
	if len(input) == 0 {
		return nil, nil
	}
	dirs := make([]string, 0, len(input))
	seen := map[string]struct{}{cwd: {}}
	for index, raw := range input {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, fmt.Errorf("%w: additional directory %d is empty", ErrInvalidInput, index+1)
		}
		absolute, err := filepath.Abs(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: additional directory %q: %w", ErrInvalidInput, raw, err)
		}
		info, err := os.Stat(absolute)
		if err != nil {
			return nil, fmt.Errorf("%w: additional directory %q: %w", ErrInvalidInput, raw, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: additional directory %q is not a directory", ErrInvalidInput, raw)
		}
		if _, duplicate := seen[absolute]; duplicate {
			continue
		}
		seen[absolute] = struct{}{}
		dirs = append(dirs, absolute)
	}
	return dirs, nil
}

// instructionsFor returns the system instructions for one workspace.
func (s *Service) instructionsFor(workspace string) string {
	if s.customInstructions {
		return s.instructions
	}
	return fmt.Sprintf(defaultInstructions, workspace)
}

// appendInstructions combines workspace instructions with transport-provided
// system context. Empty segments are omitted so a run without extras produces
// the same prompt as before.
func appendInstructions(base string, extra []string) string {
	segments := make([]string, 0, len(extra)+1)
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		segments = append(segments, base)
	}
	for _, segment := range extra {
		if trimmed := strings.TrimSpace(segment); trimmed != "" {
			segments = append(segments, segment)
		}
	}
	return strings.Join(segments, "\n\n")
}

// toolsFor returns the cached tool set for one session root set, building it on
// first use. Each root set owns its exec manager so subprocesses stay contained.
func (s *Service) toolsFor(workspace string, additionalDirs []string) ([]tool.Tool, error) {
	key := workspaceKey{cwd: workspace, dirs: strings.Join(additionalDirs, "\x00")}
	s.workspaceMu.Lock()
	defer s.workspaceMu.Unlock()
	if existing := s.workspaces[key]; existing != nil {
		return existing.tools, nil
	}
	if s.isClosed() {
		return nil, ErrClosed
	}
	tools, execTools, err := newTools(workspace, additionalDirs, s.processes.observe)
	if err != nil {
		return nil, err
	}
	s.workspaces[key] = &workspaceTools{tools: tools, execTools: execTools}
	return tools, nil
}

func (s *Service) isClosed() bool {
	return s.closedFlag.Load()
}

func (s *Service) closeTimeout() time.Duration {
	if s.subagentCloseTimeout > 0 {
		return s.subagentCloseTimeout
	}
	return 10 * time.Second
}

// clearFinishedActiveLocked releases a thread whose active run has emitted its
// terminal event but whose goroutine has not cleaned up yet. The caller must
// hold s.mu.
func (s *Service) clearFinishedActiveLocked(threadID string) {
	id := s.activeByThread[threadID]
	if id == "" {
		return
	}
	if r := s.runs[id]; r != nil && r.terminal() {
		delete(s.activeByThread, threadID)
	}
}

// resolveSelection fills empty provider and model IDs from the service defaults
// and the current catalog, then validates the result. Explicit non-empty IDs
// are validated as given.
func (s *Service) resolveSelection(providerID, modelID string) (selectedProvider, selectedModel string, err error) {
	infos := s.models.List()
	if providerID == "" {
		providerID = s.defaultProvider
		// The configured default may have been deleted since startup. Empty
		// input means "use the default", so fall back to the current catalog.
		if _, ok := findProvider(infos, providerID); !ok && len(infos) > 0 {
			providerID = infos[0].ID
		}
	}
	info, ok := findProvider(infos, providerID)
	if !ok {
		if providerID == "" && len(infos) == 0 {
			return "", "", fmt.Errorf("%w: no model provider configured; run codjent to configure a provider", provider.ErrUnknownProvider)
		}
		return "", "", fmt.Errorf("%w: %s", provider.ErrUnknownProvider, providerID)
	}
	if modelID == "" {
		modelID = s.defaultModel
		if !hasModel(info, modelID) {
			modelID = info.DefaultModel
		}
	}
	if !hasModel(info, modelID) {
		return "", "", fmt.Errorf("%w: %s/%s", provider.ErrUnknownModel, providerID, modelID)
	}
	return providerID, modelID, nil
}

func findProvider(infos []provider.Info, id string) (provider.Info, bool) {
	for _, info := range infos {
		if info.ID == id {
			return info, true
		}
	}
	return provider.Info{}, false
}

func hasModel(info provider.Info, modelID string) bool {
	for _, model := range info.Models {
		if model.ID == modelID {
			return true
		}
	}
	return false
}

func newTools(workspace string, additionalDirs []string, observer exec.ProcessObserver) ([]tool.Tool, *exec.Tools, error) {
	fsConfig := fs.Config{BaseDir: workspace, AdditionalDirs: additionalDirs}
	readFile, err := fs.NewReadFileTool(fsConfig)
	if err != nil {
		return nil, nil, err
	}
	writeFile, err := fs.NewWriteFileTool(fsConfig)
	if err != nil {
		return nil, nil, err
	}
	editFile, err := fs.NewEditFileTool(fsConfig)
	if err != nil {
		return nil, nil, err
	}
	listFiles, err := fs.NewListFilesTool(fsConfig)
	if err != nil {
		return nil, nil, err
	}
	globFiles, err := fs.NewGlobFilesTool(fsConfig)
	if err != nil {
		return nil, nil, err
	}
	grepFiles, err := fs.NewGrepFilesTool(fsConfig)
	if err != nil {
		return nil, nil, err
	}
	manager, err := exec.NewManager(exec.ManagerConfig{
		BaseDir:        workspace,
		AdditionalDirs: additionalDirs,
		Observer:       observer,
	})
	if err != nil {
		return nil, nil, err
	}
	execTools, err := exec.NewTools(manager)
	if err != nil {
		_ = manager.Close(context.Background())
		return nil, nil, err
	}
	all := []tool.Tool{readFile, writeFile, editFile, listFiles, globFiles, grepFiles}
	all = append(all, execTools.All()...)
	return all, execTools, nil
}
