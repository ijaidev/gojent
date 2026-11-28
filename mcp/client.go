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
// and collision checks, and server instructions are exposed separately. A tool
// call that needs host input uses multi-round-trip elicitation and an optional
// ElicitationHandler. Gojent's policy and approver remain the final gate for
// every call.
//
// Resources and prompts stay host APIs: Resources, ResourceTemplates,
// ReadResource, Prompts, and GetPrompt return Gojent parts and messages that
// the host may inject into a run. They never enter the model's tool list.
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
	// ErrToolNameCollision reports two server tools whose names normalize to
	// the same Gojent tool name.
	ErrToolNameCollision = errors.New("mcp: tool name collision")
	// ErrTimeout reports a connection, catalog, or tool call deadline that
	// expired. Errors also match context.DeadlineExceeded.
	ErrTimeout = errors.New("mcp: timeout")
)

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

type server struct {
	config         ServerConfig
	timeouts       Timeouts
	maxResultBytes int64
	session        session
	tools          []*sdk.Tool
	instructions   string
}

// Option configures a Client at construction.
type Option func(*Client)

// Client owns MCP server sessions and their tool catalogs.
//
// Connect must be called once before Tools or any returned tool. Tools and
// Execute are safe for concurrent use; Close is safe to call concurrently
// with Connect, Tools, and Execute and is idempotent.
type Client struct {
	dial func(context.Context, ServerConfig) (session, error)

	elicitationHandler ElicitationHandler

	mu        sync.RWMutex
	servers   []*server
	byName    map[string]*server
	connected bool
	closed    bool

	setupCtx    context.Context
	setupCancel context.CancelFunc
	setupWG     sync.WaitGroup

	closeOnce sync.Once
	closeErr  error
}

// New creates a client for stdio and Streamable HTTP servers.
func New(options ...Option) *Client {
	return newClient(dialServer, options...)
}

func dialServer(ctx context.Context, config ServerConfig) (session, error) {
	if strings.TrimSpace(config.URL) != "" {
		return dialHTTP(ctx, config)
	}
	return dialStdio(ctx, config)
}

func newClient(dial func(context.Context, ServerConfig) (session, error), options ...Option) *Client {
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
func (c *Client) Connect(ctx context.Context, configs []ServerConfig) ([]ServerStatus, error) {
	if c == nil {
		return nil, ErrClientClosed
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
		status := ServerStatus{Name: config.Name}
		if ctxErr := connectCtx.Err(); ctxErr != nil {
			status.Status = StatusFailed
			status.Err = contextOperationError("connect", ctxErr)
			statuses = append(statuses, status)
			continue
		}
		timeouts := config.Timeouts.resolve()

		dialCtx, dialCancel := withDeadline(connectCtx, timeouts.Connect)
		sess, err := c.dial(dialCtx, *config)
		switch {
		case err == nil && sess == nil:
			err = errors.New("mcp: dial returned no session")
		case err == nil:
			// A dial that returns after its deadline is still a timeout.
			// Caller cancellation is also final; client shutdown is not, so
			// addServer can report ErrClientClosed.
			if ctxErr := dialCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
				err = ctxErr
			} else if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
		}
		if err != nil {
			err = operationError("connect", err, connectCtx, dialCtx)
			if sess != nil {
				_ = sess.Close()
				sess = nil
			}
		}
		dialCancel()

		if err == nil {
			var tools []*sdk.Tool
			catalogCtx, catalogCancel := withDeadline(connectCtx, timeouts.Catalog)
			tools, err = listTools(catalogCtx, sess)
			if err == nil {
				// A catalog that returns after its deadline is still a
				// timeout. Client shutdown is not final here, so addServer
				// can report ErrClientClosed.
				if ctxErr := catalogCtx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
					err = ctxErr
				} else if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
			}
			if err != nil {
				err = operationError("list tools", err, connectCtx, catalogCtx)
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
				err = c.addServer(&server{
					config:         cloneConfig(*config),
					timeouts:       timeouts,
					maxResultBytes: resolveMaxResultBytes(config.MaxResultBytes),
					session:        sess,
					tools:          tools,
					instructions:   instructions,
				})
				if err == nil {
					status.Status = StatusConnected
					status.ProtocolVersion = version
				}
			}
			if err != nil {
				_ = sess.Close()
			}
		}
		if err != nil {
			status.Status = statusForError(err)
			status.Err = err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func statusForError(err error) Status {
	if errors.Is(err, ErrAuthRequired) {
		return StatusAuthRequired
	}
	return StatusFailed
}

func (c *Client) addServer(srv *server) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClientClosed
	}
	c.servers = append(c.servers, srv)
	c.byName[srv.config.Name] = srv
	return nil
}

// Tools returns the connected servers' tools as Gojent tools, named
// <server>_<tool>. It fails before any model call when two tools normalize to
// the same name.
func (c *Client) Tools() ([]tool.Tool, error) {
	if c == nil {
		return nil, ErrClientClosed
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClientClosed
	}
	servers := append([]*server(nil), c.servers...)
	c.mu.RUnlock()

	type source struct {
		server string
		tool   string
	}
	seen := make(map[string]source)
	var tools []tool.Tool
	for _, srv := range servers {
		for _, definition := range srv.tools {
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

// Instructions returns the guidance that connected servers returned during
// initialization, in configuration order. Servers without instructions are
// omitted. The host decides how to present it; the adapter never changes an
// agent's system prompt.
func (c *Client) Instructions() []ServerInstructions {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil
	}
	var instructions []ServerInstructions
	for _, srv := range c.servers {
		if srv.instructions == "" {
			continue
		}
		instructions = append(instructions, ServerInstructions{
			Name:         srv.config.Name,
			Instructions: srv.instructions,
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

	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.setupCancel()
		servers := c.servers
		c.servers = nil
		c.byName = nil
		c.mu.Unlock()

		// Connect holds setupWG until every session it created is either
		// registered or closed. Waiting here makes Close's subprocess
		// guarantee hold even when setup is still dialing or listing.
		c.setupWG.Wait()

		var errs []error
		for _, srv := range servers {
			if err := srv.session.Close(); err != nil {
				errs = append(errs, fmt.Errorf("mcp: close server %q: %w", srv.config.Name, err))
			}
		}
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

func (c *Client) session(name string) (session, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, ErrClientClosed
	}
	srv, ok := c.byName[name]
	if !ok || srv.session == nil {
		return nil, fmt.Errorf("mcp: server %q is not connected", name)
	}
	return srv.session, nil
}

func dialStdio(ctx context.Context, config ServerConfig) (session, error) {
	env, err := buildEnv(config.Env)
	if err != nil {
		return nil, err
	}
	command := exec.Command(config.Command, config.Args...)
	command.Dir = config.Dir
	command.Env = env

	client := newSDKClient()
	sess, err := client.Connect(ctx, &sdk.CommandTransport{Command: command}, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp: connect %q: %w", config.Name, err)
	}
	return sess, nil
}

// newSDKClient creates the SDK client used for every session. Multi-round-trip
// requests are disabled because this adapter owns the elicitation loop and its
// round bound; the SDK handler only answers server-initiated requests on
// legacy revisions, where declining is the safe default.
func newSDKClient() *sdk.Client {
	return sdk.NewClient(
		&sdk.Implementation{Name: "gojent", Version: "dev"},
		&sdk.ClientOptions{
			Capabilities: &sdk.ClientCapabilities{
				Elicitation: &sdk.ElicitationCapabilities{
					Form: &sdk.FormElicitationCapabilities{},
					URL:  &sdk.URLElicitationCapabilities{},
				},
			},
			MultiRoundTrip: &sdk.MultiRoundTripOptions{Disabled: true},
			ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
				return &sdk.ElicitResult{Action: "decline"}, nil
			},
		},
	)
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
