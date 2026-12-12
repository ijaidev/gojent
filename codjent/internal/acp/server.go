// Package acp serves codjent over the Agent Client Protocol v2 on stdio.
//
// It is a transport adapter: JSON-RPC framing, protocol validation, and
// translation live here; runs, persistence, tools, and cancellation stay in
// internal/app.
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	codharness "github.com/ijaidev/gojent/codjent/internal/harness"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/mcp"
)

const defaultMaxMessageBytes = 32 << 20

// Server handles one ACP connection over a reader and writer.
type Server struct {
	service *app.Service
	in      io.Reader
	out     io.Writer
	logger  *log.Logger

	maxMessageBytes int
	writeMu         sync.Mutex

	mu       sync.Mutex
	sessions map[string]*session

	childMu       sync.Mutex
	childSessions map[string]*acpSubagent

	termMu        sync.Mutex
	liveTerminals map[string]string // terminalId -> owning sessionId

	requestMu     sync.Mutex
	nextRequestID int64
	requests      map[string]chan rpcResponse
	inputClosed   bool

	handlerWG sync.WaitGroup

	// formElicitation and urlElicitation record the client's advertised
	// elicitation modes from initialize. form gates ask_user and MCP form
	// elicitations; url gates MCP URL elicitations.
	formElicitation     atomic.Bool
	urlElicitation      atomic.Bool
	oauthElicitationSeq atomic.Int64
	oauthTimeout        time.Duration
	oauthHTTPClient     *http.Client
}

type session struct {
	id             string
	cwd            string
	roots          []string
	resolvedRoots  []string
	mcp            *sessionMCP
	tasks          *sessionTasks
	askUser        tool.Tool
	skills         *codharness.SkillCatalog
	subagents      *app.SessionSubagents
	subagentBridge *subagentBridge
	planMode       atomic.Bool

	mu               sync.Mutex
	activeRun        string
	idle             chan struct{}
	idempotent       map[string]string
	permissions      map[string]string
	compactionCancel context.CancelFunc
	compactionDone   chan struct{}

	// stateMu serializes foreground state_update transitions (running,
	// requires_action, idle) independently of mu so session/cancel never
	// blocks on stdout writes.
	stateMu       sync.Mutex
	stateRunID    string
	stateCanceled bool
	waitingAction int
	startReady    chan struct{}
}

// newSession builds the runtime state for one persisted thread. idle starts
// closed because a session is idle until a prompt starts a run.
func newSession(thread *app.Thread, mcpSession *sessionMCP) *session {
	roots := sessionRoots(thread.Cwd, thread.AdditionalDirs)
	idle := make(chan struct{})
	close(idle)
	sess := &session{
		id:            thread.ID,
		cwd:           thread.Cwd,
		roots:         roots,
		resolvedRoots: resolveSessionRoots(roots),
		mcp:           mcpSession,
		idle:          idle,
		idempotent:    make(map[string]string),
		permissions:   make(map[string]string),
	}
	sess.planMode.Store(thread.CollaborationMode == app.CollaborationPlan)
	return sess
}

// prepareSession attaches the per-session task tracker, subagent host, and
// capability-gated question tool to a runtime session.
func (s *Server) prepareSession(sess *session) error {
	tasks, err := newSessionTasks(s, sess)
	if err != nil {
		return err
	}
	sess.tasks = tasks
	if s.formElicitation.Load() {
		askUser, err := newAskUserTool(s, sess)
		if err != nil {
			return err
		}
		sess.askUser = askUser
	}
	bridge := newSubagentBridge(s, sess)
	var additionalDirs []string
	if len(sess.roots) > 1 {
		additionalDirs = append(additionalDirs, sess.roots[1:]...)
	}
	sess.skills = codharness.DiscoverSkills(codharness.SkillsConfig{
		Cwd:            sess.cwd,
		AdditionalDirs: additionalDirs,
		UserHome:       s.service.UserHome(),
	})
	subagents, err := s.service.NewSessionSubagents(app.SessionSubagentConfig{
		ParentThreadID:  sess.id,
		Cwd:             sess.cwd,
		AdditionalDirs:  additionalDirs,
		Observer:        bridge.observe,
		ProcessObserver: bridge.observeProcess,
		Approval: func(ctx context.Context, req app.ChildToolApprovalRequest) (app.ToolApprovalDecision, error) {
			return s.approveChildTool(ctx, sess, req)
		},
	})
	if err != nil {
		return err
	}
	sess.subagentBridge = bridge
	sess.subagents = subagents
	return nil
}

// Option configures a Server.
type Option func(*Server)

// WithLogger routes diagnostics. Nothing is ever written to stdout outside
// JSON-RPC frames. A nil logger discards output.
func WithLogger(logger *log.Logger) Option {
	return func(s *Server) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// WithOAuthTimeout bounds interactive OAuth 2.1 loopback callbacks during
// session setup. Zero uses the default timeout.
func WithOAuthTimeout(timeout time.Duration) Option {
	return func(s *Server) {
		if timeout > 0 {
			s.oauthTimeout = timeout
		}
	}
}

// WithOAuthHTTPClient overrides the HTTP client used for MCP HTTP transport
// and OAuth 2.1 exchanges (primarily for deterministic offline tests).
func WithOAuthHTTPClient(client *http.Client) Option {
	return func(s *Server) {
		if client != nil {
			s.oauthHTTPClient = client
		}
	}
}

// New creates a server for one stdio connection.
func New(service *app.Service, in io.Reader, out io.Writer, options ...Option) (*Server, error) {
	if service == nil {
		return nil, errors.New("acp: service is required")
	}
	if in == nil || out == nil {
		return nil, errors.New("acp: input and output are required")
	}
	s := &Server{
		service:         service,
		in:              in,
		out:             out,
		logger:          log.New(io.Discard, "", 0),
		maxMessageBytes: defaultMaxMessageBytes,
		sessions:        make(map[string]*session),
		childSessions:   make(map[string]*acpSubagent),
		liveTerminals:   make(map[string]string),
		requests:        make(map[string]chan rpcResponse),
	}
	for _, option := range options {
		option(s)
	}
	return s, nil
}

// Serve reads newline-delimited JSON-RPC messages until stdin closes or ctx is
// canceled, then cancels every active session run.
func (s *Server) Serve(ctx context.Context) error {
	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 64*1024), s.maxMessageBytes)
	for scanner.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		s.handle(ctx, append([]byte(nil), line...))
	}
	s.closeInput()
	s.handlerWG.Wait()
	s.cancelAll()
	s.closeSubagents()
	s.closeMCPClients()

	err := scanner.Err()
	if err == nil || ctx.Err() != nil || errors.Is(err, os.ErrClosed) {
		// A closed reader is the normal shutdown path, not a protocol error.
		return nil //nolint:nilerr // closed stdin and canceled contexts are clean exits
	}
	return fmt.Errorf("acp: read input: %w", err)
}

func (s *Server) handle(ctx context.Context, line []byte) {
	var request rpcRequest
	if err := json.Unmarshal(line, &request); err != nil {
		s.writeError(nil, &rpcError{Code: codeParseError, Message: "parse error"})
		return
	}
	if request.JSONRPC != "" && request.JSONRPC != "2.0" {
		s.writeError(request.ID, &rpcError{Code: codeInvalidRequest, Message: "jsonrpc must be 2.0"})
		return
	}
	if strings.TrimSpace(request.Method) == "" {
		if request.hasID() && (len(request.Result) > 0 || request.Error != nil) {
			s.handleResponse(request)
			return
		}
		s.writeError(request.ID, &rpcError{Code: codeInvalidRequest, Message: "method is required"})
		return
	}

	if s.dispatchAsync(request.Method) {
		s.handlerWG.Add(1)
		go func(req rpcRequest) {
			defer s.handlerWG.Done()
			s.finishRequest(ctx, req)
		}(request)
		return
	}
	s.finishRequest(ctx, request)
}

func (s *Server) dispatchAsync(method string) bool {
	// Session setup methods may issue bidirectional ACP requests (project
	// .mcp.json trust prompts or OAuth 2.1 URL elicitations) before replying,
	// so they must not block the stdin read loop.
	switch method {
	case "session/new", "session/resume", "session/fork":
		return true
	default:
		return false
	}
}

func (s *Server) finishRequest(ctx context.Context, request rpcRequest) {
	result, rpcErr := s.dispatch(ctx, request)
	if !request.hasID() {
		if rpcErr != nil {
			// Notifications never get an error response. Keep diagnostics on
			// stderr so a bad cancel cannot corrupt the framing.
			s.logger.Printf("%s: %v", request.Method, rpcErr)
		}
		return
	}
	if rpcErr != nil {
		s.writeError(request.ID, rpcErr)
		return
	}
	var after func()
	if deferred, ok := result.(deferredResult); ok {
		result = deferred.value
		after = deferred.after
	}
	s.writeResult(request.ID, result)
	if after != nil {
		after()
	}
}

func (s *Server) dispatch(ctx context.Context, request rpcRequest) (any, *rpcError) {
	switch request.Method {
	case "initialize":
		return s.initialize(request.Params)
	case "session/new":
		return s.newSession(ctx, request.Params)
	case "session/list":
		return s.listSessions(ctx, request.Params)
	case "session/resume":
		return s.resumeSession(ctx, request.Params)
	case "session/fork":
		return s.forkSession(ctx, request.Params)
	case "session/delete":
		return s.deleteSession(ctx, request.Params)
	case "session/close":
		return s.closeSession(ctx, request.Params)
	case "session/set_config_option":
		return s.setConfigOption(ctx, request.Params)
	case "session/prompt":
		return s.prompt(ctx, request.Params)
	case "session/cancel":
		return s.cancelSession(request.Params)
	case "terminal/cancel":
		return s.cancelTerminal(request.Params)
	default:
		return nil, &rpcError{Code: codeMethodNotFound, Message: fmt.Sprintf("method %q not found", request.Method)}
	}
}

func (s *Server) initialize(raw json.RawMessage) (any, *rpcError) {
	var params initializeParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	if params.ProtocolVersion == nil {
		return nil, invalidParams("protocolVersion is required")
	}
	requested := *params.ProtocolVersion
	if requested < ProtocolVersion {
		return nil, &rpcError{
			Code:    codeUnsupportedVersion,
			Message: "unsupported protocol version",
			Data: map[string]any{
				"requested": requested,
				"supported": []int{ProtocolVersion},
			},
		}
	}
	s.setClientCapabilities(params.Capabilities)

	capabilities := map[string]any{
		"session": map[string]any{
			"prompt": map[string]any{
				"image":           map[string]any{},
				"embeddedContext": map[string]any{},
			},
			"mcp": map[string]any{
				"stdio": map[string]any{},
				"http":  map[string]any{},
			},
			"delete":                map[string]any{},
			"fork":                  map[string]any{},
			"additionalDirectories": map[string]any{},
		},
	}

	return map[string]any{
		"protocolVersion": ProtocolVersion,
		"info": map[string]any{
			"name":    AgentName,
			"title":   "Codjent",
			"version": AgentVersion,
		},
		"capabilities": capabilities,
	}, nil
}

func (s *Server) newSession(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params newSessionParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	cwd, rpcErr := validateCwd(params.Cwd)
	if rpcErr != nil {
		return nil, rpcErr
	}
	additionalDirs, rpcErr := validateAdditionalDirectories(params.AdditionalDirectories)
	if rpcErr != nil {
		return nil, rpcErr
	}
	acpServers, rpcErr := parseMCPServers(params.MCPServers)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if err := s.service.ReloadProviders(ctx); err != nil {
		return nil, internalError(err)
	}

	thread, err := s.service.CreateThread(ctx, app.CreateThreadInput{
		Cwd:                       cwd,
		AdditionalDirs:            additionalDirs,
		AllowUnconfiguredProvider: true,
	})
	if err != nil {
		return nil, mapAppError(err, "")
	}

	mcpSession, statuses, notices, mcpErr := s.setupSessionMCP(ctx, thread.ID, cwd, acpServers)
	if mcpErr != nil {
		_ = mcpSession.close()
		s.discardNewSession(ctx, thread.ID)
		// Connection failures are reported per server in statuses; an error
		// here is a configuration problem. Keep values out of the response.
		s.logger.Printf("session/new: mcp configuration: %v", mcpErr)
		return nil, invalidParams("mcpServers: invalid configuration")
	}
	sess := newSession(thread, mcpSession)
	if err := s.prepareSession(sess); err != nil {
		_ = mcpSession.close()
		s.discardNewSession(ctx, thread.ID)
		return nil, internalError(err)
	}
	s.registerSession(sess)
	s.logMCPStatuses("session/new", statuses)
	if mcpSession != nil && mcpSession.toolsErr != nil {
		s.logger.Printf("session/new: MCP tools unavailable: %v", mcpSession.toolsErr)
	}

	// A client cannot associate session updates with a new session until it
	// reads the response's sessionId, so defer both notifications until after
	// the response frame is written.
	commands := sess.availableCommands()
	return deferredResult{
		value: map[string]any{
			"sessionId":         thread.ID,
			"configOptions":     s.configOptions(thread),
			"availableCommands": commands,
		},
		after: func() {
			s.notifySessionUpdate(sess.id, map[string]any{
				"sessionUpdate":     "available_commands_update",
				"availableCommands": commands,
			})
			s.emitMCPSetupNotices(sess.id, notices)
			s.emitMCPNotices(sess.id, statuses)
		},
	}, nil
}

// discardNewSession removes a thread created before session setup finished, so
// a failed MCP connection or tool build leaves no orphan behind.
func (s *Server) discardNewSession(ctx context.Context, threadID string) {
	if err := s.service.DeleteThread(context.WithoutCancel(ctx), threadID); err != nil {
		s.logger.Printf("session/new: discard thread %s: %v", threadID, err)
	}
}

// emitMCPSetupNotices reports malformed or untrusted project .mcp.json entries
// as ACP warning notices without exposing environment or header values.
func (s *Server) emitMCPSetupNotices(sessionID string, notices []mcpNotice) {
	for _, n := range notices {
		s.notifySessionUpdate(sessionID, map[string]any{
			"sessionUpdate": "notice",
			"severity":      "warning",
			"title":         n.title,
			"description":   n.description,
		})
	}
}

// emitMCPNotices reports failed optional MCP servers as ACP session notices.
// Notice text names the server and never includes endpoints, environment
// values, or headers. ACP v2 notices require no client capability.
func (s *Server) emitMCPNotices(sessionID string, statuses []mcp.ServerStatus) {
	for _, status := range statuses {
		if status.Status == mcp.StatusConnected {
			continue
		}
		description := "Codjent continued without this server's tools."
		if status.Status == mcp.StatusAuthRequired {
			description = fmt.Sprintf("Authentication is required. Run `codjent mcp login %s` or authorize when prompted. Codjent continued without this server's tools.", status.Name)
		}
		s.notifySessionUpdate(sessionID, map[string]any{
			"sessionUpdate": "notice",
			"severity":      "warning",
			"title":         mcpUnavailableTitle(status.Name),
			"description":   description,
		})
	}
}

// logMCPStatuses reports failed servers without environment values, headers, or
// endpoint credentials. Healthy servers stay quiet.
func (s *Server) logMCPStatuses(label string, statuses []mcp.ServerStatus) {
	for _, status := range statuses {
		if status.Status == mcp.StatusConnected {
			continue
		}
		s.logger.Printf("%s: MCP server %q is %s", label, status.Name, status.Status)
		if status.Err != nil {
			s.logger.Printf("%s: MCP server %q: %v", label, status.Name, status.Err)
		}
	}
}

// closeMCPClients stops every session MCP client, including stdio
// subprocesses and notification goroutines, when the connection ends.
func (s *Server) closeMCPClients() {
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		if err := sess.closeMCP(); err != nil {
			s.logger.Printf("session %s: close MCP: %v", sess.id, err)
		}
	}
}

// closeSubagents stops every session subagent host when the connection ends.
func (s *Server) closeSubagents() {
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		sess.closeSubagents(context.Background(), s)
	}
}

func (s *Server) setConfigOption(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params setConfigOptionParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	if rpcErr := s.rejectIfChildSession(ctx, params.SessionID); rpcErr != nil {
		return nil, rpcErr
	}
	sess, rpcErr := s.session(params.SessionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if params.Type != "id" {
		return nil, invalidParams("type must be %q for select options", "id")
	}

	var value string
	if err := json.Unmarshal(params.Value, &value); err != nil {
		return nil, invalidParams("value must be a string")
	}

	if err := s.service.ReloadProviders(ctx); err != nil {
		return nil, internalError(err)
	}

	thread, err := s.service.GetThread(ctx, sess.id)
	if err != nil {
		return nil, mapAppError(err, sess.id)
	}

	input := app.UpdateThreadInput{}
	switch params.ConfigID {
	case "model":
		providerID, modelID, ok := strings.Cut(value, "/")
		if !ok || providerID == "" || modelID == "" || !s.hasModel(providerID, modelID) {
			return nil, invalidParams("unknown model option %q", value)
		}
		input.Provider = &providerID
		input.Model = &modelID
	case "thought_level":
		level, ok := s.reasoningLevelValueForThread(thread.Thread, value)
		if !ok {
			return nil, invalidParams("unknown thought_level %q", value)
		}
		input.ReasoningLevel = &level
	case "collaboration_mode":
		mode := app.CollaborationMode(value)
		if !mode.Valid() {
			return nil, invalidParams("unknown collaboration_mode %q", value)
		}
		input.CollaborationMode = &mode
	default:
		return nil, invalidParams("unknown configId %q", params.ConfigID)
	}

	updated, err := s.service.UpdateThread(context.Background(), thread.Thread.ID, input)
	if err != nil {
		return nil, mapAppError(err, sess.id)
	}
	sess.planMode.Store(updated.CollaborationMode == app.CollaborationPlan)
	options := s.configOptions(updated)
	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": options,
		},
	})
	return map[string]any{"configOptions": options}, nil
}

func (s *Server) cancelSession(raw json.RawMessage) (any, *rpcError) {
	var params cancelParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	if child := s.lookupChildSession(params.SessionID); child != nil {
		if child.bridge != nil && child.bridge.rootSess != nil && child.bridge.rootSess.subagents != nil {
			if _, err := child.bridge.rootSess.subagents.Manager().Cancel(child.subagentID); err != nil &&
				!errors.Is(err, app.ErrClosed) {
				s.logger.Printf("child session %s: cancel subagent %s: %v", child.sessionID, child.subagentID, err)
			}
		}
		return map[string]any{}, nil
	}
	sess, rpcErr := s.session(params.SessionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if runID := sess.active(); runID != "" {
		sess.markRunCanceled(runID)
		if err := s.service.CancelRun(runID); err != nil &&
			!errors.Is(err, app.ErrRunNotFound) && !errors.Is(err, app.ErrRunFinished) {
			return nil, internalError(err)
		}
	}
	// A finished run can still hold activeRun while its terminals stream, and
	// compaction may be the actual foreground work to cancel.
	sess.cancelCompaction()
	return map[string]any{}, nil
}

func (s *Server) cancelTerminal(raw json.RawMessage) (any, *rpcError) {
	var params cancelTerminalParams
	if err := decodeParams(raw, &params); err != nil {
		return nil, err
	}
	sessionID := strings.TrimSpace(params.SessionID)
	terminalID := strings.TrimSpace(params.TerminalID)
	if sessionID == "" {
		return nil, invalidParams("sessionId is required")
	}
	if terminalID == "" {
		return nil, invalidParams("terminalId is required")
	}

	rootSess := s.lookupSession(sessionID)
	child := s.lookupChildSession(sessionID)
	if rootSess == nil && child == nil {
		return nil, unknownSession(sessionID)
	}
	if !s.terminalOwnedBy(sessionID, terminalID) {
		return nil, invalidParams("terminal %q is not running in session %q", terminalID, sessionID)
	}

	var err error
	switch {
	case rootSess != nil:
		var dirs []string
		if len(rootSess.roots) > 1 {
			dirs = append(dirs, rootSess.roots[1:]...)
		}
		err = s.service.CancelProcess(rootSess.cwd, dirs, terminalID)
	case child.bridge != nil && child.bridge.rootSess != nil && child.bridge.rootSess.subagents != nil:
		err = child.bridge.rootSess.subagents.CancelProcess(terminalID)
	default:
		err = app.ErrProcessNotRunning
	}
	if err != nil {
		if errors.Is(err, app.ErrProcessNotRunning) {
			return nil, invalidParams("terminal %q is not running in session %q", terminalID, sessionID)
		}
		return nil, mapAppError(err, sessionID)
	}
	return map[string]any{}, nil
}

func (s *Server) registerLiveTerminal(sessionID, terminalID string) {
	if sessionID == "" || terminalID == "" {
		return
	}
	s.termMu.Lock()
	if s.liveTerminals == nil {
		s.liveTerminals = make(map[string]string)
	}
	s.liveTerminals[terminalID] = sessionID
	s.termMu.Unlock()
}

func (s *Server) unregisterLiveTerminal(terminalID string) {
	if terminalID == "" {
		return
	}
	s.termMu.Lock()
	delete(s.liveTerminals, terminalID)
	s.termMu.Unlock()
}

func (s *Server) sessionTerminals(sessionID string) []string {
	if sessionID == "" {
		return nil
	}
	s.termMu.Lock()
	defer s.termMu.Unlock()
	var ids []string
	for id, owner := range s.liveTerminals {
		if owner == sessionID {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Server) unregisterSessionTerminals(sessionID string) {
	if sessionID == "" {
		return
	}
	s.termMu.Lock()
	for id, owner := range s.liveTerminals {
		if owner == sessionID {
			delete(s.liveTerminals, id)
		}
	}
	s.termMu.Unlock()
}

func (s *Server) terminalOwnedBy(sessionID, terminalID string) bool {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	return s.liveTerminals[terminalID] == sessionID
}

func (s *Server) session(id string) (*session, *rpcError) {
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()
	if sess == nil {
		return nil, unknownSession(id)
	}
	return sess, nil
}

func (s *Server) hasModel(providerID, modelID string) bool {
	for _, info := range s.service.Providers() {
		if info.ID != providerID {
			continue
		}
		for _, model := range info.Models {
			if model.ID == modelID {
				return true
			}
		}
	}
	return false
}

func (s *Server) reasoningLevelValueForThread(thread *app.Thread, value string) (llm.ReasoningLevel, bool) {
	if value == reasoningDefaultValue {
		return "", true
	}
	providers := s.service.Providers()
	modelValue := ""
	if thread != nil && thread.Provider != "" && thread.Model != "" {
		modelValue = thread.Provider + "/" + thread.Model
	} else {
		for _, info := range providers {
			if len(info.Models) == 0 {
				continue
			}
			selected := info.Models[0].ID
			if info.DefaultModel != "" {
				for _, m := range info.Models {
					if m.ID == info.DefaultModel {
						selected = m.ID
						break
					}
				}
			}
			modelValue = info.ID + "/" + selected
			break
		}
	}
	options := reasoningConfigOptions(findProviderModel(providers, modelValue))
	if !hasConfigOptionValue(options, value) {
		return "", false
	}
	return llm.ReasoningLevel(value), true
}

func (sess *session) active() string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.activeRun
}

func (sess *session) setActive(runID string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.activeRun == "" {
		sess.idle = make(chan struct{})
	}
	sess.activeRun = runID
}

func (sess *session) clearActive(runID string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.activeRun == runID {
		sess.activeRun = ""
		close(sess.idle)
	}
}

func (sess *session) prepareRunStart() chan struct{} {
	sess.stateMu.Lock()
	defer sess.stateMu.Unlock()
	ready := make(chan struct{})
	sess.startReady = ready
	return ready
}

func (sess *session) abortRunStart(ready chan struct{}) {
	sess.stateMu.Lock()
	if sess.startReady == ready {
		sess.startReady = nil
		close(ready)
	}
	sess.stateMu.Unlock()
}

func (sess *session) emitRunStarted(runID string, ready chan struct{}, emit func()) {
	sess.stateMu.Lock()
	sess.stateRunID = runID
	sess.stateCanceled = false
	sess.waitingAction = 0
	emit()
	if sess.startReady == ready {
		sess.startReady = nil
		close(ready)
	}
	sess.stateMu.Unlock()
}

func (sess *session) markRunCanceled(runID string) {
	sess.stateMu.Lock()
	if runID != "" && sess.stateRunID == runID {
		sess.stateCanceled = true
	}
	sess.stateMu.Unlock()
}

func (sess *session) emitRunIdle(runID string, emit func()) {
	sess.stateMu.Lock()
	if runID == "" || sess.stateRunID == runID {
		sess.stateRunID = ""
		sess.stateCanceled = false
		sess.waitingAction = 0
	}
	emit()
	sess.stateMu.Unlock()
}

// beginAction transitions an active foreground run to requires_action while
// blocked on a user permission or elicitation request. The returned callback
// transitions back to running once all blocking requests finish and the owning
// run has not been canceled or gone idle.
func (sess *session) beginAction(ctx context.Context, emitRequiresAction func()) func(emitRunning func()) {
	if ctx.Err() != nil {
		return func(func()) {}
	}
	sess.stateMu.Lock()
	ready := sess.startReady
	sess.stateMu.Unlock()
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
			return func(func()) {}
		}
	}

	sess.stateMu.Lock()
	runID := sess.stateRunID
	if runID == "" || sess.stateCanceled || ctx.Err() != nil {
		sess.stateMu.Unlock()
		return func(func()) {}
	}
	sess.waitingAction++
	if sess.waitingAction == 1 {
		emitRequiresAction()
	}
	sess.stateMu.Unlock()

	return func(emitRunning func()) {
		sess.stateMu.Lock()
		if sess.stateRunID != runID {
			sess.stateMu.Unlock()
			return
		}
		if sess.waitingAction > 0 {
			sess.waitingAction--
		}
		if sess.waitingAction == 0 && !sess.stateCanceled {
			emitRunning()
		}
		sess.stateMu.Unlock()
	}
}

func (sess *session) beginCompaction(cancel context.CancelFunc, done chan struct{}) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.compactionCancel = cancel
	sess.compactionDone = done
}

func (sess *session) endCompaction(done chan struct{}) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.compactionDone == done {
		sess.compactionCancel = nil
		sess.compactionDone = nil
	}
}

// cancelCompaction stops an active compaction and reports whether one was
// registered.
func (sess *session) cancelCompaction() bool {
	sess.mu.Lock()
	cancel := sess.compactionCancel
	sess.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func (sess *session) compactionFinished() <-chan struct{} {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.compactionDone
}

func (sess *session) compacting() bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.compactionDone != nil
}

// waitIdle blocks until no run is active. It reports false when ctx ends first.
func (sess *session) waitIdle(ctx context.Context) bool {
	sess.mu.Lock()
	idle := sess.idle
	active := sess.activeRun != ""
	sess.mu.Unlock()
	if !active {
		return true
	}
	select {
	case <-idle:
		return true
	case <-ctx.Done():
		return false
	}
}

func (sess *session) lookupIdempotent(key string) (string, bool) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	messageID, ok := sess.idempotent[key]
	return messageID, ok
}

func (sess *session) rememberIdempotent(key, messageID string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.idempotent[key] = messageID
}

func (s *Server) cancelAll() {
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		if runID := sess.active(); runID != "" {
			sess.markRunCanceled(runID)
			_ = s.service.CancelRun(runID)
		}
		sess.cancelCompaction()
	}
}

func decodeParams(raw json.RawMessage, target any) *rpcError {
	if len(raw) == 0 || string(raw) == "null" {
		return invalidParams("params are required")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return invalidParams("invalid params: %v", err)
	}
	return nil
}

func mapAppError(err error, sessionID string) *rpcError {
	switch {
	case errors.Is(err, app.ErrThreadNotFound):
		return unknownSession(sessionID)
	case errors.Is(err, app.ErrRunNotFound):
		return &rpcError{Code: codeUnknownSession, Message: err.Error()}
	case errors.Is(err, app.ErrThreadBusy):
		return invalidParams("session has an active run")
	case errors.Is(err, app.ErrInvalidInput),
		errors.Is(err, provider.ErrUnknownProvider),
		errors.Is(err, provider.ErrUnknownModel):
		return invalidParams("%v", err)
	case errors.Is(err, app.ErrClosed):
		return &rpcError{Code: codeRequestCancelled, Message: "codjent is shutting down"}
	default:
		return internalError(err)
	}
}

func (s *Server) notify(method string, params any) {
	_ = s.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

// notifySessionUpdate sends one ACP session/update notification.
func (s *Server) notifySessionUpdate(sessionID string, update map[string]any) {
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (s *Server) notifyState(sessionID, state string) {
	s.notifySessionUpdate(sessionID, map[string]any{
		"sessionUpdate": "state_update",
		"state":         state,
	})
}

// deferredResult lets a request handler run notifications after its response
// frame. Handlers return it directly; handle unwraps value, writes the
// response, then calls after.
type deferredResult struct {
	value any
	after func()
}

// rpcResponse is a client response to a request this server sent.
type rpcResponse struct {
	Result json.RawMessage
	Error  *rpcError
}

// request sends a JSON-RPC request to the client and waits for its response.
// The response is routed by handleResponse on the read loop, so a request can
// wait while the loop keeps serving other methods.
func (s *Server) request(ctx context.Context, method string, params any) (json.RawMessage, *rpcError) {
	s.requestMu.Lock()
	if s.inputClosed {
		s.requestMu.Unlock()
		return nil, &rpcError{Code: codeRequestCancelled, Message: "client input closed"}
	}
	s.nextRequestID++
	id := s.nextRequestID
	key := strconv.FormatInt(id, 10)
	responses := make(chan rpcResponse, 1)
	s.requests[key] = responses
	s.requestMu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		s.dropRequest(key)
		return nil, internalError(err)
	}
	payload = append(payload, '\n')
	s.writeMu.Lock()
	_, writeErr := s.out.Write(payload)
	s.writeMu.Unlock()
	if writeErr != nil {
		s.dropRequest(key)
		return nil, internalError(writeErr)
	}

	select {
	case response := <-responses:
		if response.Error != nil {
			return nil, response.Error
		}
		return response.Result, nil
	case <-ctx.Done():
		if s.dropRequest(key) {
			// Tell the client the request will not be awaited any more.
			s.notify("$/cancel_request", map[string]any{"requestId": id})
		}
		return nil, &rpcError{Code: codeRequestCancelled, Message: "request canceled"}
	}
}

func (s *Server) handleResponse(message rpcRequest) {
	key := string(bytes.TrimSpace(message.ID))
	s.requestMu.Lock()
	responses := s.requests[key]
	delete(s.requests, key)
	s.requestMu.Unlock()
	if responses == nil {
		s.logger.Printf("unexpected response id %s", key)
		return
	}
	responses <- rpcResponse{Result: message.Result, Error: message.Error}
}

// dropRequest removes a pending request and reports whether it was still
// waiting for a response.
func (s *Server) dropRequest(key string) bool {
	s.requestMu.Lock()
	defer s.requestMu.Unlock()
	if _, ok := s.requests[key]; !ok {
		return false
	}
	delete(s.requests, key)
	return true
}

// closeInput marks the client input stream closed and unblocks any in-flight
// server-to-client requests so Serve can shut down without hanging.
func (s *Server) closeInput() {
	s.requestMu.Lock()
	s.inputClosed = true
	pending := make([]chan rpcResponse, 0, len(s.requests))
	for key, ch := range s.requests {
		pending = append(pending, ch)
		delete(s.requests, key)
	}
	s.requestMu.Unlock()
	cancelErr := &rpcError{Code: codeRequestCancelled, Message: "client input closed"}
	for _, ch := range pending {
		ch <- rpcResponse{Error: cancelErr}
	}
}

// sessionRoots is the session's root set in the form the client supplied so
// tool locations keep matching the client's own paths.
func sessionRoots(cwd string, additional []string) []string {
	roots := make([]string, 0, len(additional)+1)
	roots = append(roots, filepath.Clean(cwd))
	for _, root := range additional {
		roots = append(roots, filepath.Clean(root))
	}
	return roots
}

// resolveSessionRoots resolves symlinked roots for containment checks.
func resolveSessionRoots(roots []string) []string {
	resolved := make([]string, 0, len(roots))
	for _, root := range roots {
		if value, err := filepath.EvalSymlinks(root); err == nil {
			root = value
		}
		resolved = append(resolved, filepath.Clean(root))
	}
	return resolved
}

func (s *Server) writeResult(id json.RawMessage, result any) {
	_ = s.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func (s *Server) writeError(id json.RawMessage, rpcErr *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	_ = s.writeMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   rpcErr,
	})
}

func (s *Server) writeMessage(value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		s.logger.Printf("encode message: %v", err)
		return err
	}
	payload = append(payload, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.out.Write(payload)
	return err
}
