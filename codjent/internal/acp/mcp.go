package acp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/mcp"
)

// mcpEnvVar is one ACP stdio environment entry. Values are credentials and
// must never be logged, echoed in errors, or persisted.
type mcpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// mcpHTTPHeader is one ACP HTTP header entry. Values are credentials.
type mcpHTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// mcpServerParams is one ACP v2 mcpServers entry. The type discriminator selects
// the stdio or Streamable HTTP fields.
type mcpServerParams struct {
	Type    string          `json:"type"`
	Name    string          `json:"name"`
	Command string          `json:"command"`
	Args    []string        `json:"args"`
	Env     []mcpEnvVar     `json:"env"`
	URL     string          `json:"url"`
	Headers []mcpHTTPHeader `json:"headers"`
}

// mcpNotice describes one ACP warning notice to emit after session setup.
type mcpNotice struct {
	title       string
	description string
}

// parseMCPServers validates ACP mcpServers and converts them to mcpcfg entries.
// Error messages name the entry and field but never include environment or
// header values.
func parseMCPServers(raw []json.RawMessage) ([]mcpcfg.ServerConfig, *rpcError) {
	if len(raw) == 0 {
		return nil, nil
	}
	configs := make([]mcpcfg.ServerConfig, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for index, item := range raw {
		var params mcpServerParams
		if err := json.Unmarshal(item, &params); err != nil {
			return nil, invalidParams("mcpServers[%d]: invalid server configuration", index)
		}
		name := strings.TrimSpace(params.Name)
		if name == "" {
			return nil, invalidParams("mcpServers[%d]: name is required", index)
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, invalidParams("mcpServers[%d]: duplicate server name %q", index, name)
		}
		seen[name] = struct{}{}

		switch params.Type {
		case "stdio":
			config, rpcErr := stdioServerConfig(index, name, params)
			if rpcErr != nil {
				return nil, rpcErr
			}
			configs = append(configs, config)
		case "http":
			config, rpcErr := httpServerConfig(index, name, params)
			if rpcErr != nil {
				return nil, rpcErr
			}
			configs = append(configs, config)
		case "":
			return nil, invalidParams("mcpServers[%d]: type is required", index)
		default:
			return nil, invalidParams("mcpServers[%d]: unsupported transport type %q", index, params.Type)
		}
	}
	return configs, nil
}

func stdioServerConfig(index int, name string, params mcpServerParams) (mcpcfg.ServerConfig, *rpcError) {
	if strings.TrimSpace(params.URL) != "" || len(params.Headers) > 0 {
		return mcpcfg.ServerConfig{}, invalidParams(
			"mcpServers[%d]: a stdio server must not set url or headers", index)
	}
	command := strings.TrimSpace(params.Command)
	if command == "" {
		return mcpcfg.ServerConfig{}, invalidParams("mcpServers[%d]: command is required", index)
	}
	if !filepath.IsAbs(command) {
		return mcpcfg.ServerConfig{}, invalidParams("mcpServers[%d]: command must be an absolute path", index)
	}

	env := make(map[string]string, len(params.Env))
	envNames := make(map[string]struct{}, len(params.Env))
	for envIndex, entry := range params.Env {
		envName := strings.TrimSpace(entry.Name)
		if envName == "" {
			return mcpcfg.ServerConfig{}, invalidParams(
				"mcpServers[%d].env[%d]: name is required", index, envIndex)
		}
		if strings.Contains(envName, "=") {
			return mcpcfg.ServerConfig{}, invalidParams(
				"mcpServers[%d].env[%d]: name must not contain '='", index, envIndex)
		}
		if _, duplicate := envNames[envName]; duplicate {
			return mcpcfg.ServerConfig{}, invalidParams(
				"mcpServers[%d].env[%d]: duplicate name %q", index, envIndex, envName)
		}
		envNames[envName] = struct{}{}
		env[envName] = entry.Value
	}

	return mcpcfg.ServerConfig{
		Name:    name,
		Type:    mcpcfg.TransportStdio,
		Command: command,
		Args:    append([]string(nil), params.Args...),
		Env:     env,
		Source:  mcpcfg.SourceACP,
	}, nil
}

func httpServerConfig(index int, name string, params mcpServerParams) (mcpcfg.ServerConfig, *rpcError) {
	if strings.TrimSpace(params.Command) != "" || len(params.Args) > 0 || len(params.Env) > 0 {
		return mcpcfg.ServerConfig{}, invalidParams(
			"mcpServers[%d]: an http server must not set command, args, or env", index)
	}
	endpoint := strings.TrimSpace(params.URL)
	if endpoint == "" {
		return mcpcfg.ServerConfig{}, invalidParams("mcpServers[%d]: url is required", index)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return mcpcfg.ServerConfig{}, invalidParams("mcpServers[%d]: url must be an absolute URL", index)
	}

	headers := make(map[string]string, len(params.Headers))
	headerNames := make(map[string]struct{}, len(params.Headers))
	for headerIndex, entry := range params.Headers {
		headerName := strings.TrimSpace(entry.Name)
		if headerName == "" {
			return mcpcfg.ServerConfig{}, invalidParams(
				"mcpServers[%d].headers[%d]: name is required", index, headerIndex)
		}
		key := strings.ToLower(headerName)
		if _, duplicate := headerNames[key]; duplicate {
			return mcpcfg.ServerConfig{}, invalidParams(
				"mcpServers[%d].headers[%d]: duplicate name %q", index, headerIndex, headerName)
		}
		headerNames[key] = struct{}{}
		headers[headerName] = entry.Value
	}

	return mcpcfg.ServerConfig{
		Name:    name,
		Type:    mcpcfg.TransportHTTP,
		URL:     endpoint,
		Headers: headers,
		Source:  mcpcfg.SourceACP,
	}, nil
}

// setupSessionMCP merges ACP, user SQLite, and workspace .mcp.json servers with
// precedence ACP > user > project, enforces the per-workspace trust gate for
// project .mcp.json entries, attaches OAuth 2.1 hooks for HTTP servers, and
// connects every approved server.
func (s *Server) setupSessionMCP(
	ctx context.Context,
	sessionID string,
	cwd string,
	acpServers []mcpcfg.ServerConfig,
) (*sessionMCP, []mcp.ServerStatus, []mcpNotice, error) {
	store := s.service.MCPStore()

	var userServers []mcpcfg.ServerConfig
	if store != nil {
		loaded, err := store.ListMCPServers(ctx)
		if err != nil {
			s.logger.Printf("session %s: load user MCP servers: %v", sessionID, err)
		} else {
			userServers = loaded
		}
	}

	projectServers, projectWarnings := mcpcfg.LoadProjectFile(cwd, nil)
	notices := make([]mcpNotice, 0, len(projectWarnings))
	for _, w := range projectWarnings {
		title := "Workspace .mcp.json warning"
		if w.ServerName != "" {
			title = mcpUnavailableTitle(w.ServerName)
		}
		notices = append(notices, mcpNotice{
			title:       title,
			description: w.Message,
		})
	}

	merged := mcpcfg.MergeServers(acpServers, userServers, projectServers)
	if len(merged) == 0 {
		return nil, nil, notices, nil
	}

	resolvedRoot, _ := mcpcfg.ResolveWorkspaceRoot(cwd)
	connectConfigs := make([]mcp.ServerConfig, 0, len(merged))
	for i := range merged {
		srv := merged[i]
		if srv.Source == mcpcfg.SourceProject {
			trusted, notice := s.ensureProjectMCPTrusted(ctx, sessionID, store, resolvedRoot, srv)
			if !trusted {
				if notice != nil {
					notices = append(notices, *notice)
				}
				continue
			}
		}
		mc, err := s.toMCPClientConfig(sessionID, cwd, store, srv)
		if err != nil {
			if srv.Source == mcpcfg.SourceACP {
				return nil, nil, notices, err
			}
			s.logger.Printf("session %s: skip MCP server %q: %v", sessionID, srv.Name, err)
			notices = append(notices, mcpNotice{
				title:       mcpUnavailableTitle(srv.Name),
				description: "Server configuration is invalid. Codjent continued without this server's tools.",
			})
			continue
		}
		connectConfigs = append(connectConfigs, mc)
	}

	if len(connectConfigs) == 0 {
		return nil, nil, notices, nil
	}
	mcpSession, statuses, err := connectSessionMCP(ctx, connectConfigs, s.mcpElicitationHandler(sessionID), s.mcpElicitationModes())
	if err != nil {
		return nil, nil, notices, err
	}
	return mcpSession, statuses, notices, nil
}

func (s *Server) ensureProjectMCPTrusted(
	ctx context.Context,
	sessionID string,
	store mcpcfg.Store,
	resolvedRoot string,
	srv mcpcfg.ServerConfig,
) (bool, *mcpNotice) {
	if resolvedRoot == "" || srv.ConfigHash == "" {
		return false, &mcpNotice{
			title:       mcpUnavailableTitle(srv.Name),
			description: "Project .mcp.json server could not be verified and was skipped.",
		}
	}
	if store != nil {
		trust, err := store.GetMCPTrust(ctx, resolvedRoot, srv.Name)
		if err == nil && trust != nil && trust.ConfigHash == srv.ConfigHash {
			return true, nil
		}
	}

	if !s.requestProjectMCPTrust(ctx, sessionID, srv) {
		return false, &mcpNotice{
			title:       mcpUnavailableTitle(srv.Name),
			description: "Project .mcp.json server is not trusted. Codjent continued without this server's tools.",
		}
	}
	if store != nil {
		if err := store.SetMCPTrust(ctx, mcpcfg.TrustRecord{
			WorkspaceRoot: resolvedRoot,
			ServerName:    srv.Name,
			ConfigHash:    srv.ConfigHash,
		}); err != nil {
			s.logger.Printf("session %s: persist project MCP trust for %q: %v", sessionID, srv.Name, err)
		}
	}
	return true, nil
}

func (s *Server) requestProjectMCPTrust(ctx context.Context, sessionID string, srv mcpcfg.ServerConfig) bool {
	pub := srv.Public(false)
	rawInput := map[string]any{
		"name":   pub.Name,
		"type":   string(pub.Type),
		"source": string(mcpcfg.SourceProject),
	}
	if pub.Type == mcpcfg.TransportStdio {
		rawInput["command"] = pub.Command
		if len(pub.Args) > 0 {
			rawInput["args"] = pub.Args
		}
		if len(pub.EnvKeys) > 0 {
			rawInput["env_keys"] = pub.EnvKeys
		}
	} else {
		rawInput["url"] = pub.URL
		if len(pub.HeaderKeys) > 0 {
			rawInput["header_keys"] = pub.HeaderKeys
		}
	}

	title := "Trust project MCP server " + pub.Name
	toolCall := map[string]any{
		"toolCallId": "mcp-trust-" + pub.Name,
		"title":      title,
		"kind":       "other",
		"status":     "pending",
		"rawInput":   rawInput,
	}
	result, rpcErr := s.request(ctx, "session/request_permission",
		requestPermissionParams(sessionID, toolCall, title))
	if rpcErr != nil {
		return false
	}
	var response permissionResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return false
	}
	if response.Outcome.Outcome != "selected" {
		return false
	}
	return response.Outcome.OptionID == permissionAllowOnce || response.Outcome.OptionID == permissionAllowAlways
}

func (s *Server) toMCPClientConfig(
	sessionID string,
	cwd string,
	store mcpcfg.Store,
	srv mcpcfg.ServerConfig,
) (mcp.ServerConfig, error) {
	switch srv.Type {
	case mcpcfg.TransportStdio:
		env := make([]string, 0, len(srv.Env))
		for k, v := range srv.Env {
			env = append(env, k+"="+v)
		}
		slices.Sort(env)
		return mcp.ServerConfig{
			Name:    srv.Name,
			Command: srv.Command,
			Args:    append([]string(nil), srv.Args...),
			Dir:     cwd,
			Env:     env,
		}, nil
	case mcpcfg.TransportHTTP:
		headers := make(map[string]string, len(srv.Headers))
		hasAuthHeader := false
		for k, v := range srv.Headers {
			headers[k] = v
			if strings.EqualFold(strings.TrimSpace(k), "Authorization") {
				hasAuthHeader = true
			}
		}
		mc := mcp.ServerConfig{
			Name:       srv.Name,
			URL:        srv.URL,
			Headers:    headers,
			HTTPClient: s.oauthHTTPClient,
		}
		if !hasAuthHeader || srv.OAuth != nil {
			var present func(context.Context, string) error
			if s.urlElicitation.Load() {
				serverName := srv.Name
				present = func(authCtx context.Context, authURL string) error {
					return s.elicitOAuthURL(authCtx, sessionID, serverName, authURL)
				}
			}
			hook, err := mcpcfg.BuildOAuthHook(store, srv, s.oauthTimeout, s.oauthHTTPClient, present)
			if err != nil {
				return mcp.ServerConfig{}, err
			}
			mc.Auth = hook
		}
		return mc, nil
	default:
		return mcp.ServerConfig{}, fmt.Errorf("unsupported mcp transport %q", srv.Type)
	}
}

func (s *Server) elicitOAuthURL(ctx context.Context, sessionID, serverName, authURL string) error {
	id := s.oauthElicitationSeq.Add(1)
	params := map[string]any{
		"sessionId":     sessionID,
		"mode":          elicitationModeURL,
		"message":       fmt.Sprintf("Sign in to MCP server %q to authorize access.", serverName),
		"url":           authURL,
		"elicitationId": fmt.Sprintf("mcp-oauth-%s-%d", serverName, id),
	}
	result, rpcErr := s.request(ctx, "elicitation/create", params)
	if rpcErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return mcp.ErrAuthRequired
	}
	response, err := decodeElicitationResponse(result)
	if err != nil {
		return mcp.ErrAuthRequired
	}
	if response.Action != elicitationAccept {
		return mcp.ErrAuthRequired
	}
	return nil
}

// mcpToolEntry caches one normalized MCP tool together with its origin and
// read-only annotation for fast lookups and deferred tool snapshots.
type mcpToolEntry struct {
	tool           tool.Tool
	normalizedName string
	identity       mcpIdentity
	description    string
	parameters     json.RawMessage
	readOnly       bool
}

// sessionMCP owns one session's MCP client, its tool snapshot, and the server
// instructions collected at connection time. Close is idempotent through the
// underlying client.
type sessionMCP struct {
	client   *mcp.Client
	toolsErr error

	mu           sync.RWMutex
	tools        []tool.Tool
	entries      []mcpToolEntry
	readOnly     map[string]bool
	origins      map[string]mcpIdentity
	byIdentity   map[mcpIdentity]mcpToolEntry
	instructions []string
}

// connectSessionMCP connects every configured server and builds the session's
// tool snapshot. A failed server is reported in statuses and never prevents the
// healthy servers from being usable.
func connectSessionMCP(ctx context.Context, configs []mcp.ServerConfig, elicitation mcp.ElicitationHandler, modes []mcp.ElicitationMode) (*sessionMCP, []mcp.ServerStatus, error) {
	if len(configs) == 0 {
		return nil, nil, nil
	}
	var sessionPtr atomic.Pointer[sessionMCP]

	options := make([]mcp.Option, 0, 3)
	if elicitation != nil && len(modes) > 0 {
		options = append(options, mcp.WithElicitationHandler(elicitation), mcp.WithElicitationModes(modes...))
	} else {
		options = append(options, mcp.WithElicitationModes())
	}
	options = append(options, mcp.WithCatalogChangeHandler(func(change mcp.CatalogChange) {
		if change.Kind != mcp.CatalogTools || change.Err != nil {
			return
		}
		if sm := sessionPtr.Load(); sm != nil {
			sm.refreshTools()
		}
	}))

	client := mcp.New(options...)
	statuses, err := client.Connect(ctx, configs)
	if err != nil {
		_ = client.Close()
		return nil, nil, err
	}

	session := &sessionMCP{
		client:     client,
		readOnly:   make(map[string]bool),
		origins:    make(map[string]mcpIdentity),
		byIdentity: make(map[mcpIdentity]mcpToolEntry),
	}
	if toolsErr := session.reloadTools(); toolsErr != nil {
		// Keep the client and its instructions available; a catalog collision
		// should not turn session creation into a failure.
		session.toolsErr = toolsErr
	}
	serverInstructions := client.Instructions()
	slices.SortFunc(serverInstructions, func(a, b mcp.ServerInstructions) int {
		if nameCmp := cmp.Compare(a.Name, b.Name); nameCmp != 0 {
			return nameCmp
		}
		return cmp.Compare(a.Instructions, b.Instructions)
	})
	for _, instructions := range serverInstructions {
		text := strings.TrimSpace(instructions.Instructions)
		if text == "" {
			continue
		}
		session.instructions = append(session.instructions,
			fmt.Sprintf("MCP server %q instructions:\n%s", instructions.Name, text))
	}
	sessionPtr.Store(session)
	return session, statuses, err
}

func (m *sessionMCP) reloadTools() error {
	if m == nil || m.client == nil {
		return nil
	}
	tools, err := m.client.Tools()
	if err != nil {
		return err
	}
	slices.SortFunc(tools, func(a, b tool.Tool) int {
		return cmp.Compare(a.Spec().Name, b.Spec().Name)
	})
	readOnly := make(map[string]bool, len(tools))
	origins := make(map[string]mcpIdentity, len(tools))
	entries := make([]mcpToolEntry, 0, len(tools))
	byIdentity := make(map[mcpIdentity]mcpToolEntry, len(tools))
	for _, candidate := range tools {
		spec := candidate.Spec()
		readOnly[spec.Name] = spec.Annotations.ReadOnly
		var id mcpIdentity
		if serverName, rawName, ok := m.client.ToolOrigin(spec.Name); ok {
			id = mcpIdentity{server: serverName, tool: rawName}
			origins[spec.Name] = id
		}
		var paramsJSON json.RawMessage
		if len(spec.InputSchema) > 0 {
			if rawSchema, err := json.Marshal(spec.InputSchema); err == nil {
				paramsJSON = rawSchema
			}
		}
		entry := mcpToolEntry{
			tool:           candidate,
			normalizedName: spec.Name,
			identity:       id,
			description:    strings.TrimSpace(spec.Description),
			parameters:     paramsJSON,
			readOnly:       spec.Annotations.ReadOnly,
		}
		entries = append(entries, entry)
		if id.server != "" && id.tool != "" {
			byIdentity[id] = entry
		}
	}
	slices.SortFunc(entries, func(a, b mcpToolEntry) int {
		if c := cmp.Compare(a.identity.server, b.identity.server); c != 0 {
			return c
		}
		if c := cmp.Compare(a.identity.tool, b.identity.tool); c != 0 {
			return c
		}
		return cmp.Compare(a.normalizedName, b.normalizedName)
	})

	m.mu.Lock()
	m.tools = tools
	m.entries = entries
	m.readOnly = readOnly
	m.origins = origins
	m.byIdentity = byIdentity
	m.toolsErr = nil
	m.mu.Unlock()
	return nil
}

func (m *sessionMCP) refreshTools() {
	_ = m.reloadTools()
}

// close stops every server session, notification stream, and stdio subprocess.
func (m *sessionMCP) close() error {
	if m == nil || m.client == nil {
		return nil
	}
	return m.client.Close()
}

func (m *sessionMCP) entryList() []mcpToolEntry {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]mcpToolEntry(nil), m.entries...)
}

func (m *sessionMCP) lookupByIdentity(serverName, rawTool string) (mcpToolEntry, bool) {
	if m == nil {
		return mcpToolEntry{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.byIdentity[mcpIdentity{server: serverName, tool: rawTool}]
	return entry, ok
}

func (m *sessionMCP) instructionList() []string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.instructions...)
}

func (m *sessionMCP) toolOrigin(name string) (serverName, rawName string, ok bool) {
	if m == nil {
		return "", "", false
	}
	m.mu.RLock()
	origin, found := m.origins[name]
	m.mu.RUnlock()
	if found {
		return origin.server, origin.tool, true
	}
	if m.client == nil {
		return "", "", false
	}
	return m.client.ToolOrigin(name)
}

func (m *sessionMCP) toolReadOnly(name string) bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.readOnly[name]
}

// mcpIdentity is the original server and raw tool name behind one normalized
// tool call.
type mcpIdentity struct {
	server string
	tool   string
}

func (sess *session) mcpIdentity(name string) (*mcpIdentity, bool) {
	if sess.mcp == nil {
		return nil, false
	}
	server, rawTool, ok := sess.mcp.toolOrigin(name)
	if !ok {
		return nil, false
	}
	return &mcpIdentity{server: server, tool: rawTool}, true
}

func (sess *session) mcpToolReadOnly(name string) bool {
	return sess.mcp != nil && sess.mcp.toolReadOnly(name)
}

func (sess *session) mcpInstructions() []string {
	if sess.mcp == nil {
		return nil
	}
	return sess.mcp.instructionList()
}

func (sess *session) closeMCP() error {
	if sess.mcp == nil {
		return nil
	}
	return sess.mcp.close()
}

// mcpToolMeta is the ACP identity metadata for one MCP call. The mcp object is
// the convention used by clients that identify a server and raw tool; the
// top-level copies keep the same values visible to simpler clients. T3 Code
// additionally reads rawInput.server and rawInput.tool.
func mcpToolMeta(identity *mcpIdentity) map[string]any {
	if identity == nil {
		return nil
	}
	return map[string]any{
		"is_mcp_tool_call": true,
		"server":           identity.server,
		"tool":             identity.tool,
		"mcp": map[string]any{
			"server": identity.server,
			"tool":   identity.tool,
		},
	}
}

// mcpToolRawInput wraps tool arguments with the original MCP identity. ACP
// clients use the identity to render the call as a native MCP tool instead of a
// generic tool.
func mcpToolRawInput(identity *mcpIdentity, arguments map[string]any) map[string]any {
	if identity == nil {
		return nil
	}
	input := map[string]any{
		"server": identity.server,
		"tool":   identity.tool,
	}
	if arguments != nil {
		input["arguments"] = arguments
	}
	return input
}
