// Package mcp connects Gojent applications to Model Context Protocol servers.
//
// It is a client adapter. A Client connects to stdio and Streamable HTTP
// servers, negotiates a protocol revision, lists each server's tools, and
// exposes them as ordinary tools that implement
// github.com/ijaidev/gojent/core/tool. Tool results map MCP text, media,
// embedded resources, resource links, and structured content into Gojent text,
// file, and data values, bounded by a configurable size limit. Connect,
// catalog, and call operations honor per-server deadlines and the caller's
// context. Per-server allow and deny lists filter the catalog before naming
// and collision checks, and server instructions are exposed separately.
// ToolOrigin maps an exposed normalized tool name back to the exact configured
// server name and raw MCP tool name. A tool call that needs host input uses
// multi-round-trip elicitation and an optional ElicitationHandler. Gojent's
// policy and approver remain the final gate for every call.
//
// Resources and prompts stay host APIs: Resources, ResourceTemplates,
// ReadResource, Prompts, and GetPrompt return Gojent parts and messages that
// the host may inject into a run. They never enter the model's tool list.
//
// A server's list-changed notification refreshes the affected catalog cache
// and invokes the handler registered with WithCatalogChangeHandler. A running
// agent keeps the tool list it was built with, so the host opts in by
// rebuilding from the new catalog. Reconnect replaces one server's session
// after closing the old one, and Close stops every session, subprocess, and
// notification stream.
//
// The adapter only connects to servers; it never serves MCP.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// DefaultConnectTimeout bounds connection setup when Timeouts.Connect is
	// zero.
	DefaultConnectTimeout = 30 * time.Second
	// DefaultCatalogTimeout bounds a catalog listing when Timeouts.Catalog is
	// zero.
	DefaultCatalogTimeout = 30 * time.Second
	// DefaultCallTimeout bounds a tool call when Timeouts.Call is zero.
	DefaultCallTimeout = 2 * time.Minute
)

var (
	// ErrClientClosed reports use of a client after Close.
	ErrClientClosed = errors.New("mcp: client closed")
	// ErrAlreadyConnected reports a second Connect call. Reconnect support
	// replaces a session rather than adding another one.
	ErrAlreadyConnected = errors.New("mcp: client already connected")
	// ErrNoServers reports an empty server configuration.
	ErrNoServers = errors.New("mcp: at least one server is required")
	// ErrToolNameCollision reports two server tools whose names normalize to
	// the same Gojent tool name.
	ErrToolNameCollision = errors.New("mcp: tool name collision")
	// ErrTimeout reports a connection, catalog, or tool call deadline that
	// expired. Errors also match context.DeadlineExceeded.
	ErrTimeout = errors.New("mcp: timeout")
)

// errRefreshObsolete reports a catalog refresh that lost its session to a
// reconnect or close. The notification is dropped rather than reported to the
// host as a refresh failure.
var errRefreshObsolete = errors.New("mcp: catalog refresh obsolete")

// Status is a server connection state.
type Status string

const (
	// StatusConnected means the session and its tool catalog are usable.
	StatusConnected Status = "connected"
	// StatusFailed means the server could not be connected or cataloged.
	StatusFailed Status = "failed"
	// StatusAuthRequired means the server rejected the request and no usable
	// credentials were available.
	StatusAuthRequired Status = "auth-required"
)

// Timeouts bounds one server's connection setup, catalog requests, and tool
// calls. The caller's context is always an upper bound.
type Timeouts struct {
	// Connect bounds connection setup. Zero uses DefaultConnectTimeout; a
	// negative value disables the deadline.
	Connect time.Duration
	// Catalog bounds a complete catalog listing, including every page. Zero
	// uses DefaultCatalogTimeout; a negative value disables the deadline.
	Catalog time.Duration
	// Call bounds each tool call. Zero uses DefaultCallTimeout; a negative
	// value disables the deadline.
	Call time.Duration
}

func (t Timeouts) resolve() Timeouts {
	if t.Connect == 0 {
		t.Connect = DefaultConnectTimeout
	}
	if t.Catalog == 0 {
		t.Catalog = DefaultCatalogTimeout
	}
	if t.Call == 0 {
		t.Call = DefaultCallTimeout
	}
	return t
}

// CatalogKind identifies one server catalog.
type CatalogKind string

const (
	// CatalogTools is the server's tool catalog.
	CatalogTools CatalogKind = "tools"
	// CatalogResources is the server's resource and resource template catalog.
	CatalogResources CatalogKind = "resources"
	// CatalogPrompts is the server's prompt catalog.
	CatalogPrompts CatalogKind = "prompts"
)

// CatalogChange reports the result of refreshing a catalog after a server
// list-changed notification. A non-nil Err means the refresh failed and the
// previous catalog was kept.
type CatalogChange struct {
	// Server is the configured server name whose catalog changed.
	Server string
	// Kind identifies the refreshed catalog.
	Kind CatalogKind
	// Err is the refresh error, or nil when the catalog was updated.
	Err error
}

// ServerConfig configures one MCP server. Set exactly one of Command (stdio)
// or URL (Streamable HTTP).
type ServerConfig struct {
	// Name identifies the server. It is required and unique, and it prefixes
	// the server's tool names.
	Name string
	// Command is the stdio executable to launch. It is resolved with
	// exec.LookPath.
	Command string
	// Args are the command arguments.
	Args []string
	// Dir is the child working directory. Empty uses the current process
	// working directory.
	Dir string
	// Env is the complete environment allowlist for the child, in KEY=VALUE
	// form. The child also receives a small platform minimum; it inherits no
	// other host variables.
	Env []string
	// Timeouts bound connection setup, catalog requests, and tool calls. The
	// zero value uses the package defaults.
	Timeouts Timeouts
	// MaxResultBytes bounds the payload bytes of a tool result delivered to
	// the model, including text, file data, file metadata, and structured
	// data. When content does not fit, the fixed TruncationMarker is the only
	// output allowed beyond this limit. Zero uses DefaultMaxResultBytes; a
	// negative value is invalid.
	MaxResultBytes int64
	// AllowedTools limits this server's tools to the listed MCP tool names. An
	// empty list allows every tool. Names match the server's declared tool
	// names exactly, before Gojent normalization.
	AllowedTools []string
	// DeniedTools hides the listed MCP tool names. Denying a name that is also
	// allowed hides it. Names match the server's declared tool names exactly,
	// before Gojent normalization.
	DeniedTools []string
	// URL is the Streamable HTTP endpoint. It must use HTTPS unless the host
	// is loopback.
	URL string
	// Headers are static HTTP headers applied to every request to URL. They are
	// not sent to a different host after a redirect, and a scheme change is
	// refused.
	Headers map[string]string
	// HTTPClient overrides the client for URL. Its transport is wrapped to
	// apply Headers and Auth; CheckRedirect, Timeout, and Jar are preserved. A
	// custom client is responsible for its own redirect and SSRF policy.
	HTTPClient *http.Client
	// Auth supplies credentials and handles authentication challenges for URL.
	Auth AuthHook
}

// ServerStatus reports one server's connection result.
type ServerStatus struct {
	// Name is the configured server name.
	Name string
	// Status is connected, failed, or auth-required.
	Status Status
	// ProtocolVersion is the negotiated MCP revision when connected.
	ProtocolVersion string
	// Err is the connection or catalog error when Status is failed, or the
	// auth-required error when Status is auth-required. It never includes
	// environment values, headers, or credentials.
	Err error
}

// ServerInstructions is the guidance one connected server returned during
// initialization. It is exposed to the host; the adapter never adds it to an
// agent's system prompt.
type ServerInstructions struct {
	// Name is the configured server name.
	Name string
	// Instructions is the server-provided text.
	Instructions string
}

// session is the subset of an SDK client session used by the adapter. The SDK
// session satisfies it; tests supply in-memory sessions.
type session interface {
	ListTools(context.Context, *sdk.ListToolsParams) (*sdk.ListToolsResult, error)
	CallTool(context.Context, *sdk.CallToolParams) (*sdk.CallToolResult, error)
	ListResources(context.Context, *sdk.ListResourcesParams) (*sdk.ListResourcesResult, error)
	ListResourceTemplates(context.Context, *sdk.ListResourceTemplatesParams) (*sdk.ListResourceTemplatesResult, error)
	ReadResource(context.Context, *sdk.ReadResourceParams) (*sdk.ReadResourceResult, error)
	ListPrompts(context.Context, *sdk.ListPromptsParams) (*sdk.ListPromptsResult, error)
	GetPrompt(context.Context, *sdk.GetPromptParams) (*sdk.GetPromptResult, error)
	InitializeResult() *sdk.InitializeResult
	Close() error
}

// notifications carries a session's list-changed callbacks. The values are
// called asynchronously by the SDK notification path.
type notifications struct {
	tools       func(context.Context)
	resources   func(context.Context)
	prompts     func(context.Context)
	elicitation *sdk.ElicitationCapabilities
}

// Option configures a Client at construction.
type Option func(*Client)

// WithCatalogChangeHandler registers the host callback invoked after a server
// signals that its tools, resources, or prompts list changed and the client
// refreshes the affected catalog. The callback runs in its own goroutine, off
// the SDK notification path, so it may call Tools, Resources, Prompts, and
// Reconnect; it must not call Close. Callbacks may run concurrently. A running
// agent keeps the tool list it was built with; the host opts in by rebuilding
// from the new catalog. Close waits for in-flight callbacks.
func WithCatalogChangeHandler(handler func(CatalogChange)) Option {
	return func(client *Client) {
		client.onCatalogChange = handler
	}
}

type dialFunc func(context.Context, ServerConfig, notifications) (session, error)

// catalogLock serializes catalog work. LockContext lets a waiting caller honor
// its context instead of blocking on a plain mutex. The zero value is ready.
type catalogLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *catalogLock) init() {
	l.once.Do(func() {
		l.ch = make(chan struct{}, 1)
	})
}

func (l *catalogLock) Lock() {
	l.init()
	l.ch <- struct{}{}
}

func (l *catalogLock) LockContext(ctx context.Context) error {
	l.init()
	select {
	case l.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *catalogLock) Unlock() {
	<-l.ch
}

type server struct {
	config         ServerConfig
	timeouts       Timeouts
	maxResultBytes int64

	// lifecycle serializes catalog refreshes, reconnect, and initial catalog
	// loads. It is never held while closing a session or calling the host.
	lifecycle catalogLock
	// reconnectMu serializes Reconnect calls without blocking session close on
	// a notification handler that is waiting for lifecycle. It is context
	// aware so a waiting caller can give up on its own deadline.
	reconnectMu catalogLock

	// mu guards the mutable session and catalog state.
	mu                sync.RWMutex
	session           session
	sessionCtx        context.Context
	sessionCancel     context.CancelFunc
	tools             []*sdk.Tool
	instructions      string
	resources         []Resource
	resourceTemplates []ResourceTemplate
	resourcesLoaded   bool
	templatesLoaded   bool
	prompts           []Prompt
	promptsLoaded     bool

	// reconnecting is true while a replacement session is being detached and
	// dialed. Notifications received in that window are recorded in
	// pendingCatalog and discarded by refreshCatalog; Reconnect replays them
	// against the replacement session.
	reconnecting   bool
	pendingCatalog map[CatalogKind]bool

	// setupDone closes when the initial Connect setup for this server finishes,
	// successfully or not. Reconnect waits for it so it cannot install a
	// replacement session that Connect then overwrites.
	setupDone chan struct{}
}

// Client owns MCP server sessions and their catalogs.
//
// Connect must be called once before Tools or any returned tool. Tools,
// Resources, Prompts, Execute, Reconnect, and Close are safe for concurrent
// use; Close is idempotent.
type Client struct {
	dial dialFunc

	onCatalogChange     func(CatalogChange)
	elicitationHandler  ElicitationHandler
	elicitationModesSet bool
	elicitationForm     bool
	elicitationURL      bool

	mu        sync.RWMutex
	servers   []*server
	byName    map[string]*server
	connected bool
	closed    bool

	setupCtx    context.Context
	setupCancel context.CancelFunc
	setupWG     sync.WaitGroup
	callbackWG  sync.WaitGroup

	closeOnce sync.Once
	closeErr  error

	// closeStarted is a test hook. Tests use it to prove every Close caller
	// entered the shutdown path before releasing a blocked session close.
	closeStarted chan struct{}

	// reconnectWaiting is a test hook. Tests use it to prove Reconnect reached
	// the wait for a server's initial setup before releasing a blocked dial.
	reconnectWaiting chan struct{}
}

// New creates a client for stdio and Streamable HTTP servers.
func New(options ...Option) *Client {
	return newClient(dialServer, options...)
}

func dialServer(ctx context.Context, config ServerConfig, notify notifications) (session, error) {
	var (
		sess session
		err  error
	)
	if strings.TrimSpace(config.URL) != "" {
		sess, err = dialHTTP(ctx, config, notify)
	} else {
		sess, err = dialStdio(ctx, config, notify)
	}
	if err != nil || sess == nil || strings.TrimSpace(config.URL) == "" {
		return sess, err
	}
	return &redactingSession{session: sess, url: config.URL}, nil
}

// redactingSession applies endpoint redaction to every error a session
// returns. The SDK and net/http can include the endpoint URL, including a
// query credential, in errors from catalog and tool calls after initialization.
type redactingSession struct {
	session
	url string
}

func (s *redactingSession) ListTools(ctx context.Context, params *sdk.ListToolsParams) (*sdk.ListToolsResult, error) {
	result, err := s.session.ListTools(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) CallTool(ctx context.Context, params *sdk.CallToolParams) (*sdk.CallToolResult, error) {
	result, err := s.session.CallTool(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) ListResources(ctx context.Context, params *sdk.ListResourcesParams) (*sdk.ListResourcesResult, error) {
	result, err := s.session.ListResources(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) ListResourceTemplates(ctx context.Context, params *sdk.ListResourceTemplatesParams) (*sdk.ListResourceTemplatesResult, error) {
	result, err := s.session.ListResourceTemplates(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) ReadResource(ctx context.Context, params *sdk.ReadResourceParams) (*sdk.ReadResourceResult, error) {
	result, err := s.session.ReadResource(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) ListPrompts(ctx context.Context, params *sdk.ListPromptsParams) (*sdk.ListPromptsResult, error) {
	result, err := s.session.ListPrompts(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) GetPrompt(ctx context.Context, params *sdk.GetPromptParams) (*sdk.GetPromptResult, error) {
	result, err := s.session.GetPrompt(ctx, params)
	return result, redactURLError(err, s.url)
}

func (s *redactingSession) Close() error {
	return redactURLError(s.session.Close(), s.url)
}

func newClient(dial dialFunc, options ...Option) *Client {
	setupCtx, setupCancel := context.WithCancel(context.Background())
	client := &Client{
		dial:        dial,
		byName:      make(map[string]*server),
		setupCtx:    setupCtx,
		setupCancel: setupCancel,
	}
	for _, option := range options {
		if option != nil {
			option(client)
		}
	}
	return client
}

// Connect starts every configured server independently and lists its tools.
// One server failing does not prevent the others from connecting. The returned
// statuses follow the config order; a per-server failure is reported on its
// status instead of as the function error.
//
// Connect bounds each dial by the server's connect timeout and each catalog
// listing by its catalog timeout, in addition to ctx. It may be called only
// once; reconnect is a separate operation.
//
// Every configured server is registered even when its first setup fails or the
// caller's context ends first, so Reconnect can retry it. Reconnect waits for
// that initial setup to finish before replacing the server's session.
func (c *Client) Connect(ctx context.Context, configs []ServerConfig) ([]ServerStatus, error) {
	if c == nil {
		return nil, ErrClientClosed
	}
	if len(configs) == 0 {
		return nil, ErrNoServers
	}
	if err := validateConfigs(configs); err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClientClosed
	}
	if c.connected {
		c.mu.Unlock()
		return nil, ErrAlreadyConnected
	}
	c.connected = true
	// Register before releasing the lock so Close cannot miss this setup and
	// return while a session is still being created.
	c.setupWG.Add(1)
	c.mu.Unlock()
	defer c.setupWG.Done()

	// Setup honors both the caller's context and client shutdown. Canceling
	// this context after Connect returns does not close the established
	// session; Close owns the session lifetime.
	connectCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.setupCtx, cancel)
	defer stop()

	statuses := make([]ServerStatus, 0, len(configs))
	for index := range configs {
		config := &configs[index]
		srv := &server{
			config:         cloneConfig(*config),
			timeouts:       config.Timeouts.resolve(),
			maxResultBytes: resolveMaxResultBytes(config.MaxResultBytes),
			setupDone:      make(chan struct{}),
		}
		// Register every configured server before setup, including when the
		// caller's context is already done. A server with no session stays in
		// the registry so Reconnect can retry it without replacing the whole
		// client. Reconnect waits for setupDone before installing a
		// replacement, so it cannot be overwritten by this setup. Close can
		// see the server and waits for setupWG before closing any session it
		// creates.
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			close(srv.setupDone)
			statuses = append(statuses, ServerStatus{
				Name:   config.Name,
				Status: StatusFailed,
				Err:    ErrClientClosed,
			})
			continue
		}
		c.servers = append(c.servers, srv)
		c.byName[srv.config.Name] = srv
		c.mu.Unlock()
		statuses = append(statuses, c.setupServer(connectCtx, config, srv))
	}
	return statuses, nil
}

// setupServer dials one configured server and lists its tools. The caller must
// register srv first. setupDone is closed when setup finishes, successfully or
// not, so a concurrent Reconnect can wait for the initial session to be
// installed before replacing it.
func (c *Client) setupServer(connectCtx context.Context, config *ServerConfig, srv *server) ServerStatus {
	defer close(srv.setupDone)

	status := ServerStatus{Name: config.Name}
	if ctxErr := connectCtx.Err(); ctxErr != nil {
		status.Status = StatusFailed
		status.Err = contextOperationError("connect", ctxErr)
		return status
	}
	if err := srv.lifecycle.LockContext(connectCtx); err != nil {
		status.Status = StatusFailed
		if c.isClosed() {
			status.Err = ErrClientClosed
		} else {
			status.Err = contextOperationError("connect", err)
		}
		return status
	}

	dialCtx, dialCancel := withDeadline(connectCtx, srv.timeouts.Connect)
	sess, err := c.dial(dialCtx, *config, c.notifications(srv))
	switch {
	case err == nil && sess == nil:
		err = errors.New("mcp: dial returned no session")
	case err == nil:
		// A dial that returns after its deadline is still a timeout.
		// Caller cancellation is also final; client shutdown is not, so
		// setup can report ErrClientClosed.
		if ctxErr := dialCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
			err = ctxErr
		} else if ctxErr := connectCtx.Err(); ctxErr != nil {
			err = ctxErr
		}
	}
	if err != nil {
		switch {
		case c.isClosed():
			// Shutdown wins over the canceled or failed dial.
			err = ErrClientClosed
		case !errors.Is(err, ErrClientClosed):
			err = operationError("connect", err, connectCtx, dialCtx)
		}
	}
	dialCancel()

	if err == nil && c.isClosed() {
		err = ErrClientClosed
	}

	if err == nil {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		srv.mu.Lock()
		srv.session = sess
		srv.sessionCtx = sessionCtx
		srv.sessionCancel = sessionCancel
		srv.mu.Unlock()

		var tools []*sdk.Tool
		catalogCtx, catalogCancel := withDeadline(connectCtx, srv.timeouts.Catalog)
		tools, err = listTools(catalogCtx, sess)
		if err == nil {
			// A catalog that returns after its deadline is still a
			// timeout. Client shutdown is not final here, so setup can
			// report ErrClientClosed.
			if ctxErr := catalogCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
				err = ctxErr
			} else if ctxErr := connectCtx.Err(); ctxErr != nil {
				err = ctxErr
			}
		}
		if err != nil {
			if c.isClosed() {
				err = ErrClientClosed
			} else {
				err = operationError("list tools", err, connectCtx, catalogCtx)
			}
		}
		catalogCancel()
		if err == nil {
			initialization := sess.InitializeResult()
			version := ""
			instructions := ""
			if initialization != nil {
				version = initialization.ProtocolVersion
				instructions = initialization.Instructions
			}
			srv.mu.Lock()
			srv.tools = tools
			srv.instructions = instructions
			srv.mu.Unlock()

			status.Status = StatusConnected
			status.ProtocolVersion = version
		}
		if err != nil {
			srv.mu.Lock()
			cancelSession := srv.sessionCancel
			srv.session = nil
			srv.sessionCtx = nil
			srv.sessionCancel = nil
			srv.tools = nil
			srv.mu.Unlock()
			if cancelSession != nil {
				cancelSession()
			}
		}
	}
	srv.lifecycle.Unlock()
	if err != nil {
		setupErr := redactURLError(err, config.URL)
		// Classify from the setup error so a cleanup error cannot change the
		// reported status, for example to auth-required.
		status.Status = statusForError(setupErr)
		if sess != nil {
			if closeErr := sess.Close(); closeErr != nil {
				setupErr = errors.Join(setupErr,
					fmt.Errorf("mcp: close server %q session: %w", config.Name, closeErr))
			}
		}
		status.Err = setupErr
	}
	return status
}

func statusForError(err error) Status {
	if errors.Is(err, ErrAuthRequired) {
		return StatusAuthRequired
	}
	return StatusFailed
}

// Tools returns the connected servers' tools as Gojent tools, named
// <server>_<tool>. It fails before any model call when two tools normalize to
// the same name.
func (c *Client) Tools() ([]tool.Tool, error) {
	if c == nil {
		return nil, ErrClientClosed
	}

	servers, err := c.snapshotServers()
	if err != nil {
		return nil, err
	}

	type source struct {
		server string
		tool   string
	}
	seen := make(map[string]source)
	var tools []tool.Tool
	for _, srv := range servers {
		srv.mu.RLock()
		definitions := append([]*sdk.Tool(nil), srv.tools...)
		srv.mu.RUnlock()
		for _, definition := range definitions {
			if definition == nil {
				return nil, fmt.Errorf("mcp: server %q returned a nil tool", srv.config.Name)
			}
			if !toolAllowed(srv.config, definition.Name) {
				continue
			}
			name, err := toolName(srv.config.Name, definition.Name)
			if err != nil {
				return nil, fmt.Errorf("mcp: server %q: %w", srv.config.Name, err)
			}
			if previous, ok := seen[name]; ok {
				return nil, fmt.Errorf(
					"%w: %q is produced by server %q tool %q and server %q tool %q",
					ErrToolNameCollision, name,
					previous.server, previous.tool, srv.config.Name, definition.Name,
				)
			}
			seen[name] = source{server: srv.config.Name, tool: definition.Name}

			schema, err := normalizeSchema(definition.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("mcp: server %q tool %q: %w", srv.config.Name, definition.Name, err)
			}
			tools = append(tools, &serverTool{
				client:         c,
				server:         srv.config.Name,
				name:           name,
				definition:     definition,
				schema:         schema,
				timeouts:       srv.timeouts,
				maxResultBytes: srv.maxResultBytes,
			})
		}
	}
	return tools, nil
}

// ToolOrigin reports the exact configured server name and raw MCP tool name
// behind a normalized Gojent tool name returned by Tools. It reports ok false
// when the name is not currently exposed: unknown, excluded by a server's
// allow or deny list, produced by more than one tool, owned by a server with
// no session, or queried on a closed client. Results come from the live
// catalog, so a list-changed refresh or reconnect is visible immediately.
func (c *Client) ToolOrigin(name string) (serverName, rawName string, ok bool) {
	if c == nil {
		return "", "", false
	}
	servers, err := c.snapshotServers()
	if err != nil {
		return "", "", false
	}
	for _, srv := range servers {
		srv.mu.RLock()
		connected := srv.session != nil
		definitions := append([]*sdk.Tool(nil), srv.tools...)
		srv.mu.RUnlock()
		if !connected {
			continue
		}
		for _, definition := range definitions {
			if definition == nil || !toolAllowed(srv.config, definition.Name) {
				continue
			}
			normalized, err := toolName(srv.config.Name, definition.Name)
			if err != nil || normalized != name {
				continue
			}
			if ok && (serverName != srv.config.Name || rawName != definition.Name) {
				// Two exposed tools normalize to one name, so no single origin
				// is authoritative. Tools reports the same case as a collision.
				return "", "", false
			}
			serverName, rawName, ok = srv.config.Name, definition.Name, true
		}
	}
	return serverName, rawName, ok
}

func (c *Client) snapshotServers() ([]*server, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, ErrClientClosed
	}
	return append([]*server(nil), c.servers...), nil
}

func (c *Client) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

// Instructions returns the guidance that connected servers returned during
// initialization, in configuration order. Servers without instructions are
// omitted. The host decides how to present it; the adapter never changes an
// agent's system prompt.
func (c *Client) Instructions() []ServerInstructions {
	if c == nil {
		return nil
	}
	servers, err := c.snapshotServers()
	if err != nil {
		return nil
	}
	var instructions []ServerInstructions
	for _, srv := range servers {
		srv.mu.RLock()
		text := srv.instructions
		srv.mu.RUnlock()
		if text == "" {
			continue
		}
		instructions = append(instructions, ServerInstructions{
			Name:         srv.config.Name,
			Instructions: text,
		})
	}
	return instructions
}

func toolAllowed(config ServerConfig, name string) bool {
	if len(config.AllowedTools) > 0 && !slices.Contains(config.AllowedTools, name) {
		return false
	}
	return !slices.Contains(config.DeniedTools, name)
}

// Close closes every server session and waits for its subprocess to exit. It
// is idempotent; concurrent callers wait for the same shutdown and receive the
// same joined error.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.closeStarted != nil {
		select {
		case c.closeStarted <- struct{}{}:
		default:
		}
	}

	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.setupCancel()
		servers := append([]*server(nil), c.servers...)
		c.servers = nil
		c.byName = nil
		c.mu.Unlock()

		// Setup operations hold setupWG until every session they created is
		// either registered or closed. Waiting here makes Close's subprocess
		// and stream guarantee hold even when a connect or reconnect is still
		// dialing or listing.
		c.setupWG.Wait()

		var errs []error
		for _, srv := range servers {
			srv.mu.Lock()
			sess := srv.session
			cancelSession := srv.sessionCancel
			srv.session = nil
			srv.sessionCtx = nil
			srv.sessionCancel = nil
			srv.mu.Unlock()
			if cancelSession != nil {
				cancelSession()
			}
			if sess == nil {
				continue
			}
			if err := sess.Close(); err != nil {
				errs = append(errs, fmt.Errorf("mcp: close server %q: %w", srv.config.Name, err))
			}
		}
		// Callbacks run off the notification path. Wait for any in flight so
		// Close does not return while the host is still being notified.
		c.callbackWG.Wait()
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

// Reconnect replaces one connected server's session with a new one. It
// detaches and cancels the old session before doing any work, closes it, then
// dials the replacement, so at most one session exists at a time. A failed
// reconnect leaves the server without a session or catalog; a later Reconnect
// retries from the same configuration.
//
// Reconnect waits for the server's initial Connect setup to finish before
// detaching its session. Without that wait, a setup dial that is still running
// could install its session after the replacement and leave the replacement
// open.
func (c *Client) Reconnect(ctx context.Context, name string) error {
	if c == nil {
		return ErrClientClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	srv, err := c.lookupServer(name)
	if err != nil {
		return err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClientClosed
	}
	c.setupWG.Add(1)
	c.mu.Unlock()
	defer c.setupWG.Done()

	connectCtx, cancel := c.operationContext(ctx)
	defer cancel()

	if err := connectCtx.Err(); err != nil {
		return err
	}

	// Connect registers a server before its first dial. Wait for that setup to
	// finish so the initial dial cannot install its session over the
	// replacement installed below. Wait before serializing reconnects so a
	// second caller is not stuck behind the first caller's setup wait.
	if c.reconnectWaiting != nil {
		select {
		case c.reconnectWaiting <- struct{}{}:
		default:
		}
	}
	select {
	case <-srv.setupDone:
	case <-connectCtx.Done():
		return connectCtx.Err()
	}
	if err := connectCtx.Err(); err != nil {
		return err
	}

	// The lock wait is context-aware: a second Reconnect whose deadline ends
	// while another reconnect is dialing returns instead of blocking on a
	// plain mutex.
	if err := srv.reconnectMu.LockContext(connectCtx); err != nil {
		return err
	}
	defer srv.reconnectMu.Unlock()
	if err := connectCtx.Err(); err != nil {
		return err
	}

	srv.mu.Lock()
	srv.reconnecting = true
	srv.pendingCatalog = nil
	srv.mu.Unlock()
	defer func() {
		srv.mu.Lock()
		srv.reconnecting = false
		srv.pendingCatalog = nil
		srv.mu.Unlock()
	}()

	// Detach and cancel before touching lifecycle, which a catalog refresh can
	// hold across a remote list call. The cancel releases that request, so an
	// unresponsive server cannot block reconnect behind the refresh lock. While
	// the session is detached, refreshes observe no session and return without
	// touching the catalog.
	srv.mu.Lock()
	old := srv.session
	cancelOld := srv.sessionCancel
	srv.session = nil
	srv.sessionCtx = nil
	srv.sessionCancel = nil
	srv.tools = nil
	srv.instructions = ""
	srv.resources = nil
	srv.resourceTemplates = nil
	srv.resourcesLoaded = false
	srv.templatesLoaded = false
	srv.prompts = nil
	srv.promptsLoaded = false
	srv.mu.Unlock()
	if cancelOld != nil {
		cancelOld()
	}
	if old != nil {
		if err := old.Close(); err != nil {
			return fmt.Errorf("mcp: reconnect %q: close old session: %w", name, err)
		}
	}
	if err := connectCtx.Err(); err != nil {
		return err
	}

	// The session stays detached while dialing, so a notification refresh sees
	// nil and returns; install the replacement and its catalog atomically.
	dialCtx, dialCancel := withDeadline(connectCtx, srv.timeouts.Connect)
	sess, err := c.dial(dialCtx, srv.config, c.notifications(srv))
	switch {
	case err == nil && sess == nil:
		err = errors.New("mcp: dial returned no session")
	case err == nil:
		if ctxErr := dialCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
			err = ctxErr
		} else if ctxErr := connectCtx.Err(); ctxErr != nil {
			err = ctxErr
		}
	}
	if err != nil {
		err = operationError("connect", err, connectCtx, dialCtx)
	}
	dialCancel()
	if err != nil {
		if sess != nil {
			if closeErr := sess.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("mcp: close replacement session: %w", closeErr))
			}
		}
		return redactURLError(fmt.Errorf("mcp: reconnect %q: %w", name, err), srv.config.URL)
	}

	catalogCtx, catalogCancel := withDeadline(connectCtx, srv.timeouts.Catalog)
	tools, err := listTools(catalogCtx, sess)
	if err == nil {
		if ctxErr := catalogCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
			err = ctxErr
		} else if ctxErr := connectCtx.Err(); ctxErr != nil {
			err = ctxErr
		}
	}
	if err != nil {
		err = operationError("list tools", err, connectCtx, catalogCtx)
	}
	catalogCancel()
	if err != nil {
		err = redactURLError(err, srv.config.URL)
		if closeErr := sess.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("mcp: close replacement session: %w", closeErr))
		}
		return fmt.Errorf("mcp: reconnect %q: %w", name, err)
	}
	if err := connectCtx.Err(); err != nil {
		if closeErr := sess.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("mcp: close replacement session: %w", closeErr))
		}
		return err
	}

	instructions := ""
	if initialization := sess.InitializeResult(); initialization != nil {
		instructions = initialization.Instructions
	}
	sessionCtx, sessionCancel := context.WithCancel(context.Background())

	srv.mu.Lock()
	srv.session = sess
	srv.sessionCtx = sessionCtx
	srv.sessionCancel = sessionCancel
	srv.tools = tools
	srv.instructions = instructions
	srv.reconnecting = false
	pending := srv.pendingCatalog
	srv.pendingCatalog = nil
	srv.mu.Unlock()
	if len(pending) > 0 {
		// Notifications that arrived while the old session was detached could
		// not refresh anything. Replay them against the replacement without
		// blocking Reconnect on a catalog lock.
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil
		}
		c.callbackWG.Add(1)
		c.mu.Unlock()
		go func() {
			defer c.callbackWG.Done()
			for kind := range pending {
				c.refreshCatalog(context.Background(), srv, kind)
			}
		}()
	}
	return nil
}

func (c *Client) lookupServer(name string) (*server, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, ErrClientClosed
	}
	srv, ok := c.byName[name]
	if !ok {
		return nil, fmt.Errorf("mcp: server %q is not connected", name)
	}
	return srv, nil
}

// sessionContext returns the session and a context that ends when the session
// is replaced or closed. Callers combine it with their own context so a
// reconnect or Close can cancel the in-flight request instead of waiting for an
// unresponsive server.
func (c *Client) sessionContext(name string) (session, context.Context, error) {
	srv, err := c.lookupServer(name)
	if err != nil {
		return nil, nil, err
	}
	srv.mu.RLock()
	defer srv.mu.RUnlock()
	if srv.session == nil || srv.sessionCtx == nil {
		return nil, nil, fmt.Errorf("mcp: server %q is not connected", name)
	}
	return srv.session, srv.sessionCtx, nil
}

// operationContext bounds setup, catalog, and call work by the caller's
// context, client shutdown, and any extra session lifetime contexts. Close
// cancels setupCtx, so in-flight work returns instead of leaving a session
// behind.
func (c *Client) operationContext(parent context.Context, extra ...context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	stops := []func() bool{context.AfterFunc(c.setupCtx, cancel)}
	for _, other := range extra {
		if other != nil {
			stops = append(stops, context.AfterFunc(other, cancel))
		}
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

func (c *Client) notifications(srv *server) notifications {
	return notifications{
		tools: func(ctx context.Context) {
			c.refreshCatalog(ctx, srv, CatalogTools)
		},
		resources: func(ctx context.Context) {
			c.refreshCatalog(ctx, srv, CatalogResources)
		},
		prompts: func(ctx context.Context) {
			c.refreshCatalog(ctx, srv, CatalogPrompts)
		},
		elicitation: c.elicitationCapabilities(),
	}
}

// refreshCatalog updates one cached catalog and tells the host. A refresh
// failure keeps the previous catalog and is reported in CatalogChange.Err.
func (c *Client) refreshCatalog(ctx context.Context, srv *server, kind CatalogKind) {
	srv.mu.Lock()
	if srv.reconnecting {
		if srv.pendingCatalog == nil {
			srv.pendingCatalog = make(map[CatalogKind]bool)
		}
		srv.pendingCatalog[kind] = true
		srv.mu.Unlock()
		return
	}
	srv.mu.Unlock()

	change := CatalogChange{Server: srv.config.Name, Kind: kind}
	change.Err = c.refreshCatalogLocked(ctx, srv, kind)
	if errors.Is(change.Err, errRefreshObsolete) {
		return
	}
	c.notifyCatalogChange(change)
}

// notifyCatalogChange hands a catalog change to the host off the SDK
// notification path. Running the callback in its own goroutine lets a host
// call Reconnect from the callback without blocking the session close that
// reconnect performs. Close waits for in-flight callbacks and drops new ones.
func (c *Client) notifyCatalogChange(change CatalogChange) {
	handler := c.onCatalogChange
	if handler == nil {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.callbackWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.callbackWG.Done()
		handler(change)
	}()
}

func (c *Client) refreshCatalogLocked(ctx context.Context, srv *server, kind CatalogKind) error {
	if err := srv.lifecycle.LockContext(ctx); err != nil {
		return errRefreshObsolete
	}
	defer srv.lifecycle.Unlock()

	srv.mu.RLock()
	sess := srv.session
	sessionCtx := srv.sessionCtx
	srv.mu.RUnlock()
	if sess == nil {
		return errRefreshObsolete
	}
	refreshCtx, cancel := c.operationContext(ctx, sessionCtx)
	defer cancel()
	refreshCtx, cancelCatalog := withDeadline(refreshCtx, srv.timeouts.Catalog)
	defer cancelCatalog()

	switch kind {
	case CatalogTools:
		tools, err := listTools(refreshCtx, sess)
		if err != nil {
			if !c.sessionCurrent(srv, sess) {
				return errRefreshObsolete
			}
			return fmt.Errorf("mcp: refresh %s for %q: %w", kind, srv.config.Name, catalogError("refresh tools", err, refreshCtx))
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if srv.session != sess {
			return errRefreshObsolete
		}
		srv.tools = tools
	case CatalogResources:
		resources, templates, err := listResourceCatalogs(refreshCtx, srv.config.Name, sess)
		if err != nil {
			if !c.sessionCurrent(srv, sess) {
				return errRefreshObsolete
			}
			return fmt.Errorf("mcp: refresh %s for %q: %w", kind, srv.config.Name, catalogError("refresh resources", err, refreshCtx))
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if srv.session != sess {
			return errRefreshObsolete
		}
		srv.resources = resources
		srv.resourceTemplates = templates
		srv.resourcesLoaded = true
		srv.templatesLoaded = true
	case CatalogPrompts:
		prompts, err := listPrompts(refreshCtx, srv.config.Name, sess)
		if err != nil {
			if !c.sessionCurrent(srv, sess) {
				return errRefreshObsolete
			}
			return fmt.Errorf("mcp: refresh %s for %q: %w", kind, srv.config.Name, catalogError("refresh prompts", err, refreshCtx))
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if srv.session != sess {
			return errRefreshObsolete
		}
		srv.prompts = prompts
		srv.promptsLoaded = true
	default:
		return fmt.Errorf("mcp: unknown catalog kind %q", kind)
	}
	return nil
}

func (c *Client) sessionCurrent(srv *server, sess session) bool {
	srv.mu.RLock()
	defer srv.mu.RUnlock()
	return srv.session == sess
}

func dialStdio(ctx context.Context, config ServerConfig, notify notifications) (session, error) {
	env, err := buildEnv(config.Env)
	if err != nil {
		return nil, err
	}
	// Command, Args, Dir, and Env are application configuration, not model
	// input. The adapter never builds a shell command from tool arguments.
	command := exec.Command(config.Command, config.Args...)
	command.Dir = config.Dir
	command.Env = env

	client := newSDKClient(notify)
	sess, err := client.Connect(ctx, &sdk.CommandTransport{Command: command}, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp: connect %q: %w", config.Name, err)
	}
	return sess, nil
}

// newSDKClient creates the SDK client used for every session. Multi-round-trip
// requests are disabled because this adapter owns the elicitation loop and its
// round bound; the SDK handler only answers server-initiated requests on
// legacy revisions, where declining is the safe default. The list-changed
// handlers feed the adapter's catalog refresh; the SDK subscribes only to the
// catalogs the server advertises.
func newSDKClient(notify notifications) *sdk.Client {
	capabilities := &sdk.ClientCapabilities{}
	options := &sdk.ClientOptions{
		Capabilities:   capabilities,
		MultiRoundTrip: &sdk.MultiRoundTripOptions{Disabled: true},
	}
	if notify.elicitation != nil {
		capabilities.Elicitation = notify.elicitation
		options.ElicitationHandler = func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
			return &sdk.ElicitResult{Action: "decline"}, nil
		}
	}
	if notify.tools != nil {
		options.ToolListChangedHandler = func(ctx context.Context, _ *sdk.ToolListChangedRequest) {
			notify.tools(ctx)
		}
	}
	if notify.resources != nil {
		options.ResourceListChangedHandler = func(ctx context.Context, _ *sdk.ResourceListChangedRequest) {
			notify.resources(ctx)
		}
	}
	if notify.prompts != nil {
		options.PromptListChangedHandler = func(ctx context.Context, _ *sdk.PromptListChangedRequest) {
			notify.prompts(ctx)
		}
	}
	return sdk.NewClient(&sdk.Implementation{Name: "gojent", Version: "dev"}, options)
}

func listTools(ctx context.Context, sess session) ([]*sdk.Tool, error) {
	return listAll(ctx, "tools", func(ctx context.Context, cursor string) ([]*sdk.Tool, string, error) {
		result, err := sess.ListTools(ctx, &sdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return result.Tools, result.NextCursor, nil
	})
}

// listAll follows a paginated catalog to a complete list. A server that
// repeats a cursor is reported rather than looping forever.
func listAll[T any](ctx context.Context, kind string, fetch func(context.Context, string) ([]T, string, error)) ([]T, error) {
	var items []T
	seen := make(map[string]struct{})
	cursor := ""
	for {
		page, next, err := fetch(ctx, cursor)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("mcp: list %s: %w", kind, ctxErr)
			}
			return nil, fmt.Errorf("mcp: list %s: %w", kind, err)
		}
		items = append(items, page...)
		if next == "" {
			return items, nil
		}
		if _, duplicate := seen[next]; duplicate {
			return nil, fmt.Errorf("mcp: list %s: server repeated cursor %q", kind, next)
		}
		seen[next] = struct{}{}
		cursor = next
	}
}

func validateConfigs(configs []ServerConfig) error {
	seen := make(map[string]string, len(configs))
	for index := range configs {
		config := &configs[index]
		if strings.TrimSpace(config.Name) == "" {
			return fmt.Errorf("mcp: server config %d: name is required", index)
		}
		normalized := normalizeSegment(config.Name)
		if normalized == "" {
			return fmt.Errorf("mcp: server config %d: name %q has no usable ASCII characters", index, config.Name)
		}
		if previous, ok := seen[normalized]; ok {
			return fmt.Errorf("mcp: server names %q and %q normalize to the same prefix %q", previous, config.Name, normalized)
		}
		seen[normalized] = config.Name

		if config.MaxResultBytes < 0 {
			return fmt.Errorf("mcp: server %q: max result bytes must not be negative", config.Name)
		}
		hasCommand := strings.TrimSpace(config.Command) != ""
		hasURL := strings.TrimSpace(config.URL) != ""
		switch {
		case hasCommand && hasURL:
			return fmt.Errorf("mcp: server %q: set exactly one of command or url", config.Name)
		case hasCommand:
			if len(config.Headers) > 0 || config.HTTPClient != nil || config.Auth != nil {
				return fmt.Errorf("mcp: server %q: http options require url", config.Name)
			}
			if _, err := buildEnv(config.Env); err != nil {
				return fmt.Errorf("mcp: server %q: %w", config.Name, err)
			}
		case hasURL:
			if len(config.Args) > 0 || config.Dir != "" || len(config.Env) > 0 {
				return fmt.Errorf("mcp: server %q: stdio options require command", config.Name)
			}
			if err := validateHTTPConfig(config); err != nil {
				return err
			}
		default:
			return fmt.Errorf("mcp: server %q: command or url is required", config.Name)
		}
	}
	return nil
}

// withDeadline applies one operation's deadline. A non-positive timeout
// disables it and leaves the parent's deadline authoritative.
func withDeadline(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

// operationError classifies an error from an operation whose context is
// derived from parent. The earlier deadline wins.
func operationError(op string, err error, parent, derived context.Context) error {
	if ctxErr := parent.Err(); ctxErr != nil {
		return contextOperationError(op, ctxErr)
	}
	if ctxErr := derived.Err(); ctxErr != nil {
		return contextOperationError(op, ctxErr)
	}
	return fmt.Errorf("mcp: %s: %w", op, err)
}

func contextOperationError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s: %w", ErrTimeout, op, err)
	}
	return fmt.Errorf("mcp: %s: %w", op, err)
}

func catalogError(op string, err error, ctx context.Context) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return contextOperationError(op, ctxErr)
	}
	return err
}

func cloneConfig(config ServerConfig) ServerConfig {
	clone := config
	clone.Args = append([]string(nil), config.Args...)
	clone.Env = append([]string(nil), config.Env...)
	clone.AllowedTools = append([]string(nil), config.AllowedTools...)
	clone.DeniedTools = append([]string(nil), config.DeniedTools...)
	clone.Headers = cloneHeaders(config.Headers)
	return clone
}

// buildEnv combines a platform minimum with the configured allowlist. The
// result is sorted so children observe a stable environment.
func buildEnv(allowlist []string) ([]string, error) {
	environment := make(map[string]string)
	for _, name := range platformEnvNames() {
		if value, ok := os.LookupEnv(name); ok {
			environment[name] = value
		}
	}
	for index, entry := range allowlist {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("environment entry %d: want KEY=VALUE", index)
		}
		environment[name] = value
	}

	names := make([]string, 0, len(environment))
	for name := range environment {
		names = append(names, name)
	}
	sort.Strings(names)

	env := make([]string, 0, len(names))
	for _, name := range names {
		env = append(env, name+"="+environment[name])
	}
	return env, nil
}

func platformEnvNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"COMSPEC", "PATHEXT", "SYSTEMROOT", "TEMP", "TMP", "USERPROFILE", "WINDIR"}
	}
	return []string{"HOME", "LANG", "LC_ALL", "PATH", "TMPDIR"}
}
