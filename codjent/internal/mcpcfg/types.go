// Package mcpcfg defines Codjent's MCP server configuration, project .mcp.json
// parsing, trust hashing, SQLite store contract, and loopback OAuth 2.1 helper.
package mcpcfg

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ijaidev/gojent/mcp"
)

// DefaultDeferThreshold is the default number of active MCP tools above which
// Codjent switches from eager MCP tool registration to deferred tool search.
const DefaultDeferThreshold = 16

// TransportType identifies an MCP server transport.
type TransportType string

// Supported MCP transport types.
const (
	TransportStdio TransportType = "stdio"
	TransportHTTP  TransportType = "http"
)

// ServerSource identifies where an MCP server configuration originated.
type ServerSource string

// Server configuration origins ordered by merge precedence.
const (
	SourceACP     ServerSource = "acp"
	SourceUser    ServerSource = "user"
	SourceProject ServerSource = "project"
)

// ErrNotFound reports a missing MCP server or trust record.
var ErrNotFound = errors.New("mcpcfg: not found")

// OAuthSettings holds optional OAuth 2.1 hints for an HTTP MCP server.
type OAuthSettings struct {
	ClientID              string   `json:"client_id,omitempty"`
	ClientSecret          string   `json:"client_secret,omitempty"`
	ClientIDMetadataURL   string   `json:"client_id_metadata_url,omitempty"`
	Scopes                []string `json:"scopes,omitempty"`
	AcceptUnadvertisedIss bool     `json:"accept_unadvertised_iss,omitempty"`
}

// ServerConfig is one persisted or discovered MCP server configuration.
// Env values, Header values, and OAuth.ClientSecret are write-only secrets and
// must never be emitted in public JSON, logs, errors, or TUI views.
type ServerConfig struct {
	Name       string            `json:"name"`
	Type       TransportType     `json:"type"`
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	OAuth      *OAuthSettings    `json:"oauth,omitempty"`
	Disabled   bool              `json:"disabled,omitempty"`
	Source     ServerSource      `json:"source,omitempty"`
	ConfigHash string            `json:"-"`
	CreatedAt  time.Time         `json:"created_at,omitempty"`
	UpdatedAt  time.Time         `json:"updated_at,omitempty"`
}

// PublicServer is the secret-free projection of a ServerConfig safe for CLI
// JSON output, logs, and TUI rendering.
type PublicServer struct {
	Name               string        `json:"name"`
	Type               TransportType `json:"type"`
	Command            string        `json:"command,omitempty"`
	Args               []string      `json:"args,omitempty"`
	EnvKeys            []string      `json:"env_keys,omitempty"`
	URL                string        `json:"url,omitempty"`
	HeaderKeys         []string      `json:"header_keys,omitempty"`
	OAuthClientID      string        `json:"oauth_client_id,omitempty"`
	OAuthClientSecret  bool          `json:"oauth_client_secret_set,omitempty"`
	OAuthScopes        []string      `json:"oauth_scopes,omitempty"`
	OAuthAuthenticated bool          `json:"oauth_authenticated,omitempty"`
	Disabled           bool          `json:"disabled"`
	Source             ServerSource  `json:"source,omitempty"`
	CreatedAt          time.Time     `json:"created_at,omitempty"`
	UpdatedAt          time.Time     `json:"updated_at,omitempty"`
}

// Public returns a secret-free projection of cfg.
func (cfg ServerConfig) Public(authenticated bool) PublicServer {
	pub := PublicServer{
		Name:               cfg.Name,
		Type:               cfg.Type,
		Command:            cfg.Command,
		Args:               slices.Clone(cfg.Args),
		EnvKeys:            sortedMapKeys(cfg.Env),
		URL:                RedactURL(cfg.URL),
		HeaderKeys:         sortedMapKeys(cfg.Headers),
		OAuthAuthenticated: authenticated,
		Disabled:           cfg.Disabled,
		Source:             cfg.Source,
		CreatedAt:          cfg.CreatedAt,
		UpdatedAt:          cfg.UpdatedAt,
	}
	if cfg.OAuth != nil {
		pub.OAuthClientID = cfg.OAuth.ClientID
		pub.OAuthClientSecret = cfg.OAuth.ClientSecret != ""
		pub.OAuthScopes = slices.Clone(cfg.OAuth.Scopes)
	}
	return pub
}

// TrustRecord records operator approval for one workspace's project .mcp.json
// server definition hash.
type TrustRecord struct {
	WorkspaceRoot string    `json:"workspace_root"`
	ServerName    string    `json:"server_name"`
	ConfigHash    string    `json:"config_hash"`
	ApprovedAt    time.Time `json:"approved_at"`
}

// Store persists user-level MCP server configurations, project .mcp.json trust
// approvals, and write-only OAuth 2.1 state.
type Store interface {
	ListMCPServers(ctx context.Context) ([]ServerConfig, error)
	GetMCPServer(ctx context.Context, name string) (*ServerConfig, error)
	UpsertMCPServer(ctx context.Context, cfg ServerConfig) error
	SetMCPServerDisabled(ctx context.Context, name string, disabled bool) error
	DeleteMCPServer(ctx context.Context, name string) error

	GetMCPTrust(ctx context.Context, workspaceRoot, serverName string) (*TrustRecord, error)
	ListMCPTrusts(ctx context.Context, workspaceRoot string) ([]TrustRecord, error)
	SetMCPTrust(ctx context.Context, record TrustRecord) error
	DeleteMCPTrust(ctx context.Context, workspaceRoot, serverName string) error

	LoadMCPOAuthState(ctx context.Context, oauthKey string) (*mcp.OAuthState, error)
	SaveMCPOAuthState(ctx context.Context, oauthKey string, state mcp.OAuthState) error
	DeleteMCPOAuthState(ctx context.Context, oauthKey string) error
	HasMCPOAuthState(ctx context.Context, oauthKey string) (bool, error)
}

// RedactURL strips userinfo, query parameters, and fragments from a URL so
// credential-bearing URLs never leak into logs, notices, or public JSON.
func RedactURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<redacted>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

// OAuthKey returns the canonical storage key for one HTTP MCP server's OAuth
// credentials, stripping any query/userinfo secrets from endpointURL.
func OAuthKey(serverName, endpointURL string) string {
	return strings.TrimSpace(serverName) + "|" + RedactURL(endpointURL)
}

// CanonicalHash computes a deterministic SHA-256 hex fingerprint for one
// project .mcp.json server definition bound to workspaceRoot. Any change to the
// server definition invalidates the hash.
func CanonicalHash(workspaceRoot string, rawDef any) string {
	payload, err := json.Marshal(struct {
		WorkspaceRoot string `json:"workspace_root"`
		Definition    any    `json:"definition"`
	}{
		WorkspaceRoot: strings.TrimSpace(workspaceRoot),
		Definition:    rawDef,
	})
	if err != nil {
		sum := sha256.Sum256([]byte(workspaceRoot))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// MergeServers combines ACP-supplied, user SQLite, and project .mcp.json server
// definitions using strict precedence ACP > user > project by server name.
// Disabled user servers are excluded. The returned slice is sorted by Name.
func MergeServers(acpServers, userServers, projectServers []ServerConfig) []ServerConfig {
	byName := make(map[string]ServerConfig)
	add := func(list []ServerConfig, source ServerSource, skipDisabled bool) {
		for i := range list {
			cfg := list[i]
			name := strings.TrimSpace(cfg.Name)
			if name == "" {
				continue
			}
			if skipDisabled && cfg.Disabled {
				continue
			}
			if _, exists := byName[name]; exists {
				continue
			}
			cfg.Name = name
			if cfg.Source == "" {
				cfg.Source = source
			}
			byName[name] = cfg
		}
	}
	add(acpServers, SourceACP, false)
	add(userServers, SourceUser, true)
	add(projectServers, SourceProject, true)

	merged := make([]ServerConfig, 0, len(byName))
	for name := range byName {
		merged = append(merged, byName[name])
	}
	slices.SortFunc(merged, func(a, b ServerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return merged
}

func sortedMapKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
