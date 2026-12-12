package mcpcfg

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// ProjectConfigFileName is the open-standard workspace MCP config filename.
	ProjectConfigFileName = ".mcp.json"
	maxProjectConfigBytes = 256 << 10 // 256 KiB
)

// ProjectWarning reports a malformed or skipped .mcp.json entry without
// exposing environment or header values.
type ProjectWarning struct {
	ServerName string
	Message    string
}

type rawProjectFile struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

type rawProjectServer struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	OAuth   *rawProjectOAuth  `json:"oauth"`
}

type rawProjectOAuth struct {
	ClientID              string          `json:"clientId"`
	ClientSecret          string          `json:"clientSecret"`
	ClientIDMetadataURL   string          `json:"clientIdMetadataUrl"`
	Scopes                json.RawMessage `json:"scopes"`
	AcceptUnadvertisedIss bool            `json:"acceptUnadvertisedIss"`
}

// LoadProjectFile reads and validates workspaceRoot/.mcp.json with symlink-safe
// containment, ${VAR} and ${VAR:-default} env interpolation, and canonical
// per-server trust hashing. Missing files return empty slices and no warnings.
// Malformed files or entries produce warnings without failing session setup.
func LoadProjectFile(workspaceRoot string, lookupEnv func(string) (string, bool)) ([]ServerConfig, []ProjectWarning) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	resolvedRoot, err := resolveRootDir(workspaceRoot)
	if err != nil {
		return nil, nil
	}
	candidate := filepath.Join(resolvedRoot, ProjectConfigFileName)
	resolvedFile, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []ProjectWarning{{Message: "workspace .mcp.json could not be resolved"}}
	}
	resolvedFile = filepath.Clean(resolvedFile)
	if !pathWithinRoot(resolvedRoot, resolvedFile) {
		return nil, []ProjectWarning{{Message: "workspace .mcp.json symlink escapes workspace root"}}
	}
	info, err := os.Stat(resolvedFile)
	if err != nil || !info.Mode().IsRegular() {
		return nil, []ProjectWarning{{Message: "workspace .mcp.json is not a regular file"}}
	}
	if info.Size() > maxProjectConfigBytes {
		return nil, []ProjectWarning{{Message: "workspace .mcp.json exceeds size limit"}}
	}
	data, err := readBounded(resolvedFile, maxProjectConfigBytes)
	if err != nil || !utf8.Valid(data) {
		return nil, []ProjectWarning{{Message: "workspace .mcp.json could not be read as valid UTF-8"}}
	}

	var parsed rawProjectFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, []ProjectWarning{{Message: "workspace .mcp.json contains invalid JSON"}}
	}
	if len(parsed.MCPServers) == 0 {
		return nil, nil
	}

	names := make([]string, 0, len(parsed.MCPServers))
	for name := range parsed.MCPServers {
		names = append(names, name)
	}
	slices.Sort(names)

	var (
		servers  []ServerConfig
		warnings []ProjectWarning
	)
	for _, rawName := range names {
		name := strings.TrimSpace(rawName)
		if name == "" {
			warnings = append(warnings, ProjectWarning{Message: "skipped .mcp.json server with empty name"})
			continue
		}
		var raw rawProjectServer
		if err := json.Unmarshal(parsed.MCPServers[rawName], &raw); err != nil {
			warnings = append(warnings, ProjectWarning{
				ServerName: name,
				Message:    fmt.Sprintf("skipped malformed .mcp.json server %q", name),
			})
			continue
		}
		cfg, err := parseProjectServer(resolvedRoot, name, raw, lookupEnv)
		if err != nil {
			warnings = append(warnings, ProjectWarning{
				ServerName: name,
				Message:    fmt.Sprintf("skipped .mcp.json server %q: %s", name, err.Error()),
			})
			continue
		}
		servers = append(servers, cfg)
	}
	slices.SortFunc(servers, func(a, b ServerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return servers, warnings
}

func parseProjectServer(resolvedRoot, name string, raw rawProjectServer, lookupEnv func(string) (string, bool)) (ServerConfig, error) {
	transport := strings.ToLower(strings.TrimSpace(raw.Type))
	switch transport {
	case "streamable-http":
		transport = string(TransportHTTP)
	case "":
		switch {
		case strings.TrimSpace(raw.URL) != "" && strings.TrimSpace(raw.Command) == "":
			transport = string(TransportHTTP)
		case strings.TrimSpace(raw.Command) != "" && strings.TrimSpace(raw.URL) == "":
			transport = string(TransportStdio)
		default:
			return ServerConfig{}, fmt.Errorf("type is required (stdio or http)")
		}
	case string(TransportStdio), string(TransportHTTP):
	default:
		return ServerConfig{}, fmt.Errorf("unsupported transport type %q", transport)
	}

	// Hash the canonical unexpanded raw definition (so secret env values never
	// enter the hash and any edit to .mcp.json invalidates trust).
	hashPayload := struct {
		Name    string            `json:"name"`
		Type    string            `json:"type"`
		Command string            `json:"command,omitempty"`
		Args    []string          `json:"args,omitempty"`
		Env     map[string]string `json:"env,omitempty"`
		URL     string            `json:"url,omitempty"`
		Headers map[string]string `json:"headers,omitempty"`
		OAuth   *rawProjectOAuth  `json:"oauth,omitempty"`
	}{
		Name:    name,
		Type:    transport,
		Command: strings.TrimSpace(raw.Command),
		Args:    raw.Args,
		Env:     raw.Env,
		URL:     strings.TrimSpace(raw.URL),
		Headers: raw.Headers,
		OAuth:   raw.OAuth,
	}
	hash := CanonicalHash(resolvedRoot, hashPayload)

	cfg := ServerConfig{
		Name:       name,
		Type:       TransportType(transport),
		Source:     SourceProject,
		ConfigHash: hash,
	}

	switch cfg.Type {
	case TransportStdio:
		if strings.TrimSpace(raw.URL) != "" || len(raw.Headers) > 0 || raw.OAuth != nil {
			return ServerConfig{}, fmt.Errorf("stdio server must not set url, headers, or oauth")
		}
		cmd, err := ExpandEnv(strings.TrimSpace(raw.Command), lookupEnv)
		if err != nil {
			return ServerConfig{}, fmt.Errorf("command: %w", err)
		}
		if cmd == "" {
			return ServerConfig{}, fmt.Errorf("command is required")
		}
		cfg.Command = cmd
		if len(raw.Args) > 0 {
			cfg.Args = make([]string, len(raw.Args))
			for i, arg := range raw.Args {
				expanded, err := ExpandEnv(arg, lookupEnv)
				if err != nil {
					return ServerConfig{}, fmt.Errorf("args[%d]: %w", i, err)
				}
				cfg.Args[i] = expanded
			}
		}
		if len(raw.Env) > 0 {
			cfg.Env = make(map[string]string, len(raw.Env))
			for k, v := range raw.Env {
				key := strings.TrimSpace(k)
				if key == "" || strings.Contains(key, "=") {
					return ServerConfig{}, fmt.Errorf("invalid env variable name %q", k)
				}
				expanded, err := ExpandEnv(v, lookupEnv)
				if err != nil {
					return ServerConfig{}, fmt.Errorf("env %q: %w", key, err)
				}
				cfg.Env[key] = expanded
			}
		}
	case TransportHTTP:
		if strings.TrimSpace(raw.Command) != "" || len(raw.Args) > 0 || len(raw.Env) > 0 {
			return ServerConfig{}, fmt.Errorf("http server must not set command, args, or env")
		}
		endpoint, err := ExpandEnv(strings.TrimSpace(raw.URL), lookupEnv)
		if err != nil {
			return ServerConfig{}, fmt.Errorf("url: %w", err)
		}
		parsedURL, err := url.Parse(endpoint)
		if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
			return ServerConfig{}, fmt.Errorf("url must be an absolute URL")
		}
		cfg.URL = endpoint
		if len(raw.Headers) > 0 {
			cfg.Headers = make(map[string]string, len(raw.Headers))
			for k, v := range raw.Headers {
				key := strings.TrimSpace(k)
				if key == "" {
					return ServerConfig{}, fmt.Errorf("header name is required")
				}
				expanded, err := ExpandEnv(v, lookupEnv)
				if err != nil {
					return ServerConfig{}, fmt.Errorf("header %q: %w", key, err)
				}
				cfg.Headers[key] = expanded
			}
		}
		if raw.OAuth != nil {
			oauthCfg, err := parseProjectOAuth(raw.OAuth, lookupEnv)
			if err != nil {
				return ServerConfig{}, fmt.Errorf("oauth: %w", err)
			}
			cfg.OAuth = oauthCfg
		}
	}

	return cfg, nil
}

func parseProjectOAuth(raw *rawProjectOAuth, lookupEnv func(string) (string, bool)) (*OAuthSettings, error) {
	clientID, err := ExpandEnv(strings.TrimSpace(raw.ClientID), lookupEnv)
	if err != nil {
		return nil, fmt.Errorf("clientId: %w", err)
	}
	clientSecret, err := ExpandEnv(strings.TrimSpace(raw.ClientSecret), lookupEnv)
	if err != nil {
		return nil, fmt.Errorf("clientSecret: %w", err)
	}
	cimdURL, err := ExpandEnv(strings.TrimSpace(raw.ClientIDMetadataURL), lookupEnv)
	if err != nil {
		return nil, fmt.Errorf("clientIdMetadataUrl: %w", err)
	}
	var scopes []string
	if len(raw.Scopes) > 0 && string(raw.Scopes) != "null" {
		var list []string
		if err := json.Unmarshal(raw.Scopes, &list); err == nil {
			for _, item := range list {
				expanded, err := ExpandEnv(strings.TrimSpace(item), lookupEnv)
				if err != nil {
					return nil, fmt.Errorf("scopes: %w", err)
				}
				if expanded != "" {
					scopes = append(scopes, expanded)
				}
			}
		} else {
			var str string
			if err := json.Unmarshal(raw.Scopes, &str); err != nil {
				return nil, fmt.Errorf("scopes must be a string or array of strings")
			}
			expanded, err := ExpandEnv(str, lookupEnv)
			if err != nil {
				return nil, fmt.Errorf("scopes: %w", err)
			}
			scopes = strings.Fields(expanded)
		}
	}
	return &OAuthSettings{
		ClientID:              clientID,
		ClientSecret:          clientSecret,
		ClientIDMetadataURL:   cimdURL,
		Scopes:                scopes,
		AcceptUnadvertisedIss: raw.AcceptUnadvertisedIss,
	}, nil
}

// ExpandEnv expands ${VAR} and ${VAR:-default} references using lookup. Missing
// variables without a default fail with an error naming only the variable.
func ExpandEnv(input string, lookup func(string) (string, bool)) (string, error) {
	if !strings.Contains(input, "${") {
		return input, nil
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	var out strings.Builder
	for i := 0; i < len(input); {
		idx := strings.Index(input[i:], "${")
		if idx < 0 {
			out.WriteString(input[i:])
			break
		}
		out.WriteString(input[i : i+idx])
		start := i + idx + 2
		end := strings.IndexByte(input[start:], '}')
		if end < 0 {
			return "", fmt.Errorf("unterminated env expansion")
		}
		expr := input[start : start+end]
		i = start + end + 1

		varName, fallback, hasFallback := strings.Cut(expr, ":-")
		varName = strings.TrimSpace(varName)
		if varName == "" {
			return "", fmt.Errorf("empty env variable name")
		}
		if val, ok := lookup(varName); ok && (val != "" || !hasFallback) {
			out.WriteString(val)
			continue
		}
		if hasFallback {
			out.WriteString(fallback)
			continue
		}
		return "", fmt.Errorf("environment variable %q is not set", varName)
	}
	return out.String(), nil
}

// ResolveWorkspaceRoot returns the canonical symlink-resolved directory path
// used as the key for per-workspace project trust records.
func ResolveWorkspaceRoot(dir string) (string, error) {
	return resolveRootDir(dir)
}

func resolveRootDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", fmt.Errorf("workspace root is empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("workspace root is not a directory")
	}
	return filepath.Clean(resolved), nil
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func readBounded(filePath string, limit int64) ([]byte, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds size limit")
	}
	return data, nil
}
