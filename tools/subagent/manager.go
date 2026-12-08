package subagent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

const (
	defaultMaxConcurrent  = 4
	defaultMaxTotalSpawns = 32
	defaultMaxWait        = 5 * time.Minute
	defaultWaitWindow     = 30 * time.Second
	defaultMaxLifetime    = 30 * time.Minute
	defaultMaxFinished    = 32
	defaultMaxQueuedTurns = 32
	defaultDynamicMax     = 16
	defaultCleanupTimeout = 15 * time.Second
	defaultCancelWait     = 2 * time.Second
)

// SessionCreateRequest describes a child session to create before starting a
// subagent.
type SessionCreateRequest struct {
	SubagentID       string
	ParentSubagentID string
	ParentSessionID  string
	ParentCallID     string
	Profile          string
	Title            string
	Description      string
	Workspace        WorkspaceHandle
}

// ToolBuildRequest asks the host to construct workspace-confined tools for a
// child subagent.
type ToolBuildRequest struct {
	SubagentID      string
	ParentSessionID string
	Profile         Profile
	Workspace       WorkspaceHandle
	RequestedTools  []string
}

// RunMeta provides per-turn metadata to ManagerConfig.RunHooks.
type RunMeta struct {
	SubagentID       string
	ParentSubagentID string
	Session          session.Session
	ParentSessionID  string
	ParentCallID     string
	Profile          Profile
	Workspace        WorkspaceHandle
	Turn             int
	Prompt           string
}

// RunHooksResult supplies optional per-turn overrides for a managed subagent.
type RunHooksResult struct {
	Model        llm.Model
	Instructions string
	Policy       agent.Policy
	Approver     agent.Approver
	Sink         agent.Sink
}

// ManagerConfig configures a subagent Manager.
type ManagerConfig struct {
	// Profiles registers built-in subagent profiles.
	Profiles []Profile
	// DefaultModel is used when a profile and RunHooks omit Model.
	DefaultModel llm.Model
	// Store persists child conversations so multi-turn Send resumes history.
	// Defaults to session.NewMemory() when nil.
	Store session.Store
	// SessionFactory creates or persists a child Session before the child
	// starts. Optional; defaults to session.Session{ID: req.SubagentID}.
	SessionFactory func(ctx context.Context, req SessionCreateRequest) (session.Session, error)
	// SessionCleanup rolls back a child Session created by SessionFactory if
	// Spawn fails before starting the subagent. Optional.
	SessionCleanup func(ctx context.Context, sess session.Session) error
	// Workspace provisions and inspects child workspaces (e.g. GitWorktreeProvider).
	Workspace WorkspaceProvider
	// ToolBuilder constructs workspace-confined tools for a child's handle and
	// profile.
	ToolBuilder func(ctx context.Context, req ToolBuildRequest) ([]tool.Tool, error)
	// RunHooks supplies per-turn model, instructions, policy, approver, or sink.
	RunHooks func(ctx context.Context, meta RunMeta) RunHooksResult
	// Observer receives ordered lifecycle and child agent events.
	Observer Observer

	// MaxConcurrent limits concurrently running subagents (default 4).
	MaxConcurrent int
	// MaxTotalSpawns limits total spawns over the manager's lifetime (default 32).
	MaxTotalSpawns int
	// MaxDepth limits nested subagent depth (default agent.DefaultMaxSubagentDepth).
	MaxDepth int
	// DefaultForegroundWait sets the default foreground wait window before
	// promoting to background (default 0 = wait until turn completion).
	DefaultForegroundWait time.Duration
	// MaxWait caps bounded waits in Spawn, Send, and Wait (default 5m).
	MaxWait time.Duration
	// MaxLifetime caps total active execution lifetime per subagent run (default 30m).
	MaxLifetime time.Duration
	// MaxFinished limits retained finished subagent records (default 32).
	MaxFinished int
	// MaxQueuedTurns limits pending follow-up turns queued on a running subagent (default 32).
	MaxQueuedTurns int

	// Dynamic enables capability-attenuated runtime definitions when non-nil.
	Dynamic *DynamicConfig
}

// SpawnInput configures a Manager.Spawn call.
type SpawnInput struct {
	Profile     string        `json:"profile"`
	Prompt      string        `json:"prompt"`
	Title       string        `json:"title,omitempty"`
	Description string        `json:"description,omitempty"`
	Workspace   WorkspaceMode `json:"workspace,omitempty"`
	Background  bool          `json:"background,omitempty"`
	Wait        time.Duration `json:"-"`
}

// SendInput sends a follow-up prompt to an existing subagent.
type SendInput struct {
	SubagentID string        `json:"subagent_id"`
	Prompt     string        `json:"prompt"`
	Background bool          `json:"background,omitempty"`
	Wait       time.Duration `json:"-"`
}

// WaitInput configures a bounded wait over one or more subagents.
type WaitInput struct {
	SubagentIDs []string
	Mode        string
	Timeout     time.Duration
}

// WaitResult is the bounded snapshot returned by Wait and subagent_wait.
type WaitResult struct {
	Mode         string     `json:"mode"`
	TimedOut     bool       `json:"timed_out,omitempty"`
	CompletedIDs []string   `json:"completed_ids,omitempty"`
	Snapshots    []Snapshot `json:"snapshots"`
	Note         string     `json:"note,omitempty"`
}

// Manager owns the lifecycle, concurrency, depth, and cleanup of subagents.
type Manager struct {
	cfg ManagerConfig

	mu              sync.Mutex
	closed          bool
	profiles        map[string]Profile
	dynamicProfiles map[string]Profile
	subagents       map[string]*managedSubagent
	totalSpawns     int
	reservedActive  int
	reservedSpawns  int

	waitScanHook func()

	wg sync.WaitGroup
}

type subagentContextKey struct{}

type subagentContextValue struct {
	subagentID string
	depth      int
}

func withSubagentContext(ctx context.Context, id string, depth int) context.Context {
	return context.WithValue(ctx, subagentContextKey{}, subagentContextValue{
		subagentID: id,
		depth:      depth,
	})
}

func subagentContextFromContext(ctx context.Context) (subagentContextValue, bool) {
	if ctx == nil {
		return subagentContextValue{}, false
	}
	v, ok := ctx.Value(subagentContextKey{}).(subagentContextValue)
	return v, ok
}

type runCompletion struct {
	done     chan struct{}
	snapshot Snapshot
}

type cleanCompletion struct {
	done     chan struct{}
	snapshot Snapshot
}

type queuedTurn struct {
	prompt            string
	disableForwarding bool
	done              chan struct{}
	runDone           *runCompletion
	canceled          bool
	snapshot          Snapshot
	err               error
}

type managedSubagent struct {
	id               string
	lineageParentID  string
	parentSubagentID string
	parentSessionID  string
	parentCallID     string
	managedDepth     int
	profile          Profile
	title            string
	description      string
	initialPrompt    string
	session          session.Session
	tools            []tool.Tool
	observer         Observer
	baseCtx          context.Context

	observeMu   sync.Mutex
	createdDone chan struct{}

	createdAt  time.Time
	updatedAt  time.Time
	finishedAt *time.Time

	status   Status
	promoted bool
	turn     int
	steps    int
	calls    int
	usage    llm.Usage
	output   string
	errMsg   string

	workspace         WorkspaceHandle
	workspaceActive   bool
	workspaceCleaning bool
	workspaceCleaned  bool
	workspaceDirty    bool
	workspaceCommits  int
	workspaceSummary  string

	active          bool
	exiting         bool
	waking          bool
	wakeCanceled    bool
	wakeDone        chan struct{}
	wakeCancel      context.CancelCauseFunc
	cleanResult     *cleanCompletion
	cancelRequested bool
	lifeCtx         context.Context
	lifeCancel      context.CancelCauseFunc
	runCancelMu     sync.Mutex
	runCancel       context.CancelCauseFunc
	runDone         *runCompletion
	activeTurn      *queuedTurn

	children []string
	queue    []*queuedTurn
}

// NewManager validates cfg and initializes a subagent Manager.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.MaxConcurrent < 0 {
		return nil, fmt.Errorf("%w: MaxConcurrent cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxConcurrent == 0 {
		cfg.MaxConcurrent = defaultMaxConcurrent
	}
	if cfg.MaxTotalSpawns < 0 {
		return nil, fmt.Errorf("%w: MaxTotalSpawns cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxTotalSpawns == 0 {
		cfg.MaxTotalSpawns = defaultMaxTotalSpawns
	}
	if cfg.MaxDepth < 0 {
		return nil, fmt.Errorf("%w: MaxDepth cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxDepth == 0 {
		cfg.MaxDepth = agent.DefaultMaxSubagentDepth
	}
	if cfg.DefaultForegroundWait < 0 {
		return nil, fmt.Errorf("%w: DefaultForegroundWait cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxWait < 0 {
		return nil, fmt.Errorf("%w: MaxWait cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxWait == 0 {
		cfg.MaxWait = defaultMaxWait
	}
	if cfg.MaxWait < cfg.DefaultForegroundWait {
		cfg.MaxWait = cfg.DefaultForegroundWait
	}
	if cfg.MaxLifetime < 0 {
		return nil, fmt.Errorf("%w: MaxLifetime cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxLifetime == 0 {
		cfg.MaxLifetime = defaultMaxLifetime
	}
	if cfg.MaxFinished < 0 {
		return nil, fmt.Errorf("%w: MaxFinished cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxFinished == 0 {
		cfg.MaxFinished = defaultMaxFinished
	}
	if cfg.MaxQueuedTurns < 0 {
		return nil, fmt.Errorf("%w: MaxQueuedTurns cannot be negative", ErrInvalidInput)
	}
	if cfg.MaxQueuedTurns == 0 {
		cfg.MaxQueuedTurns = defaultMaxQueuedTurns
	}
	if cfg.Store == nil {
		cfg.Store = session.NewMemory()
	}

	profiles := make(map[string]Profile, len(cfg.Profiles))
	for i := range cfg.Profiles {
		p, err := validateProfile(cfg.Profiles[i])
		if err != nil {
			return nil, err
		}
		if _, exists := profiles[p.Name]; exists {
			return nil, fmt.Errorf("%w: %s", ErrProfileExists, p.Name)
		}
		profiles[p.Name] = p
	}

	if cfg.Dynamic != nil {
		dynCopy := *cfg.Dynamic
		if dynCopy.MaxProfiles < 0 {
			return nil, fmt.Errorf("%w: Dynamic.MaxProfiles cannot be negative", ErrInvalidInput)
		}
		if dynCopy.MaxProfiles == 0 {
			dynCopy.MaxProfiles = defaultDynamicMax
		}
		if dynCopy.MaxBudget.MaxSteps < 0 || dynCopy.MaxBudget.MaxToolCalls < 0 ||
			dynCopy.MaxBudget.MaxTotalTokens < 0 || dynCopy.MaxBudget.MaxDuration < 0 {
			return nil, fmt.Errorf("%w: Dynamic.MaxBudget limits cannot be negative", ErrInvalidInput)
		}
		if err := validateToolSlice(dynCopy.AllowedTools); err != nil {
			return nil, fmt.Errorf("%w: Dynamic.AllowedTools: %w", ErrInvalidProfile, err)
		}
		dynCopy.AllowedTools = slices.Clone(dynCopy.AllowedTools)
		dynCopy.AllowedToolNames = slices.Clone(dynCopy.AllowedToolNames)
		cfg.Dynamic = &dynCopy
	}

	return &Manager{
		cfg:             cfg,
		profiles:        profiles,
		dynamicProfiles: make(map[string]Profile),
		subagents:       make(map[string]*managedSubagent),
	}, nil
}

// Spawn creates and starts a managed subagent using the named profile.
func (m *Manager) Spawn(ctx context.Context, input SpawnInput) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	profileName := strings.TrimSpace(input.Profile)
	if profileName == "" {
		return Snapshot{}, fmt.Errorf("%w: profile is required", ErrInvalidInput)
	}
	if strings.TrimSpace(input.Prompt) == "" {
		return Snapshot{}, fmt.Errorf("%w: prompt is required", ErrInvalidInput)
	}
	if input.Wait < 0 {
		return Snapshot{}, fmt.Errorf("%w: wait cannot be negative", ErrInvalidInput)
	}
	if !input.Workspace.valid() {
		return Snapshot{}, fmt.Errorf("%w: invalid workspace mode %q", ErrInvalidInput, input.Workspace)
	}

	parentCtxInfo, hasParentSubagent := subagentContextFromContext(ctx)
	ancestry, hasAncestry := agent.AncestryFromContext(ctx)
	parentCallID, _ := agent.CallIDFromContext(ctx)
	var parentSessionID string
	if sess, ok := session.FromContext(ctx); ok {
		parentSessionID = sess.ID
	} else if hasAncestry {
		parentSessionID = ancestry.ParentSessionID
	}

	agentChildDepth := 0
	if hasAncestry {
		agentChildDepth = ancestry.Depth + 1
	}
	managedChildDepth := 1
	if hasParentSubagent {
		managedChildDepth = parentCtxInfo.depth + 1
	}
	effectiveDepth := max(agentChildDepth, managedChildDepth)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Snapshot{}, ErrClosed
	}
	profile, ok := m.lookupProfileLocked(profileName)
	if !ok {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("%w: %s", ErrUnknownProfile, profileName)
	}
	if hasParentSubagent {
		if parent := m.subagents[parentCtxInfo.subagentID]; parent != nil && parent.cancelRequested {
			m.mu.Unlock()
			return Snapshot{}, ErrSubagentCanceled
		}
	}
	if effectiveDepth > m.cfg.MaxDepth {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("%w (%w): depth %d exceeds max %d", ErrMaxDepthExceeded, agent.ErrMaxDepthExceeded, effectiveDepth, m.cfg.MaxDepth)
	}

	wsMode := profile.Workspace
	if input.Workspace != "" {
		wsMode = input.Workspace
	}
	if wsMode == "" {
		wsMode = WorkspaceInherit
	}
	if hasParentSubagent && wsMode == WorkspaceInherit {
		if wsErr := m.checkAncestorWorktreeStateLocked(parentCtxInfo.subagentID, ""); wsErr != nil {
			m.mu.Unlock()
			return Snapshot{}, wsErr
		}
	}
	if profile.isDynamic && wsMode == WorkspaceWorktree && (m.cfg.Dynamic == nil || !m.cfg.Dynamic.AllowWorktree) {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("%w: worktree workspace is not permitted for dynamic profile %q", ErrCapabilityDenied, profile.Name)
	}
	if wsMode == WorkspaceWorktree && m.cfg.Workspace == nil {
		m.mu.Unlock()
		return Snapshot{}, ErrWorktreeUnsupported
	}
	if profile.Model == nil && m.cfg.DefaultModel == nil && m.cfg.RunHooks == nil {
		m.mu.Unlock()
		return Snapshot{}, ErrModelRequired
	}

	m.pruneFinishedLocked()
	if m.totalSpawns+m.reservedSpawns >= m.cfg.MaxTotalSpawns {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("%w: limit %d", ErrSpawnLimit, m.cfg.MaxTotalSpawns)
	}
	running := m.runningCountLocked() + m.reservedActive
	if running >= m.cfg.MaxConcurrent {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("%w: %d running", ErrConcurrencyLimit, running)
	}
	m.reservedActive++
	m.reservedSpawns++
	m.mu.Unlock()

	releaseReservation := true
	defer func() {
		if releaseReservation {
			m.mu.Lock()
			m.reservedActive--
			m.reservedSpawns--
			m.mu.Unlock()
		}
	}()

	subagentID, err := newSubagentID()
	if err != nil {
		return Snapshot{}, err
	}

	title := strings.TrimSpace(input.Title)
	if title == "" {
		title = profile.Name
	}
	description := strings.TrimSpace(input.Description)
	if description == "" {
		description = profile.Description
	}

	var wsHandle WorkspaceHandle
	if m.cfg.Workspace != nil {
		wsHandle, err = m.cfg.Workspace.Prepare(ctx, WorkspaceRequest{
			SubagentID: subagentID,
			Profile:    profile.Name,
			Mode:       wsMode,
		})
		if err != nil {
			return Snapshot{}, err
		}
	} else {
		wsHandle = WorkspaceHandle{Mode: wsMode}
	}

	cleanupPreparedWorkspace := func() {
		if m.cfg.Workspace != nil && wsHandle.Isolated {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
			defer cancel()
			_ = m.cfg.Workspace.Cleanup(cleanupCtx, wsHandle)
		}
	}

	var childSession session.Session
	var createdSession bool
	if m.cfg.SessionFactory != nil {
		childSession, err = m.cfg.SessionFactory(ctx, SessionCreateRequest{
			SubagentID:       subagentID,
			ParentSubagentID: parentCtxInfo.subagentID,
			ParentSessionID:  parentSessionID,
			ParentCallID:     parentCallID,
			Profile:          profile.Name,
			Title:            title,
			Description:      description,
			Workspace:        wsHandle,
		})
		if err != nil {
			cleanupPreparedWorkspace()
			return Snapshot{}, fmt.Errorf("subagent: create session: %w", err)
		}
		createdSession = true
	}
	if strings.TrimSpace(childSession.ID) == "" {
		childSession.ID = subagentID
	}

	cleanupPreparedSession := func() error {
		if createdSession && m.cfg.SessionCleanup != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
			defer cancel()
			if rollbackErr := m.cfg.SessionCleanup(cleanupCtx, childSession); rollbackErr != nil {
				return fmt.Errorf("subagent: rollback session %q: %w", childSession.ID, rollbackErr)
			}
		}
		return nil
	}

	childTools, err := m.resolveChildTools(ctx, subagentID, parentSessionID, profile, wsHandle)
	if err != nil {
		rollbackErr := cleanupPreparedSession()
		cleanupPreparedWorkspace()
		if rollbackErr != nil {
			return Snapshot{}, errors.Join(err, rollbackErr)
		}
		return Snapshot{}, err
	}

	now := time.Now()
	baseCtx := context.WithoutCancel(ctx)
	lifeCtx, lifeCancel := m.newLifetimeContext(baseCtx)

	runDone := &runCompletion{done: make(chan struct{})}
	turn := &queuedTurn{
		prompt:            input.Prompt,
		disableForwarding: input.Background,
		done:              make(chan struct{}),
		runDone:           runDone,
	}
	s := &managedSubagent{
		id:               subagentID,
		lineageParentID:  parentCtxInfo.subagentID,
		parentSubagentID: parentCtxInfo.subagentID,
		parentSessionID:  parentSessionID,
		parentCallID:     parentCallID,
		managedDepth:     managedChildDepth,
		profile:          profile,
		title:            title,
		description:      description,
		initialPrompt:    input.Prompt,
		session:          childSession,
		tools:            childTools,
		observer:         m.cfg.Observer,
		baseCtx:          baseCtx,
		createdDone:      make(chan struct{}),
		createdAt:        now,
		updatedAt:        now,
		status:           StatusRunning,
		workspace:        wsHandle,
		workspaceActive:  wsHandle.Isolated,
		active:           true,
		lifeCtx:          lifeCtx,
		lifeCancel:       lifeCancel,
		runDone:          runDone,
		activeTurn:       turn,
	}

	m.mu.Lock()
	m.reservedActive--
	m.reservedSpawns--
	releaseReservation = false

	if m.closed {
		m.mu.Unlock()
		lifeCancel(ErrClosed)
		rollbackErr := cleanupPreparedSession()
		cleanupPreparedWorkspace()
		if rollbackErr != nil {
			return Snapshot{}, errors.Join(ErrClosed, rollbackErr)
		}
		return Snapshot{}, ErrClosed
	}
	if hasParentSubagent {
		if parent := m.subagents[parentCtxInfo.subagentID]; parent != nil && parent.cancelRequested {
			m.mu.Unlock()
			lifeCancel(ErrSubagentCanceled)
			rollbackErr := cleanupPreparedSession()
			cleanupPreparedWorkspace()
			if rollbackErr != nil {
				return Snapshot{}, errors.Join(ErrSubagentCanceled, rollbackErr)
			}
			return Snapshot{}, ErrSubagentCanceled
		}
		if wsMode == WorkspaceInherit {
			childDir := workspacePathForHandle(wsHandle)
			if wsErr := m.checkAncestorWorktreeStateLocked(parentCtxInfo.subagentID, childDir); wsErr != nil {
				m.mu.Unlock()
				lifeCancel(wsErr)
				rollbackErr := cleanupPreparedSession()
				cleanupPreparedWorkspace()
				if rollbackErr != nil {
					return Snapshot{}, errors.Join(wsErr, rollbackErr)
				}
				return Snapshot{}, wsErr
			}
		}
	}

	m.subagents[subagentID] = s
	m.totalSpawns++
	if hasParentSubagent {
		if parent := m.subagents[parentCtxInfo.subagentID]; parent != nil {
			parent.children = append(parent.children, subagentID)
		}
	}
	startSnap := s.snapshotLocked()
	m.wg.Add(1)
	m.mu.Unlock()

	// Emit EventCreated synchronously before launching the child goroutine or
	// returning so observers see subagent creation strictly before any child
	// agent event or parent response referencing this subagent.
	s.emitCreated(startSnap)

	go m.runLoop(s, input.Prompt, turn, input.Background)

	if input.Background {
		return startSnap, nil
	}

	wait := m.effectiveForegroundWait(input.Wait)
	return m.waitTurnOrPromote(ctx, s, turn, wait)
}

// Send delivers a follow-up prompt to an existing subagent. When the subagent
// is running, the prompt is queued in FIFO order; when idle, a new turn is
// started using the subagent's existing session and store.
func (m *Manager) Send(ctx context.Context, input SendInput) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	id := strings.TrimSpace(input.SubagentID)
	if id == "" {
		return Snapshot{}, fmt.Errorf("%w: subagent_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(input.Prompt) == "" {
		return Snapshot{}, fmt.Errorf("%w: prompt is required", ErrInvalidInput)
	}
	if input.Wait < 0 {
		return Snapshot{}, fmt.Errorf("%w: wait cannot be negative", ErrInvalidInput)
	}

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return Snapshot{}, ErrClosed
		}
		s := m.subagents[id]
		if s == nil {
			m.mu.Unlock()
			return Snapshot{}, fmt.Errorf("%w: %s", ErrSubagentNotFound, id)
		}
		if s.workspaceCleaning {
			m.mu.Unlock()
			return Snapshot{}, ErrWorkspaceActive
		}
		if s.workspaceCleaned {
			m.mu.Unlock()
			return Snapshot{}, fmt.Errorf("%w: workspace for %s has been cleaned up", ErrInvalidInput, id)
		}
		if s.workspace.Mode == WorkspaceInherit {
			if wsErr := m.checkInheritedWorkspaceLocked(s); wsErr != nil {
				m.mu.Unlock()
				return Snapshot{}, wsErr
			}
		}
		if s.exiting {
			var doneCh chan struct{}
			if s.runDone != nil {
				doneCh = s.runDone.done
			}
			m.mu.Unlock()
			if doneCh == nil {
				continue
			}
			select {
			case <-doneCh:
				continue
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
		}
		if s.waking {
			wakeCh := s.wakeDone
			m.mu.Unlock()
			if wakeCh == nil {
				continue
			}
			select {
			case <-wakeCh:
				continue
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
		}

		if s.active {
			if len(s.queue) >= m.cfg.MaxQueuedTurns {
				m.mu.Unlock()
				return Snapshot{}, fmt.Errorf("%w: limit %d", ErrQueueLimit, m.cfg.MaxQueuedTurns)
			}
			qt := &queuedTurn{
				prompt:            input.Prompt,
				disableForwarding: input.Background,
				done:              make(chan struct{}),
				runDone:           s.runDone,
			}
			s.queue = append(s.queue, qt)
			s.updatedAt = time.Now()
			snap := s.snapshotLocked()
			m.mu.Unlock()

			if input.Background {
				return snap, nil
			}
			wait := m.effectiveForegroundWait(input.Wait)
			return m.waitTurnOrPromote(ctx, s, qt, wait)
		}

		running := m.runningCountLocked() + m.reservedActive
		if running >= m.cfg.MaxConcurrent {
			m.mu.Unlock()
			return Snapshot{}, fmt.Errorf("%w: %d running", ErrConcurrencyLimit, running)
		}
		needReprepare := s.workspace.Mode == WorkspaceWorktree && !s.workspaceActive
		wakeCh := make(chan struct{})
		wakeCtx, wakeCancel := context.WithCancelCause(ctx)
		s.waking = true
		s.wakeCanceled = false
		s.wakeDone = wakeCh
		s.wakeCancel = wakeCancel
		m.reservedActive++
		m.mu.Unlock()

		var wsHandle WorkspaceHandle
		var wsErr error
		cleanupWakeWorkspace := func() error {
			if !needReprepare || m.cfg.Workspace == nil {
				return nil
			}
			cleanupCtx, cancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
			defer cancel()
			return m.cfg.Workspace.Cleanup(cleanupCtx, wsHandle)
		}

		rollbackWake := func(origErr, cleanupErr error) error {
			m.mu.Lock()
			m.reservedActive--
			s.waking = false
			wasWakeCanceled := s.wakeCanceled
			s.wakeCanceled = false
			s.wakeCancel = nil
			if s.wakeDone == wakeCh {
				s.wakeDone = nil
			}
			if cleanupErr != nil {
				s.workspace = wsHandle
				s.workspace.Retained = true
				s.workspaceActive = true
				s.workspaceCleaned = true
				s.workspaceDirty = false
				s.workspaceCommits = 0
				s.workspaceSummary = fmt.Sprintf("cleanup failed (retryable): %v", cleanupErr)
				s.updatedAt = time.Now()
			}
			closed := m.closed
			m.mu.Unlock()
			wakeCancel(nil)
			close(wakeCh)
			var abortErr error
			switch {
			case closed:
				abortErr = ErrClosed
			case wasWakeCanceled:
				abortErr = ErrSubagentCanceled
			default:
				abortErr = origErr
			}
			if cleanupErr != nil {
				if abortErr != nil {
					return errors.Join(abortErr, cleanupErr)
				}
				return cleanupErr
			}
			return abortErr
		}

		if needReprepare {
			if m.cfg.Workspace == nil {
				return Snapshot{}, rollbackWake(ErrWorktreeUnsupported, nil)
			}
			wsHandle, wsErr = m.cfg.Workspace.Prepare(wakeCtx, WorkspaceRequest{
				SubagentID: s.id,
				Profile:    s.profile.Name,
				Mode:       WorkspaceWorktree,
			})
			if wsErr != nil {
				return Snapshot{}, rollbackWake(wsErr, nil)
			}
		}

		var rebuiltTools []tool.Tool
		if needReprepare {
			var toolErr error
			rebuiltTools, toolErr = m.resolveChildTools(wakeCtx, s.id, s.parentSessionID, s.profile, wsHandle)
			if toolErr != nil {
				cleanupErr := cleanupWakeWorkspace()
				return Snapshot{}, rollbackWake(toolErr, cleanupErr)
			}
		}

		m.mu.Lock()
		if m.closed || s.wakeCanceled {
			m.mu.Unlock()
			cleanupErr := cleanupWakeWorkspace()
			return Snapshot{}, rollbackWake(ErrSubagentCanceled, cleanupErr)
		}
		// Another caller or cleanup may have modified s while we were unlocked.
		if s.active || s.exiting || s.workspaceCleaning || s.workspaceCleaned {
			m.mu.Unlock()
			cleanupErr := cleanupWakeWorkspace()
			if rbErr := rollbackWake(nil, cleanupErr); rbErr != nil {
				return Snapshot{}, rbErr
			}
			continue
		}
		m.reservedActive--
		s.waking = false
		s.wakeCanceled = false
		s.wakeCancel = nil
		if s.wakeDone == wakeCh {
			s.wakeDone = nil
		}
		if s.workspace.Mode == WorkspaceInherit {
			if wsErr := m.checkInheritedWorkspaceLocked(s); wsErr != nil {
				m.mu.Unlock()
				wakeCancel(nil)
				close(wakeCh)
				return Snapshot{}, wsErr
			}
		}

		if needReprepare {
			s.workspace = wsHandle
			s.workspaceActive = wsHandle.Isolated
			s.workspaceDirty = false
			s.workspaceCommits = 0
			s.workspaceSummary = ""
			s.tools = rebuiltTools
		}

		baseCtx := context.WithoutCancel(ctx)
		lifeCtx, lifeCancel := m.newLifetimeContext(baseCtx)
		runDone := &runCompletion{done: make(chan struct{})}
		turn := &queuedTurn{
			prompt:            input.Prompt,
			disableForwarding: input.Background,
			done:              make(chan struct{}),
			runDone:           runDone,
		}

		s.baseCtx = baseCtx
		s.lifeCtx = lifeCtx
		s.lifeCancel = lifeCancel
		s.runDone = runDone
		s.activeTurn = turn
		s.status = StatusRunning
		s.promoted = false
		s.cancelRequested = false
		s.active = true
		s.exiting = false
		s.finishedAt = nil
		s.errMsg = ""
		s.updatedAt = time.Now()
		snap := s.snapshotLocked()
		m.wg.Add(1)
		m.mu.Unlock()
		wakeCancel(nil)
		close(wakeCh)

		s.emitEvent(Event{
			Kind:     EventUpdated,
			Turn:     s.turn,
			Snapshot: &snap,
		})

		go m.runLoop(s, input.Prompt, turn, input.Background)

		if input.Background {
			return snap, nil
		}
		wait := m.effectiveForegroundWait(input.Wait)
		return m.waitTurnOrPromote(ctx, s, turn, wait)
	}
}

// Wait blocks until the specified subagents satisfy Mode ("all" or "any"),
// Timeout elapses, or ctx is canceled.
func (m *Manager) Wait(ctx context.Context, input WaitInput) (WaitResult, error) {
	if len(input.SubagentIDs) == 0 {
		return WaitResult{}, fmt.Errorf("%w: at least one subagent_id is required", ErrInvalidInput)
	}
	mode := strings.TrimSpace(input.Mode)
	if mode == "" {
		mode = "all"
	}
	if mode != "all" && mode != "any" {
		return WaitResult{}, fmt.Errorf("%w: invalid wait mode %q (want all or any)", ErrInvalidInput, mode)
	}
	if input.Timeout < 0 {
		return WaitResult{}, fmt.Errorf("%w: timeout cannot be negative", ErrInvalidInput)
	}
	timeout := input.Timeout
	if timeout == 0 {
		timeout = min(defaultWaitWindow, m.cfg.MaxWait)
	}
	if timeout > m.cfg.MaxWait {
		timeout = m.cfg.MaxWait
	}

	ids := make([]string, 0, len(input.SubagentIDs))
	seen := make(map[string]struct{}, len(input.SubagentIDs))
	for _, raw := range input.SubagentIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return WaitResult{}, fmt.Errorf("%w: subagent_id cannot be blank", ErrInvalidInput)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	scan, err := m.scanWaitTargets(ids, nil)
	if err != nil {
		return WaitResult{}, err
	}
	if m.waitScanHook != nil {
		m.waitScanHook()
	}

	if (mode == "any" && scan.anyDone) || (mode == "all" && scan.allDone) {
		return m.buildWaitResult(scan.targets, mode, false), nil
	}

	if err := ctx.Err(); err != nil {
		return m.buildWaitResult(scan.targets, mode, true), err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		if len(scan.waitChans) == 0 {
			return m.buildWaitResult(scan.targets, mode, false), nil
		}

		if mode == "all" {
			ch := scan.waitChans[0]
			select {
			case <-ch:
			case <-timer.C:
				scan, _ = m.scanWaitTargets(ids, scan.targets)
				if scan.allDone {
					return m.buildWaitResult(scan.targets, mode, false), nil
				}
				return m.buildWaitResult(scan.targets, mode, true), nil
			case <-ctx.Done():
				return m.buildWaitResult(scan.targets, mode, true), ctx.Err()
			}
		} else {
			// Mode == "any": wait on timer.C, optional ctx.Done(), and every active wait channel.
			cases := make([]reflect.SelectCase, 0, len(scan.waitChans)+2)
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)})
			ctxIdx := -1
			if ctxDone := ctx.Done(); ctxDone != nil {
				ctxIdx = len(cases)
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctxDone)})
			}
			for _, ch := range scan.waitChans {
				cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)})
			}
			chosen, _, _ := reflect.Select(cases)
			switch {
			case chosen == 0:
				scan, _ = m.scanWaitTargets(ids, scan.targets)
				if scan.anyDone {
					return m.buildWaitResult(scan.targets, mode, false), nil
				}
				return m.buildWaitResult(scan.targets, mode, true), nil
			case ctxIdx >= 0 && chosen == ctxIdx:
				return m.buildWaitResult(scan.targets, mode, true), ctx.Err()
			}
		}

		scan, _ = m.scanWaitTargets(ids, scan.targets)
		if (mode == "any" && scan.anyDone) || (mode == "all" && scan.allDone) {
			return m.buildWaitResult(scan.targets, mode, false), nil
		}
	}
}

// Status returns a snapshot of a single tracked subagent.
func (m *Manager) Status(id string) (Snapshot, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return Snapshot{}, fmt.Errorf("%w: subagent_id is required", ErrInvalidInput)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subagents[trimmed]
	if s == nil {
		return Snapshot{}, fmt.Errorf("%w: %s", ErrSubagentNotFound, trimmed)
	}
	return s.snapshotLocked(), nil
}

// List returns snapshots of all tracked subagents, oldest first.
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	snapshots := make([]Snapshot, 0, len(m.subagents))
	for _, s := range m.subagents {
		snapshots = append(snapshots, s.snapshotLocked())
	}
	m.mu.Unlock()

	sort.Slice(snapshots, func(i, j int) bool {
		if snapshots[i].CreatedAt.Equal(snapshots[j].CreatedAt) {
			return snapshots[i].SubagentID < snapshots[j].SubagentID
		}
		return snapshots[i].CreatedAt.Before(snapshots[j].CreatedAt)
	})
	return snapshots
}

// EffectiveWorkspace resolves the workspace mode that Spawn would use for
// profileName with an optional requested override. It returns ("", false) when
// profileName is unknown or requested is not a valid WorkspaceMode.
func (m *Manager) EffectiveWorkspace(profileName string, requested WorkspaceMode) (WorkspaceMode, bool) {
	if m == nil || !requested.valid() {
		return "", false
	}
	name := strings.TrimSpace(profileName)
	if name == "" {
		return "", false
	}
	m.mu.Lock()
	profile, ok := m.lookupProfileLocked(name)
	m.mu.Unlock()
	if !ok {
		return "", false
	}
	if requested != "" {
		return requested, true
	}
	if profile.Workspace == "" {
		return WorkspaceInherit, true
	}
	return profile.Workspace, true
}

// SendRequiresWorktreePrepare reports whether sending to id may provision or
// mutate an isolated worktree workspace. It fails closed (returns true) when
// id is blank or cannot be resolved, and returns true for any subagent using
// WorkspaceWorktree regardless of active state to avoid TOCTOU races between
// permission checks and Send execution.
func (m *Manager) SendRequiresWorktreePrepare(id string) bool {
	if m == nil {
		return true
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subagents[trimmed]
	if s == nil {
		return true
	}
	return s.workspace.Mode == WorkspaceWorktree
}

// Cancel cancels the target subagent and recursively cancels all of its
// descendant subagents, clearing any queued follow-ups.
func (m *Manager) Cancel(id string) (Snapshot, error) {
	snap, _, err := m.cancelTree(id)
	return snap, err
}

func (m *Manager) cancelTree(id string) (Snapshot, []string, error) {
	return m.cancelTreeForTurn(id, nil)
}

func (m *Manager) cancelTreeForTurn(id string, expectedTurn *queuedTurn) (Snapshot, []string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return Snapshot{}, nil, fmt.Errorf("%w: subagent_id is required", ErrInvalidInput)
	}

	m.mu.Lock()
	root := m.subagents[trimmed]
	if root == nil {
		m.mu.Unlock()
		return Snapshot{}, nil, fmt.Errorf("%w: %s", ErrSubagentNotFound, trimmed)
	}
	if expectedTurn != nil {
		if isChannelClosed(expectedTurn.done) {
			snap := root.snapshotLocked()
			m.mu.Unlock()
			return snap, nil, nil
		}
		for i, queued := range root.queue {
			if queued != expectedTurn {
				continue
			}
			root.queue = append(root.queue[:i], root.queue[i+1:]...)
			expectedTurn.canceled = true
			expectedTurn.snapshot = root.snapshotLocked()
			expectedTurn.err = context.Canceled
			m.mu.Unlock()
			close(expectedTurn.done)
			return expectedTurn.snapshot, nil, nil
		}
		if root.activeTurn != expectedTurn || (expectedTurn.runDone != nil && root.runDone != expectedTurn.runDone) {
			snap := root.snapshotLocked()
			m.mu.Unlock()
			return snap, nil, nil
		}
	}

	visited := map[string]bool{trimmed: true}
	queue := []*managedSubagent{root}
	targets := make([]*managedSubagent, 0, 4)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		targets = append(targets, cur)
		for _, childID := range cur.children {
			if visited[childID] {
				continue
			}
			visited[childID] = true
			if child := m.subagents[childID]; child != nil {
				queue = append(queue, child)
			}
		}
		// Defensive scan in case a child link exists via parentSubagentID.
		for candidateID, candidate := range m.subagents {
			if !visited[candidateID] && candidate.parentSubagentID == cur.id {
				visited[candidateID] = true
				queue = append(queue, candidate)
			}
		}
	}

	var cancelFns []context.CancelCauseFunc
	var waitDone []chan struct{}
	var clearedTurns []*queuedTurn
	canceledIDs := make([]string, 0, len(targets))

	for _, t := range targets {
		if len(t.queue) > 0 {
			snap := t.snapshotLocked()
			clearedTurns = append(clearedTurns, t.queue...)
			for _, qt := range t.queue {
				qt.canceled = true
				qt.snapshot = snap
				qt.err = ErrSubagentCanceled
			}
			t.queue = nil
		}
		if t.active || t.exiting || t.waking {
			t.cancelRequested = true
			canceledIDs = append(canceledIDs, t.id)
			if t.waking {
				t.wakeCanceled = true
				t.status = StatusCanceled
				t.errMsg = ErrSubagentCanceled.Error()
				t.updatedAt = time.Now()
				if t.wakeCancel != nil {
					cancelFns = append(cancelFns, t.wakeCancel)
				}
				if t.wakeDone != nil {
					waitDone = append(waitDone, t.wakeDone)
				}
			}
			if rc := t.getRunCancel(); rc != nil {
				cancelFns = append(cancelFns, rc)
			}
			if t.lifeCancel != nil {
				cancelFns = append(cancelFns, t.lifeCancel)
			}
			if t.runDone != nil {
				waitDone = append(waitDone, t.runDone.done)
			}
		}
	}
	m.mu.Unlock()

	for _, qt := range clearedTurns {
		close(qt.done)
	}
	for _, fn := range cancelFns {
		fn(ErrSubagentCanceled)
	}

	if len(waitDone) > 0 {
		timer := time.NewTimer(defaultCancelWait)
		defer timer.Stop()
	waitLoop:
		for _, ch := range waitDone {
			if ch == nil {
				continue
			}
			select {
			case <-ch:
			case <-timer.C:
				break waitLoop
			}
		}
	}

	m.mu.Lock()
	snap := root.snapshotLocked()
	m.mu.Unlock()
	return snap, canceledIDs, nil
}

// CleanupWorkspace removes a retained workspace for a finished subagent.
func (m *Manager) CleanupWorkspace(ctx context.Context, id string) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return Snapshot{}, fmt.Errorf("%w: subagent_id is required", ErrInvalidInput)
	}

	m.mu.Lock()
	s := m.subagents[trimmed]
	if s == nil {
		m.mu.Unlock()
		return Snapshot{}, fmt.Errorf("%w: %s", ErrSubagentNotFound, trimmed)
	}
	if s.active || s.exiting || s.waking || s.workspaceCleaning {
		m.mu.Unlock()
		return Snapshot{}, ErrWorkspaceActive
	}
	if !s.workspaceActive {
		snap := s.snapshotLocked()
		m.mu.Unlock()
		return snap, nil
	}
	if s.workspace.Isolated && m.hasActiveDescendantInWorktreeLocked(s, s.workspace) {
		m.mu.Unlock()
		return Snapshot{}, ErrWorkspaceActive
	}
	handle := s.workspace
	cleanRes := &cleanCompletion{done: make(chan struct{})}
	s.exiting = true
	s.workspaceCleaning = true
	s.cleanResult = cleanRes
	m.mu.Unlock()

	var cleanupErr error
	if m.cfg.Workspace != nil && handle.Isolated {
		cleanupErr = m.cfg.Workspace.Cleanup(ctx, handle)
	}

	m.mu.Lock()
	s.exiting = false
	s.workspaceCleaning = false
	if s.cleanResult == cleanRes {
		s.cleanResult = nil
	}
	if cleanupErr != nil {
		if errors.Is(cleanupErr, errPartialWorkspaceCleanup) {
			s.workspace.Retained = true
			s.workspaceActive = true
			s.workspaceCleaned = true
			s.workspaceSummary = fmt.Sprintf("cleanup failed (retryable): %v", cleanupErr)
			s.updatedAt = time.Now()
			m.propagateCleanedToDescendantsLocked(s)
		}
		cleanRes.snapshot = s.snapshotLocked()
		m.mu.Unlock()
		close(cleanRes.done)
		return Snapshot{}, cleanupErr
	}
	s.workspace.Retained = false
	s.workspaceActive = false
	s.workspaceCleaned = true
	s.workspaceDirty = false
	s.workspaceCommits = 0
	s.workspaceSummary = "cleaned"
	s.updatedAt = time.Now()
	m.propagateCleanedToDescendantsLocked(s)
	snap := s.snapshotLocked()
	cleanRes.snapshot = snap
	m.mu.Unlock()
	close(cleanRes.done)

	s.emitEvent(Event{
		Kind:     EventUpdated,
		Turn:     s.turn,
		Snapshot: &snap,
	})
	return snap, nil
}

// Close stops accepting new subagent spawns/sends, cancels every active
// subagent and descendant, and waits for all worker goroutines to exit.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	var cancelFns []context.CancelCauseFunc
	var clearedTurns []*queuedTurn
	var wakeDone []chan struct{}
	for _, s := range m.subagents {
		if len(s.queue) > 0 {
			snap := s.snapshotLocked()
			for _, qt := range s.queue {
				qt.canceled = true
				qt.snapshot = snap
				qt.err = ErrClosed
			}
			clearedTurns = append(clearedTurns, s.queue...)
			s.queue = nil
		}
		if s.active || s.exiting || s.waking {
			s.cancelRequested = true
			if s.waking {
				s.wakeCanceled = true
				s.status = StatusCanceled
				s.errMsg = ErrClosed.Error()
				s.updatedAt = time.Now()
				if s.wakeCancel != nil {
					cancelFns = append(cancelFns, s.wakeCancel)
				}
				if s.wakeDone != nil {
					wakeDone = append(wakeDone, s.wakeDone)
				}
			}
			if rc := s.getRunCancel(); rc != nil {
				cancelFns = append(cancelFns, rc)
			}
			if s.lifeCancel != nil {
				cancelFns = append(cancelFns, s.lifeCancel)
			}
		}
	}
	m.mu.Unlock()

	for _, qt := range clearedTurns {
		close(qt.done)
	}
	for _, fn := range cancelFns {
		fn(ErrClosed)
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		for _, ch := range wakeDone {
			if ch != nil {
				<-ch
			}
		}
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) runLoop(s *managedSubagent, prompt string, curTurn *queuedTurn, disableForwarding bool) {
	defer m.wg.Done()

	var (
		activeTurn         = curTurn
		activeTurnCancel   = disableForwarding
		lastFinishReason   llm.FinishReason
		lastTurnUsage      llm.Usage
		finalStatus        Status
		finalError         string
		drainedQueuedTurns []*queuedTurn
	)

	for {
		m.mu.Lock()
		s.turn++
		turn := s.turn
		s.updatedAt = time.Now()
		turnStartSnap := s.snapshotLocked()
		m.mu.Unlock()

		s.emitEvent(Event{
			Kind:     EventTurnStarted,
			Turn:     turn,
			Prompt:   prompt,
			Snapshot: &turnStartSnap,
		})

		resp, runErr := m.executeTurn(s, prompt, turn, activeTurnCancel)
		lastTurnUsage = llm.Usage{}
		lastFinishReason = ""
		if resp != nil {
			lastTurnUsage = resp.Usage
			lastFinishReason = resp.FinishReason
		}

		m.mu.Lock()
		now := time.Now()
		s.updatedAt = now
		if resp != nil {
			s.steps += resp.Steps
			s.calls += len(resp.ToolCalls)
			s.usage = addUsage(s.usage, resp.Usage)
			if resp.Text != "" || runErr == nil {
				s.output = resp.Text
			}
		}

		turnSucceeded := runErr == nil && !s.cancelRequested
		switch {
		case s.cancelRequested:
			finalStatus = StatusCanceled
			finalError = ErrSubagentCanceled.Error()
		case runErr != nil && isCanceledError(s.lifeCtx, runErr):
			finalStatus = StatusCanceled
			finalError = runErr.Error()
		case runErr != nil:
			finalStatus = StatusFailed
			finalError = runErr.Error()
		default:
			finalStatus = StatusCompleted
			finalError = ""
		}
		s.errMsg = finalError

		if turnSucceeded && !m.closed && len(s.queue) > 0 {
			nextQT := s.queue[0]
			s.queue = s.queue[1:]
			s.activeTurn = nextQT
			turnSnap := s.snapshotLocked()
			if activeTurn != nil {
				activeTurn.snapshot = turnSnap
				activeTurn.err = nil
			}
			m.mu.Unlock()

			s.emitEvent(Event{
				Kind:         EventTurnCompleted,
				Turn:         turn,
				Snapshot:     &turnSnap,
				FinishReason: lastFinishReason,
				Usage:        lastTurnUsage,
			})
			if activeTurn != nil {
				close(activeTurn.done)
			}

			prompt = nextQT.prompt
			activeTurn = nextQT
			activeTurnCancel = nextQT.disableForwarding
			continue
		}

		if len(s.queue) > 0 {
			for _, qt := range s.queue {
				qt.canceled = true
			}
			drainedQueuedTurns = append(drainedQueuedTurns, s.queue...)
			s.queue = nil
		}
		s.exiting = true
		wsHandle := s.workspace
		turnSnap := s.snapshotLocked()
		m.mu.Unlock()

		s.emitEvent(Event{
			Kind:         EventTurnCompleted,
			Turn:         turn,
			Snapshot:     &turnSnap,
			FinishReason: lastFinishReason,
			Usage:        lastTurnUsage,
			Error:        finalError,
		})

		wsActive := false
		wsCleaned := false
		var wsSummary WorkspaceSummary
		if m.cfg.Workspace != nil && wsHandle.Isolated {
			m.mu.Lock()
			sharedByDescendant := m.hasActiveDescendantInWorktreeLocked(s, wsHandle)
			if !sharedByDescendant {
				s.workspaceCleaning = true
			}
			m.mu.Unlock()

			inspectCtx, cancelInspect := context.WithTimeout(context.Background(), defaultCleanupTimeout)
			summary, inspectErr := m.cfg.Workspace.Inspect(inspectCtx, wsHandle)
			cancelInspect()

			switch {
			case sharedByDescendant:
				wsHandle.Retained = true
				wsActive = true
				if inspectErr == nil {
					wsSummary = summary
					if wsSummary.Summary == "" {
						wsSummary.Summary = "retained (active descendant shares worktree)"
					} else {
						wsSummary.Summary += " (retained: active descendant)"
					}
				} else {
					wsSummary = WorkspaceSummary{
						Summary: fmt.Sprintf("retained (active descendant; inspect failed: %v)", inspectErr),
					}
				}
			case inspectErr == nil && !summary.Dirty && summary.CommitsAhead == 0:
				cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), defaultCleanupTimeout)
				cleanupErr := m.cfg.Workspace.Cleanup(cleanupCtx, wsHandle)
				cancelCleanup()
				if cleanupErr == nil {
					wsHandle.Retained = false
					wsActive = false
					wsSummary = summary
				} else {
					wsHandle.Retained = true
					wsActive = true
					wsCleaned = errors.Is(cleanupErr, errPartialWorkspaceCleanup)
					wsSummary = WorkspaceSummary{
						Dirty:        summary.Dirty,
						CommitsAhead: summary.CommitsAhead,
						Summary:      fmt.Sprintf("cleanup failed (retryable): %v", cleanupErr),
					}
				}
			default:
				wsHandle.Retained = true
				wsActive = true
				if inspectErr == nil {
					wsSummary = summary
				} else {
					wsSummary = WorkspaceSummary{
						Summary: fmt.Sprintf("retained (inspect failed: %v)", inspectErr),
					}
				}
			}
		}

		m.mu.Lock()
		s.workspace = wsHandle
		s.workspaceActive = wsActive
		s.workspaceCleaning = false
		if wsCleaned {
			s.workspaceCleaned = true
		}
		if wsHandle.Isolated {
			s.workspaceDirty = wsSummary.Dirty
			s.workspaceCommits = wsSummary.CommitsAhead
			s.workspaceSummary = wsSummary.Summary
			if !wsActive || wsCleaned {
				m.propagateCleanedToDescendantsLocked(s)
			}
		}
		finishedAt := time.Now()
		s.finishedAt = &finishedAt
		s.updatedAt = finishedAt
		s.status = finalStatus
		if s.lifeCancel != nil {
			s.lifeCancel(nil)
		}
		finalSnap := s.snapshotLocked()
		m.mu.Unlock()

		var terminalKind EventKind
		switch finalStatus {
		case StatusCompleted:
			terminalKind = EventCompleted
		case StatusCanceled:
			terminalKind = EventCanceled
		default:
			terminalKind = EventFailed
		}
		s.emitEvent(Event{
			Kind:         terminalKind,
			Turn:         turn,
			Snapshot:     &finalSnap,
			FinishReason: lastFinishReason,
			Usage:        finalSnap.Usage,
			Error:        finalError,
		})

		m.mu.Lock()
		s.active = false
		s.exiting = false
		s.activeTurn = nil
		finalSnap = s.snapshotLocked()
		runDone := s.runDone
		if runDone != nil {
			runDone.snapshot = finalSnap
		}
		if activeTurn != nil {
			activeTurn.snapshot = finalSnap
			activeTurn.err = nil
		}
		if len(drainedQueuedTurns) > 0 {
			var drainedErr error
			switch {
			case m.closed:
				drainedErr = ErrClosed
			case finalStatus == StatusCanceled:
				drainedErr = ErrSubagentCanceled
			default:
				drainedErr = fmt.Errorf("subagent: queued turn aborted: %s", finalError)
			}
			for _, qt := range drainedQueuedTurns {
				qt.snapshot = finalSnap
				qt.err = drainedErr
			}
		}
		if activeTurn != nil {
			close(activeTurn.done)
		}
		for _, qt := range drainedQueuedTurns {
			close(qt.done)
		}
		if runDone != nil {
			close(runDone.done)
		}
		m.pruneFinishedLocked()
		m.mu.Unlock()
		return
	}
}

func (m *Manager) executeTurn(s *managedSubagent, prompt string, turn int, disableForwarding bool) (*agent.Response, error) {
	turnCtx, cancelTurn := context.WithCancelCause(s.lifeCtx)
	s.setRunCancel(cancelTurn)
	defer func() {
		cancelTurn(nil)
		s.setRunCancel(nil)
	}()

	turnCtx = withSubagentContext(turnCtx, s.id, s.managedDepth)

	var hooks RunHooksResult
	if m.cfg.RunHooks != nil {
		hooks = m.cfg.RunHooks(turnCtx, RunMeta{
			SubagentID:       s.id,
			ParentSubagentID: s.lineageParentID,
			Session:          s.session,
			ParentSessionID:  s.parentSessionID,
			ParentCallID:     s.parentCallID,
			Profile:          cloneProfile(s.profile),
			Workspace:        s.workspace,
			Turn:             turn,
			Prompt:           prompt,
		})
	}

	model := hooks.Model
	if model == nil {
		model = s.profile.Model
	}
	if model == nil {
		model = m.cfg.DefaultModel
	}
	if model == nil {
		return nil, ErrModelRequired
	}

	instructions := s.profile.Instructions
	if hooks.Instructions != "" {
		instructions = hooks.Instructions
	}

	var policyList []agent.Policy
	if s.profile.isDynamic {
		if m.cfg.Dynamic != nil && m.cfg.Dynamic.Policy != nil {
			policyList = append(policyList, m.cfg.Dynamic.Policy)
		}
	} else if s.profile.Policy != nil {
		policyList = append(policyList, s.profile.Policy)
	}
	if hooks.Policy != nil {
		policyList = append(policyList, hooks.Policy)
	}
	var childPolicy agent.Policy
	if len(policyList) == 1 {
		childPolicy = policyList[0]
	} else if len(policyList) > 1 {
		childPolicy = strictPolicyChain(policyList)
	}

	approver := hooks.Approver
	if approver == nil {
		approver = s.profile.Approver
	}

	var sinks []agent.Sink
	if m.cfg.Observer != nil {
		sinks = append(sinks, agent.SinkFunc(func(ev agent.Event) {
			s.emitEvent(Event{
				Kind:       EventAgentEvent,
				Turn:       turn,
				AgentEvent: ev,
			})
		}))
	}
	if hooks.Sink != nil {
		sinks = append(sinks, hooks.Sink)
	}

	childAgent, err := agent.New(agent.Config{
		Name:             s.profile.Name,
		Description:      s.description,
		Instructions:     instructions,
		Model:            model,
		Tools:            s.tools,
		Budget:           s.profile.Budget,
		Policy:           childPolicy,
		Approver:         approver,
		Retry:            s.profile.Retry,
		MaxSubagentDepth: m.cfg.MaxDepth,
		Reasoning:        s.profile.Reasoning,
		Temperature:      s.profile.Temperature,
		MaxTokens:        s.profile.MaxTokens,
		TopP:             s.profile.TopP,
	})
	if err != nil {
		return nil, err
	}

	opts := []agent.Option{
		agent.WithStore(m.cfg.Store),
		agent.WithSession(s.session.ID, s.session.ResourceID),
		agent.WithMaxSubagentDepth(m.cfg.MaxDepth),
		agent.WithDisableEventForwarding(disableForwarding),
	}
	if len(sinks) == 1 {
		opts = append(opts, agent.WithSink(sinks[0]))
	} else if len(sinks) > 1 {
		opts = append(opts, agent.WithSink(subagentMultiSink(sinks)))
	}

	return childAgent.Generate(turnCtx, prompt, opts...)
}

func (m *Manager) waitTurnOrPromote(ctx context.Context, s *managedSubagent, qt *queuedTurn, wait time.Duration) (Snapshot, error) {
	if wait <= 0 {
		select {
		case <-qt.done:
			return qt.snapshot, qt.err
		case <-ctx.Done():
			m.handleForegroundCancel(s, qt)
			return m.statusSnapshot(s), ctx.Err()
		}
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-qt.done:
		return qt.snapshot, qt.err
	case <-timer.C:
		select {
		case <-qt.done:
			return qt.snapshot, qt.err
		default:
		}
		return m.promote(s), nil
	case <-ctx.Done():
		m.handleForegroundCancel(s, qt)
		return m.statusSnapshot(s), ctx.Err()
	}
}

func (m *Manager) handleForegroundCancel(s *managedSubagent, qt *queuedTurn) {
	_, _, _ = m.cancelTreeForTurn(s.id, qt)
}

func (m *Manager) promote(s *managedSubagent) Snapshot {
	m.mu.Lock()
	if s.status == StatusRunning && !s.promoted {
		s.promoted = true
		s.updatedAt = time.Now()
	}
	snap := s.snapshotLocked()
	turn := s.turn
	m.mu.Unlock()

	if snap.Promoted && snap.Status == StatusRunning {
		s.emitEvent(Event{
			Kind:     EventUpdated,
			Turn:     turn,
			Snapshot: &snap,
		})
	}
	return snap
}

func (m *Manager) statusSnapshot(s *managedSubagent) Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return s.snapshotLocked()
}

func (m *Manager) effectiveForegroundWait(requested time.Duration) time.Duration {
	wait := requested
	if wait <= 0 {
		wait = m.cfg.DefaultForegroundWait
	}
	if wait > 0 && m.cfg.MaxWait > 0 && wait > m.cfg.MaxWait {
		wait = m.cfg.MaxWait
	}
	return wait
}

func (m *Manager) newLifetimeContext(base context.Context) (context.Context, context.CancelCauseFunc) {
	if m.cfg.MaxLifetime <= 0 {
		return context.WithCancelCause(base)
	}
	deadline := time.Now().Add(m.cfg.MaxLifetime)
	ctx, cancel := context.WithDeadlineCause(base, deadline, fmt.Errorf("subagent: max lifetime %s exceeded", m.cfg.MaxLifetime))
	return ctx, func(cause error) {
		cancel()
		_ = cause
	}
}

func (m *Manager) resolveChildTools(ctx context.Context, subagentID, parentSessionID string, profile Profile, ws WorkspaceHandle) ([]tool.Tool, error) {
	var resolved []tool.Tool
	seen := make(map[string]struct{})
	appendUnique := func(t tool.Tool) {
		name := t.Spec().Name
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		resolved = append(resolved, t)
	}

	if profile.isDynamic {
		allowlist := m.dynamicAllowlist()
		var needBuilder []string
		for _, name := range profile.ToolNames {
			allowedTool, ok := allowlist[name]
			if !ok {
				return nil, fmt.Errorf("%w: tool %q is not in dynamic allowlist", ErrCapabilityDenied, name)
			}
			if allowedTool != nil {
				appendUnique(allowedTool)
			} else {
				needBuilder = append(needBuilder, name)
			}
		}
		if len(needBuilder) > 0 {
			if m.cfg.ToolBuilder == nil {
				return nil, fmt.Errorf("%w: tool %q cannot be built without ToolBuilder", ErrCapabilityDenied, needBuilder[0])
			}
			built, err := m.cfg.ToolBuilder(ctx, ToolBuildRequest{
				SubagentID:      subagentID,
				ParentSessionID: parentSessionID,
				Profile:         cloneProfile(profile),
				Workspace:       ws,
				RequestedTools:  slices.Clone(needBuilder),
			})
			if err != nil {
				return nil, fmt.Errorf("subagent: build tools: %w", err)
			}
			builtMap := make(map[string]tool.Tool, len(built))
			for _, t := range built {
				if !tool.IsNilTool(t) {
					builtMap[t.Spec().Name] = t
				}
			}
			for _, name := range needBuilder {
				t, ok := builtMap[name]
				if !ok {
					return nil, fmt.Errorf("%w: tool %q not provided by ToolBuilder", ErrCapabilityDenied, name)
				}
				appendUnique(t)
			}
		}
	} else {
		for _, t := range profile.Tools {
			appendUnique(t)
		}
		if len(profile.ToolNames) > 0 {
			allowlist := m.dynamicAllowlist()
			var needBuilder []string
			for _, name := range profile.ToolNames {
				if _, already := seen[name]; already {
					continue
				}
				if m.cfg.ToolBuilder != nil {
					needBuilder = append(needBuilder, name)
				} else if t, ok := allowlist[name]; ok && t != nil {
					appendUnique(t)
				} else {
					return nil, fmt.Errorf("%w: tool %q cannot be resolved", ErrInvalidProfile, name)
				}
			}
			if len(needBuilder) > 0 {
				built, err := m.cfg.ToolBuilder(ctx, ToolBuildRequest{
					SubagentID:      subagentID,
					ParentSessionID: parentSessionID,
					Profile:         cloneProfile(profile),
					Workspace:       ws,
					RequestedTools:  slices.Clone(needBuilder),
				})
				if err != nil {
					return nil, fmt.Errorf("subagent: build tools: %w", err)
				}
				builtMap := make(map[string]tool.Tool, len(built))
				for _, t := range built {
					if !tool.IsNilTool(t) {
						builtMap[t.Spec().Name] = t
					}
				}
				for _, name := range needBuilder {
					t, ok := builtMap[name]
					if !ok {
						if fallback, ok2 := allowlist[name]; ok2 && fallback != nil {
							t = fallback
						} else {
							return nil, fmt.Errorf("%w: tool %q not provided by ToolBuilder", ErrInvalidProfile, name)
						}
					}
					appendUnique(t)
				}
			}
		} else if len(profile.Tools) == 0 && m.cfg.ToolBuilder != nil {
			built, err := m.cfg.ToolBuilder(ctx, ToolBuildRequest{
				SubagentID:      subagentID,
				ParentSessionID: parentSessionID,
				Profile:         cloneProfile(profile),
				Workspace:       ws,
			})
			if err != nil {
				return nil, fmt.Errorf("subagent: build tools: %w", err)
			}
			for _, t := range built {
				if !tool.IsNilTool(t) {
					appendUnique(t)
				}
			}
		}
	}

	if profile.AllowNested {
		nestedTools, err := buildTools(m)
		if err != nil {
			return nil, fmt.Errorf("subagent: build nested tools: %w", err)
		}
		for _, t := range nestedTools {
			appendUnique(t)
		}
	}
	return resolved, nil
}

func (m *Manager) lookupProfileLocked(name string) (Profile, bool) {
	if p, ok := m.profiles[name]; ok {
		return p, true
	}
	if p, ok := m.dynamicProfiles[name]; ok {
		return p, true
	}
	return Profile{}, false
}

func (m *Manager) runningCountLocked() int {
	n := 0
	for _, s := range m.subagents {
		if s.active {
			n++
		}
	}
	return n
}

func (m *Manager) pruneFinishedLocked() {
	finished := make([]*managedSubagent, 0, len(m.subagents))
	for _, s := range m.subagents {
		if !s.active && !s.exiting && !s.waking && !s.workspaceCleaning && (!s.workspaceActive || !s.workspace.Retained) {
			finished = append(finished, s)
		}
	}
	over := len(finished) - m.cfg.MaxFinished
	if over <= 0 {
		return
	}
	sort.Slice(finished, func(i, j int) bool {
		ti := finished[i].createdAt
		if finished[i].finishedAt != nil {
			ti = *finished[i].finishedAt
		}
		tj := finished[j].createdAt
		if finished[j].finishedAt != nil {
			tj = *finished[j].finishedAt
		}
		if ti.Equal(tj) {
			return finished[i].id < finished[j].id
		}
		return ti.Before(tj)
	})
	for i := 0; i < over && i < len(finished); i++ {
		victim := finished[i]
		// Preserve parent->child cancellation reachability if a pruned parent
		// had children that are still tracked.
		if victim.parentSubagentID != "" {
			if gp := m.subagents[victim.parentSubagentID]; gp != nil {
				gp.children = append(gp.children, victim.children...)
			}
		}
		for _, childID := range victim.children {
			if child := m.subagents[childID]; child != nil && child.parentSubagentID == victim.id {
				child.parentSubagentID = victim.parentSubagentID
			}
		}
		delete(m.subagents, victim.id)
	}
}

func workspacePathForHandle(ws WorkspaceHandle) string {
	if ws.ResolvedPath != "" {
		return ws.ResolvedPath
	}
	return ws.Path
}

func (m *Manager) checkInheritedWorkspaceLocked(s *managedSubagent) error {
	childDir := workspacePathForHandle(s.workspace)
	startID := s.parentSubagentID
	if startID == "" {
		startID = s.lineageParentID
	}
	if err := m.checkAncestorWorktreeStateLocked(startID, childDir); err != nil {
		return err
	}
	if s.lineageParentID != "" && s.lineageParentID != startID {
		return m.checkAncestorWorktreeStateLocked(s.lineageParentID, childDir)
	}
	return nil
}

func (m *Manager) checkAncestorWorktreeStateLocked(startID, childDir string) error {
	visited := make(map[string]bool)
	curID := startID
	for curID != "" && !visited[curID] {
		visited[curID] = true
		owner := m.subagents[curID]
		if owner == nil {
			break
		}
		if owner.workspace.Mode == WorkspaceWorktree {
			wtDir := worktreeDir(owner.workspace)
			if childDir == "" || wtDir == "" || pathWithinDir(wtDir, childDir) {
				if owner.workspaceCleaning {
					return ErrWorkspaceActive
				}
				if owner.workspaceCleaned || !owner.workspaceActive {
					return fmt.Errorf("%w: parent workspace %s has been cleaned up", ErrInvalidInput, owner.id)
				}
			}
		}
		nextID := owner.parentSubagentID
		if nextID == "" {
			nextID = owner.lineageParentID
		}
		curID = nextID
	}
	return nil
}

func (m *Manager) propagateCleanedToDescendantsLocked(root *managedSubagent) {
	if root == nil || root.workspace.Mode != WorkspaceWorktree {
		return
	}
	wtDir := worktreeDir(root.workspace)
	visited := map[string]bool{root.id: true}
	queue := []*managedSubagent{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, childID := range cur.children {
			if visited[childID] {
				continue
			}
			visited[childID] = true
			if child := m.subagents[childID]; child != nil {
				queue = append(queue, child)
			}
		}
		for candidateID, candidate := range m.subagents {
			if !visited[candidateID] && (candidate.parentSubagentID == cur.id || candidate.lineageParentID == cur.id) {
				visited[candidateID] = true
				queue = append(queue, candidate)
			}
		}
		if cur == root || cur.workspace.Mode != WorkspaceInherit {
			continue
		}
		descDir := workspacePathForHandle(cur.workspace)
		if wtDir == "" || descDir == "" || pathWithinDir(wtDir, descDir) {
			cur.workspaceCleaned = true
		}
	}
}

func (m *Manager) hasActiveDescendantInWorktreeLocked(root *managedSubagent, wsHandle WorkspaceHandle) bool {
	wtDir := worktreeDir(wsHandle)
	if wtDir == "" {
		return false
	}
	visited := map[string]bool{root.id: true}
	queue := []*managedSubagent{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, childID := range cur.children {
			if visited[childID] {
				continue
			}
			visited[childID] = true
			if child := m.subagents[childID]; child != nil {
				queue = append(queue, child)
			}
		}
		for candidateID, candidate := range m.subagents {
			if !visited[candidateID] && candidate.parentSubagentID == cur.id {
				visited[candidateID] = true
				queue = append(queue, candidate)
			}
		}
		if cur == root {
			continue
		}
		if !cur.active && !cur.exiting && !cur.waking {
			continue
		}
		descDir := workspacePathForHandle(cur.workspace)
		if descDir != "" && pathWithinDir(wtDir, descDir) {
			return true
		}
	}
	return false
}

func pathWithinDir(baseDir, targetPath string) bool {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

type waitTarget struct {
	id             string
	running        bool
	waitingCleanup bool
	runDone        *runCompletion
	cleanResult    *cleanCompletion
	initialSnap    Snapshot
}

type waitScanResult struct {
	targets   []waitTarget
	waitChans []chan struct{}
	anyDone   bool
	allDone   bool
}

func (m *Manager) scanWaitTargets(ids []string, prev []waitTarget) (waitScanResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	res := waitScanResult{
		targets:   make([]waitTarget, len(ids)),
		waitChans: make([]chan struct{}, 0, len(ids)),
		allDone:   true,
	}
	for i, id := range ids {
		if i < len(prev) && !prev[i].running {
			res.targets[i] = prev[i]
			res.anyDone = true
			continue
		}
		if i < len(prev) && prev[i].running && !prev[i].waitingCleanup && prev[i].runDone != nil && isChannelClosed(prev[i].runDone.done) {
			res.targets[i] = waitTarget{
				id:          id,
				running:     false,
				runDone:     prev[i].runDone,
				initialSnap: prev[i].runDone.snapshot,
			}
			res.anyDone = true
			continue
		}
		if i < len(prev) && prev[i].running && prev[i].waitingCleanup && prev[i].cleanResult != nil && isChannelClosed(prev[i].cleanResult.done) {
			res.targets[i] = waitTarget{
				id:             id,
				running:        false,
				waitingCleanup: true,
				cleanResult:    prev[i].cleanResult,
				initialSnap:    prev[i].cleanResult.snapshot,
			}
			res.anyDone = true
			continue
		}

		s := m.subagents[id]
		if s == nil {
			if i >= len(prev) {
				return waitScanResult{}, fmt.Errorf("%w: %s", ErrSubagentNotFound, id)
			}
			snap := prev[i].initialSnap
			if prev[i].waitingCleanup {
				if prev[i].cleanResult != nil && isChannelClosed(prev[i].cleanResult.done) {
					snap = prev[i].cleanResult.snapshot
				}
			} else if prev[i].runDone != nil && isChannelClosed(prev[i].runDone.done) {
				snap = prev[i].runDone.snapshot
			}
			res.targets[i] = waitTarget{
				id:             id,
				running:        false,
				waitingCleanup: prev[i].waitingCleanup,
				runDone:        prev[i].runDone,
				cleanResult:    prev[i].cleanResult,
				initialSnap:    snap,
			}
			res.anyDone = true
			continue
		}
		running := s.active || s.exiting || s.waking || s.workspaceCleaning
		var ch chan struct{}
		waitingCleanup := false
		var runDone *runCompletion
		var cleanRes *cleanCompletion
		if running {
			switch {
			case s.active:
				if s.runDone != nil {
					ch = s.runDone.done
					runDone = s.runDone
				}
			case s.waking:
				ch = s.wakeDone
			case s.workspaceCleaning && s.cleanResult != nil:
				waitingCleanup = true
				cleanRes = s.cleanResult
				ch = s.cleanResult.done
			case s.exiting:
				if s.runDone != nil {
					ch = s.runDone.done
					runDone = s.runDone
				}
			}
		} else {
			runDone = s.runDone
		}
		res.targets[i] = waitTarget{
			id:             id,
			running:        running,
			waitingCleanup: waitingCleanup,
			runDone:        runDone,
			cleanResult:    cleanRes,
			initialSnap:    s.snapshotLocked(),
		}
		if !running {
			res.anyDone = true
		} else {
			res.allDone = false
			if ch != nil {
				res.waitChans = append(res.waitChans, ch)
			}
		}
	}
	return res, nil
}

func (m *Manager) buildWaitResult(targets []waitTarget, mode string, timerExpired bool) WaitResult {
	m.mu.Lock()
	snapshots := make([]Snapshot, 0, len(targets))
	completedIDs := make([]string, 0, len(targets))
	for i := range targets {
		target := &targets[i]
		var snap Snapshot
		stillBusy := false
		s := m.subagents[target.id]
		if target.running && s != nil && (s.active || s.exiting || s.waking || s.workspaceCleaning) {
			if target.waitingCleanup {
				if target.cleanResult == nil || !isChannelClosed(target.cleanResult.done) {
					stillBusy = true
				}
			} else if target.runDone == nil || !isChannelClosed(target.runDone.done) {
				stillBusy = true
			}
		}
		switch {
		case !target.running:
			snap = target.initialSnap
		case target.waitingCleanup:
			switch {
			case target.cleanResult != nil && isChannelClosed(target.cleanResult.done):
				snap = target.cleanResult.snapshot
			case s != nil:
				snap = s.snapshotLocked()
			default:
				snap = target.initialSnap
			}
		case stillBusy:
			snap = s.snapshotLocked()
		case target.runDone != nil && isChannelClosed(target.runDone.done):
			snap = target.runDone.snapshot
		default:
			if s != nil {
				snap = s.snapshotLocked()
			} else {
				snap = target.initialSnap
			}
		}
		snapshots = append(snapshots, snap)
		if !stillBusy && snap.Status != StatusRunning {
			completedIDs = append(completedIDs, target.id)
		}
	}
	m.mu.Unlock()

	var conditionSatisfied bool
	if mode == "any" {
		conditionSatisfied = len(completedIDs) > 0
	} else {
		conditionSatisfied = len(completedIDs) == len(targets)
	}
	timedOut := timerExpired && !conditionSatisfied

	res := WaitResult{
		Mode:         mode,
		TimedOut:     timedOut,
		CompletedIDs: completedIDs,
		Snapshots:    snapshots,
	}
	if timedOut {
		res.Note = "Wait window expired before condition was satisfied; inspect snapshots or call subagent_wait again."
	}
	return res
}

func (s *managedSubagent) snapshotLocked() Snapshot {
	var finishedAt *time.Time
	if s.finishedAt != nil {
		t := *s.finishedAt
		finishedAt = &t
	}
	wsPath := s.workspace.ResolvedPath
	if wsPath == "" {
		wsPath = s.workspace.Path
	}
	return Snapshot{
		SubagentID:       s.id,
		ParentSubagentID: s.lineageParentID,
		SessionID:        s.session.ID,
		ParentSessionID:  s.parentSessionID,
		Profile:          s.profile.Name,
		Title:            s.title,
		Description:      s.description,
		Status:           s.status,
		Promoted:         s.promoted,
		Turn:             s.turn,
		QueuedTurns:      len(s.queue),
		Steps:            s.steps,
		ToolCalls:        s.calls,
		Usage:            s.usage,
		WorkspaceMode:    s.workspace.Mode,
		WorkspacePath:    wsPath,
		Branch:           s.workspace.Branch,
		WorkspaceDirty:   s.workspaceDirty,
		WorkspaceCommits: s.workspaceCommits,
		WorkspaceSummary: s.workspaceSummary,
		Output:           s.output,
		Error:            s.errMsg,
		CreatedAt:        s.createdAt,
		UpdatedAt:        s.updatedAt,
		FinishedAt:       finishedAt,
	}
}

func (s *managedSubagent) setRunCancel(fn context.CancelCauseFunc) {
	s.runCancelMu.Lock()
	s.runCancel = fn
	s.runCancelMu.Unlock()
}

func (s *managedSubagent) getRunCancel() context.CancelCauseFunc {
	s.runCancelMu.Lock()
	fn := s.runCancel
	s.runCancelMu.Unlock()
	return fn
}

func isCanceledError(lifeCtx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, agent.ErrRunCanceled) {
		return true
	}
	if lifeCtx != nil && errors.Is(lifeCtx.Err(), context.Canceled) {
		return true
	}
	return false
}

func isChannelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func addUsage(total, call llm.Usage) llm.Usage {
	return llm.Usage{
		PromptTokens:     total.PromptTokens + call.PromptTokens,
		CompletionTokens: total.CompletionTokens + call.CompletionTokens,
		TotalTokens:      total.TotalTokens + call.TotalTokens,
		ReasoningTokens:  total.ReasoningTokens + call.ReasoningTokens,
		CachedTokens:     total.CachedTokens + call.CachedTokens,
		CacheWriteTokens: total.CacheWriteTokens + call.CacheWriteTokens,
	}
}

func newSubagentID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("subagent: generate id: %w", err)
	}
	return "sub_" + hex.EncodeToString(raw[:]), nil
}

// strictPolicyChain composes policies fail-closed: Terminate > Deny/Unknown > Ask > Allow.
type strictPolicyChain []agent.Policy

func (c strictPolicyChain) BeforeModel(ctx context.Context, req *agent.ModelRequest) error {
	for _, p := range c {
		if p == nil {
			continue
		}
		if err := p.BeforeModel(ctx, req); err != nil {
			return err
		}
	}
	return nil
}

func (c strictPolicyChain) AfterModel(ctx context.Context, result *agent.ModelResult) error {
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

func (c strictPolicyChain) BeforeTool(ctx context.Context, req *agent.ToolRequest) (agent.Decision, error) {
	decision := agent.Allow
	for _, p := range c {
		if p == nil {
			continue
		}
		next, err := p.BeforeTool(ctx, req)
		if err != nil {
			return agent.Deny, err
		}
		if strictDecisionRank(next) > strictDecisionRank(decision) {
			decision = next
		}
	}
	return decision, nil
}

func (c strictPolicyChain) AfterTool(ctx context.Context, result *agent.ToolResult) error {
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

func strictDecisionRank(d agent.Decision) int {
	switch d {
	case agent.Terminate:
		return 4
	case agent.Ask:
		return 2
	case agent.Allow:
		return 1
	default:
		// Deny and DecisionUnknown rank above Ask so a permissive policy can
		// never weaken a Deny into Ask.
		return 3
	}
}

type subagentMultiSink []agent.Sink

func (s subagentMultiSink) Emit(ev agent.Event) {
	for _, sink := range s {
		if sink == nil {
			continue
		}
		func() {
			defer func() {
				_ = recover()
			}()
			sink.Emit(ev)
		}()
	}
}
