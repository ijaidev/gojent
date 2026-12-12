package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/mcp"
)

// ListMCPServers implements mcpcfg.Store.
func (s *Store) ListMCPServers(ctx context.Context) ([]mcpcfg.ServerConfig, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, transport, command, args, env, url, headers, oauth, disabled, created_at, updated_at
		FROM mcp_servers ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list mcp servers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	servers := make([]mcpcfg.ServerConfig, 0)
	for rows.Next() {
		srv, err := scanMCPServer(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan mcp server: %w", err)
		}
		servers = append(servers, srv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list mcp servers: %w", err)
	}
	return servers, nil
}

// GetMCPServer implements mcpcfg.Store.
func (s *Store) GetMCPServer(ctx context.Context, name string) (*mcpcfg.ServerConfig, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT name, transport, command, args, env, url, headers, oauth, disabled, created_at, updated_at
		FROM mcp_servers WHERE name = ?`, strings.TrimSpace(name))
	srv, err := scanMCPServer(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mcpcfg.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get mcp server: %w", err)
	}
	return &srv, nil
}

// UpsertMCPServer implements mcpcfg.Store.
func (s *Store) UpsertMCPServer(ctx context.Context, cfg mcpcfg.ServerConfig) error {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return fmt.Errorf("%w: mcp server name is required", app.ErrInvalidInput)
	}
	if cfg.Type != mcpcfg.TransportStdio && cfg.Type != mcpcfg.TransportHTTP {
		return fmt.Errorf("%w: unsupported mcp transport %q", app.ErrInvalidInput, cfg.Type)
	}

	argsJSON, err := json.Marshal(nonNilSlice(cfg.Args))
	if err != nil {
		return fmt.Errorf("sqlite: encode mcp args: %w", err)
	}
	envJSON, err := json.Marshal(nonNilMap(cfg.Env))
	if err != nil {
		return fmt.Errorf("sqlite: encode mcp env: %w", err)
	}
	headersJSON, err := json.Marshal(nonNilMap(cfg.Headers))
	if err != nil {
		return fmt.Errorf("sqlite: encode mcp headers: %w", err)
	}
	var oauthJSON string
	if cfg.OAuth != nil {
		raw, err := json.Marshal(cfg.OAuth)
		if err != nil {
			return fmt.Errorf("sqlite: encode mcp oauth: %w", err)
		}
		oauthJSON = string(raw)
	}

	now := time.Now().UTC()
	createdAt := cfg.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	updatedAt := cfg.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = now
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO mcp_servers (name, transport, command, args, env, url, headers, oauth, disabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			transport = excluded.transport,
			command = excluded.command,
			args = excluded.args,
			env = excluded.env,
			url = excluded.url,
			headers = excluded.headers,
			oauth = excluded.oauth,
			disabled = excluded.disabled,
			updated_at = excluded.updated_at`,
		name, string(cfg.Type), strings.TrimSpace(cfg.Command),
		string(argsJSON), string(envJSON), strings.TrimSpace(cfg.URL),
		string(headersJSON), oauthJSON, boolInt(cfg.Disabled),
		formatTime(createdAt), formatTime(updatedAt),
	)
	if err != nil {
		return fmt.Errorf("sqlite: upsert mcp server: %w", err)
	}
	return nil
}

// SetMCPServerDisabled implements mcpcfg.Store.
func (s *Store) SetMCPServerDisabled(ctx context.Context, name string, disabled bool) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE mcp_servers SET disabled = ?, updated_at = ? WHERE name = ?`,
		boolInt(disabled), formatTime(time.Now().UTC()), strings.TrimSpace(name))
	if err != nil {
		return fmt.Errorf("sqlite: update mcp server disabled: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: update mcp server disabled: %w", err)
	}
	if affected == 0 {
		return mcpcfg.ErrNotFound
	}
	return nil
}

// DeleteMCPServer implements mcpcfg.Store.
func (s *Store) DeleteMCPServer(ctx context.Context, name string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE name = ?`, strings.TrimSpace(name))
	if err != nil {
		return fmt.Errorf("sqlite: delete mcp server: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: delete mcp server: %w", err)
	}
	if affected == 0 {
		return mcpcfg.ErrNotFound
	}
	return nil
}

// GetMCPTrust implements mcpcfg.Store.
func (s *Store) GetMCPTrust(ctx context.Context, workspaceRoot, serverName string) (*mcpcfg.TrustRecord, error) {
	var (
		record     mcpcfg.TrustRecord
		approvedAt string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT workspace_root, server_name, config_hash, approved_at
		FROM mcp_project_trust WHERE workspace_root = ? AND server_name = ?`,
		strings.TrimSpace(workspaceRoot), strings.TrimSpace(serverName),
	).Scan(&record.WorkspaceRoot, &record.ServerName, &record.ConfigHash, &approvedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mcpcfg.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get mcp trust: %w", err)
	}
	record.ApprovedAt = parseTime(approvedAt)
	return &record, nil
}

// ListMCPTrusts implements mcpcfg.Store.
func (s *Store) ListMCPTrusts(ctx context.Context, workspaceRoot string) ([]mcpcfg.TrustRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT workspace_root, server_name, config_hash, approved_at
		FROM mcp_project_trust WHERE workspace_root = ? ORDER BY server_name ASC`,
		strings.TrimSpace(workspaceRoot))
	if err != nil {
		return nil, fmt.Errorf("sqlite: list mcp trusts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	records := make([]mcpcfg.TrustRecord, 0)
	for rows.Next() {
		var (
			record     mcpcfg.TrustRecord
			approvedAt string
		)
		if err := rows.Scan(&record.WorkspaceRoot, &record.ServerName, &record.ConfigHash, &approvedAt); err != nil {
			return nil, fmt.Errorf("sqlite: scan mcp trust: %w", err)
		}
		record.ApprovedAt = parseTime(approvedAt)
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list mcp trusts: %w", err)
	}
	return records, nil
}

// SetMCPTrust implements mcpcfg.Store.
func (s *Store) SetMCPTrust(ctx context.Context, record mcpcfg.TrustRecord) error {
	root := strings.TrimSpace(record.WorkspaceRoot)
	name := strings.TrimSpace(record.ServerName)
	hash := strings.TrimSpace(record.ConfigHash)
	if root == "" || name == "" || hash == "" {
		return fmt.Errorf("%w: workspace_root, server_name, and config_hash are required", app.ErrInvalidInput)
	}
	approvedAt := record.ApprovedAt
	if approvedAt.IsZero() {
		approvedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO mcp_project_trust (workspace_root, server_name, config_hash, approved_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(workspace_root, server_name) DO UPDATE SET
			config_hash = excluded.config_hash,
			approved_at = excluded.approved_at`,
		root, name, hash, formatTime(approvedAt),
	)
	if err != nil {
		return fmt.Errorf("sqlite: set mcp trust: %w", err)
	}
	return nil
}

// DeleteMCPTrust implements mcpcfg.Store.
func (s *Store) DeleteMCPTrust(ctx context.Context, workspaceRoot, serverName string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM mcp_project_trust WHERE workspace_root = ? AND server_name = ?`,
		strings.TrimSpace(workspaceRoot), strings.TrimSpace(serverName))
	if err != nil {
		return fmt.Errorf("sqlite: delete mcp trust: %w", err)
	}
	return nil
}

// LoadMCPOAuthState implements mcpcfg.Store.
func (s *Store) LoadMCPOAuthState(ctx context.Context, oauthKey string) (*mcp.OAuthState, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `
		SELECT state FROM mcp_oauth_tokens WHERE oauth_key = ?`,
		strings.TrimSpace(oauthKey),
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: load mcp oauth state: %w", err)
	}
	var state mcp.OAuthState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, fmt.Errorf("sqlite: decode mcp oauth state")
	}
	return &state, nil
}

// SaveMCPOAuthState implements mcpcfg.Store.
func (s *Store) SaveMCPOAuthState(ctx context.Context, oauthKey string, state mcp.OAuthState) error {
	key := strings.TrimSpace(oauthKey)
	if key == "" {
		return fmt.Errorf("%w: oauth_key is required", app.ErrInvalidInput)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("sqlite: encode mcp oauth state")
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO mcp_oauth_tokens (oauth_key, state, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(oauth_key) DO UPDATE SET
			state = excluded.state,
			updated_at = excluded.updated_at`,
		key, string(raw), formatTime(time.Now().UTC()),
	)
	if err != nil {
		return fmt.Errorf("sqlite: save mcp oauth state: %w", err)
	}
	return nil
}

// DeleteMCPOAuthState implements mcpcfg.Store.
func (s *Store) DeleteMCPOAuthState(ctx context.Context, oauthKey string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mcp_oauth_tokens WHERE oauth_key = ?`, strings.TrimSpace(oauthKey))
	if err != nil {
		return fmt.Errorf("sqlite: delete mcp oauth state: %w", err)
	}
	return nil
}

// HasMCPOAuthState implements mcpcfg.Store.
func (s *Store) HasMCPOAuthState(ctx context.Context, oauthKey string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM mcp_oauth_tokens WHERE oauth_key = ?`, strings.TrimSpace(oauthKey)).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sqlite: check mcp oauth state: %w", err)
	}
	return true, nil
}

func scanMCPServer(s scanner) (mcpcfg.ServerConfig, error) {
	var (
		cfg         mcpcfg.ServerConfig
		transport   string
		argsJSON    string
		envJSON     string
		headersJSON string
		oauthJSON   string
		disabled    int
		createdAt   string
		updatedAt   string
	)
	if err := s.Scan(
		&cfg.Name, &transport, &cfg.Command, &argsJSON, &envJSON,
		&cfg.URL, &headersJSON, &oauthJSON, &disabled, &createdAt, &updatedAt,
	); err != nil {
		return mcpcfg.ServerConfig{}, err
	}
	cfg.Type = mcpcfg.TransportType(transport)
	cfg.Source = mcpcfg.SourceUser
	cfg.Disabled = disabled != 0

	if strings.TrimSpace(argsJSON) != "" {
		var args []string
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return mcpcfg.ServerConfig{}, err
		}
		if len(args) > 0 {
			cfg.Args = args
		}
	}
	if strings.TrimSpace(envJSON) != "" {
		var env map[string]string
		if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
			return mcpcfg.ServerConfig{}, err
		}
		if len(env) > 0 {
			cfg.Env = env
		}
	}
	if strings.TrimSpace(headersJSON) != "" {
		var headers map[string]string
		if err := json.Unmarshal([]byte(headersJSON), &headers); err != nil {
			return mcpcfg.ServerConfig{}, err
		}
		if len(headers) > 0 {
			cfg.Headers = headers
		}
	}
	if strings.TrimSpace(oauthJSON) != "" {
		var oauth mcpcfg.OAuthSettings
		if err := json.Unmarshal([]byte(oauthJSON), &oauth); err != nil {
			return mcpcfg.ServerConfig{}, err
		}
		cfg.OAuth = &oauth
	}

	cfg.CreatedAt = parseTime(createdAt)
	cfg.UpdatedAt = parseTime(updatedAt)
	return cfg, nil
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonNilMap(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	return in
}
