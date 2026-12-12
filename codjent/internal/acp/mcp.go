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

// parseMCPServers validates ACP mcpServers and converts them to the MCP
// client's configuration. Error messages name the entry and field but never
// include environment or header values.
func parseMCPServers(raw []json.RawMessage) ([]mcp.ServerConfig, *rpcError) {
	if len(raw) == 0 {
		return nil, nil
	}
	configs := make([]mcp.ServerConfig, 0, len(raw))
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

func stdioServerConfig(index int, name string, params mcpServerParams) (mcp.ServerConfig, *rpcError) {
	if strings.TrimSpace(params.URL) != "" || len(params.Headers) > 0 {
		return mcp.ServerConfig{}, invalidParams(
			"mcpServers[%d]: a stdio server must not set url or headers", index)
	}
	command := strings.TrimSpace(params.Command)
	if command == "" {
		return mcp.ServerConfig{}, invalidParams("mcpServers[%d]: command is required", index)
	}
	if !filepath.IsAbs(command) {
		return mcp.ServerConfig{}, invalidParams("mcpServers[%d]: command must be an absolute path", index)
	}

	env := make([]string, 0, len(params.Env))
	envNames := make(map[string]struct{}, len(params.Env))
	for envIndex, entry := range params.Env {
		envName := strings.TrimSpace(entry.Name)
		if envName == "" {
			return mcp.ServerConfig{}, invalidParams(
				"mcpServers[%d].env[%d]: name is required", index, envIndex)
		}
		if strings.Contains(envName, "=") {
			return mcp.ServerConfig{}, invalidParams(
				"mcpServers[%d].env[%d]: name must not contain '='", index, envIndex)
		}
		if _, duplicate := envNames[envName]; duplicate {
			return mcp.ServerConfig{}, invalidParams(
				"mcpServers[%d].env[%d]: duplicate name %q", index, envIndex, envName)
		}
		envNames[envName] = struct{}{}
		env = append(env, envName+"="+entry.Value)
	}

	return mcp.ServerConfig{
		Name:    name,
		Command: command,
		Args:    append([]string(nil), params.Args...),
		Env:     env,
	}, nil
}

func httpServerConfig(index int, name string, params mcpServerParams) (mcp.ServerConfig, *rpcError) {
	if strings.TrimSpace(params.Command) != "" || len(params.Args) > 0 || len(params.Env) > 0 {
		return mcp.ServerConfig{}, invalidParams(
			"mcpServers[%d]: an http server must not set command, args, or env", index)
	}
	endpoint := strings.TrimSpace(params.URL)
	if endpoint == "" {
		return mcp.ServerConfig{}, invalidParams("mcpServers[%d]: url is required", index)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return mcp.ServerConfig{}, invalidParams("mcpServers[%d]: url must be an absolute URL", index)
	}

	headers := make(map[string]string, len(params.Headers))
	headerNames := make(map[string]struct{}, len(params.Headers))
	for headerIndex, entry := range params.Headers {
		headerName := strings.TrimSpace(entry.Name)
		if headerName == "" {
			return mcp.ServerConfig{}, invalidParams(
				"mcpServers[%d].headers[%d]: name is required", index, headerIndex)
		}
		key := strings.ToLower(headerName)
		if _, duplicate := headerNames[key]; duplicate {
			return mcp.ServerConfig{}, invalidParams(
				"mcpServers[%d].headers[%d]: duplicate name %q", index, headerIndex, headerName)
		}
		headerNames[key] = struct{}{}
		headers[headerName] = entry.Value
	}

	return mcp.ServerConfig{Name: name, URL: endpoint, Headers: headers}, nil
}

// sessionMCP owns one session's MCP client, its tool snapshot, and the server
// instructions collected at connection time. Close is idempotent through the
// underlying client.
type sessionMCP struct {
	client   *mcp.Client
	toolsErr error

	mu           sync.RWMutex
	tools        []tool.Tool
	readOnly     map[string]bool
	origins      map[string]mcpIdentity
	instructions []string
}

// connectSessionMCP connects every configured server and builds the session's
// tool snapshot. A failed server is reported in statuses and never prevents the
// healthy servers from being usable.
func connectSessionMCP(ctx context.Context, configs []mcp.ServerConfig, elicitation mcp.ElicitationHandler, modes []mcp.ElicitationMode) (*sessionMCP, []mcp.ServerStatus, error) {
	if len(configs) == 0 {
		return nil, nil, nil
	}
	options := make([]mcp.Option, 0, 2)
	if elicitation != nil && len(modes) > 0 {
		options = append(options, mcp.WithElicitationHandler(elicitation), mcp.WithElicitationModes(modes...))
	} else {
		options = append(options, mcp.WithElicitationModes())
	}
	client := mcp.New(options...)
	statuses, err := client.Connect(ctx, configs)
	if err != nil {
		_ = client.Close()
		return nil, nil, err
	}

	session := &sessionMCP{
		client:   client,
		readOnly: make(map[string]bool),
		origins:  make(map[string]mcpIdentity),
	}
	if tools, toolsErr := client.Tools(); toolsErr != nil {
		// Keep the client and its instructions available; a catalog collision
		// should not turn session creation into a failure.
		session.toolsErr = toolsErr
	} else {
		slices.SortFunc(tools, func(a, b tool.Tool) int {
			return cmp.Compare(a.Spec().Name, b.Spec().Name)
		})
		session.tools = tools
		for _, candidate := range tools {
			spec := candidate.Spec()
			session.readOnly[spec.Name] = spec.Annotations.ReadOnly
			if serverName, rawName, ok := client.ToolOrigin(spec.Name); ok {
				session.origins[spec.Name] = mcpIdentity{server: serverName, tool: rawName}
			}
		}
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
	return session, statuses, err
}

// close stops every server session, notification stream, and stdio subprocess.
func (m *sessionMCP) close() error {
	if m == nil || m.client == nil {
		return nil
	}
	return m.client.Close()
}

func (m *sessionMCP) toolList() []tool.Tool {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]tool.Tool(nil), m.tools...)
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

func (sess *session) mcpTools() []tool.Tool {
	if sess.mcp == nil {
		return nil
	}
	return sess.mcp.toolList()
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
