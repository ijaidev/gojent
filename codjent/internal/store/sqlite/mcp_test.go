package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/mcp"
)

func TestMCPStoreCRUDTrustOAuthAndIdempotentMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "codjent.db")
	now := time.Now().UTC().Truncate(time.Second)

	// Seed a genuinely older pre-MCP SQLite database (no mcp_servers,
	// mcp_project_trust, or mcp_oauth_tokens tables) with existing thread and
	// provider rows to verify forward migration + idempotency (S1).
	rawDB, err := sql.Open("sqlite", dataSourceName(dbPath, false))
	if err != nil {
		t.Fatalf("sql.Open legacy db: %v", err)
	}
	legacySchema := fmt.Sprintf(`
CREATE TABLE threads (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    access_mode TEXT NOT NULL DEFAULT 'ask',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE messages (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
    format_version INTEGER NOT NULL DEFAULT %d,
    message TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE TABLE providers (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    format TEXT NOT NULL,
    base_url TEXT NOT NULL DEFAULT '',
    default_model TEXT NOT NULL DEFAULT '',
    api_key TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE provider_models (
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    model_id TEXT NOT NULL,
    name TEXT NOT NULL,
    PRIMARY KEY (provider_id, model_id)
);
CREATE TABLE provider_headers (
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    name TEXT NOT NULL,
    value TEXT NOT NULL,
    dynamic INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (provider_id, name)
);
`, llm.FormatVersion)
	if _, err := rawDB.ExecContext(ctx, legacySchema); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}
	ts := formatTime(now)
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO threads (id, title, provider, model, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"th_existing", "Existing thread", "openai", "gpt-4.1", ts, ts,
	); err != nil {
		t.Fatalf("seed legacy thread: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO providers (id, name, format, default_model, api_key, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"openai", "OpenAI", string(provider.FormatOpenAICompletion), "gpt-4.1", "sk-secret", ts, ts,
	); err != nil {
		t.Fatalf("seed legacy provider: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO provider_models (provider_id, position, model_id, name) VALUES (?, 0, ?, ?)`,
		"openai", "gpt-4.1", "GPT-4.1",
	); err != nil {
		t.Fatalf("seed legacy provider model: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Open migrated database (1st open) and verify existing rows survived.
	store, err := New(ctx, dbPath)
	if err != nil {
		t.Fatalf("New (1): %v", err)
	}
	if th, err := store.GetThread(ctx, "th_existing"); err != nil || th.Title != "Existing thread" {
		t.Fatalf("legacy thread lost on first open: (%+v, %v)", th, err)
	}
	if prov, err := store.GetProviderConfig(ctx, "openai"); err != nil || prov.APIKey != "sk-secret" {
		t.Fatalf("legacy provider lost on first open: (%+v, %v)", prov, err)
	}

	// Upsert stdio and http MCP servers.
	if err := store.UpsertMCPServer(ctx, mcpcfg.ServerConfig{
		Name:    "docs",
		Type:    mcpcfg.TransportHTTP,
		URL:     "https://docs.example.com/mcp",
		Headers: map[string]string{"Authorization": "Bearer secret-header"},
		OAuth:   &mcpcfg.OAuthSettings{ClientID: "cid", ClientSecret: "csec", Scopes: []string{"read"}},
	}); err != nil {
		t.Fatalf("UpsertMCPServer http: %v", err)
	}
	if err := store.UpsertMCPServer(ctx, mcpcfg.ServerConfig{
		Name:    "local",
		Type:    mcpcfg.TransportStdio,
		Command: "npx",
		Args:    []string{"-y", "mcp-server"},
		Env:     map[string]string{"API_TOKEN": "secret-env"},
	}); err != nil {
		t.Fatalf("UpsertMCPServer stdio: %v", err)
	}

	// Trust record & OAuth state.
	if err := store.SetMCPTrust(ctx, mcpcfg.TrustRecord{
		WorkspaceRoot: "/repo/a",
		ServerName:    "proj-srv",
		ConfigHash:    "hash-v1",
	}); err != nil {
		t.Fatalf("SetMCPTrust: %v", err)
	}
	oauthKey := mcpcfg.OAuthKey("docs", "https://docs.example.com/mcp")
	if err := store.SaveMCPOAuthState(ctx, oauthKey, mcp.OAuthState{
		AccessToken:  "acc-tok-1",
		RefreshToken: "ref-tok-1",
		ClientID:     "cid",
		TokenURL:     "https://auth.example.com/token",
		Expiry:       now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveMCPOAuthState: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close (1): %v", err)
	}

	// Re-open the same database twice to verify idempotent migrations & data retention.
	store, err = New(ctx, dbPath)
	if err != nil {
		t.Fatalf("New (2): %v", err)
	}
	defer func() { _ = store.Close() }()

	if th, err := store.GetThread(ctx, "th_existing"); err != nil || th.Title != "Existing thread" {
		t.Fatalf("existing thread lost: (%+v, %v)", th, err)
	}
	if prov, err := store.GetProviderConfig(ctx, "openai"); err != nil || prov.APIKey != "sk-secret" {
		t.Fatalf("existing provider lost: (%+v, %v)", prov, err)
	}

	servers, err := store.ListMCPServers(ctx)
	if err != nil || len(servers) != 2 || servers[0].Name != "docs" || servers[1].Name != "local" {
		t.Fatalf("ListMCPServers = (%+v, %v)", servers, err)
	}
	if servers[0].Headers["Authorization"] != "Bearer secret-header" || servers[0].OAuth.ClientSecret != "csec" {
		t.Fatalf("http server secrets not persisted: %+v", servers[0])
	}

	if err := store.SetMCPServerDisabled(ctx, "local", true); err != nil {
		t.Fatalf("SetMCPServerDisabled: %v", err)
	}
	localSrv, err := store.GetMCPServer(ctx, "local")
	if err != nil || !localSrv.Disabled {
		t.Fatalf("GetMCPServer local = (%+v, %v)", localSrv, err)
	}

	trust, err := store.GetMCPTrust(ctx, "/repo/a", "proj-srv")
	if err != nil || trust.ConfigHash != "hash-v1" {
		t.Fatalf("GetMCPTrust = (%+v, %v)", trust, err)
	}
	if err := store.SetMCPTrust(ctx, mcpcfg.TrustRecord{
		WorkspaceRoot: "/repo/a",
		ServerName:    "proj-srv",
		ConfigHash:    "hash-v2",
	}); err != nil {
		t.Fatalf("SetMCPTrust update: %v", err)
	}
	trust, err = store.GetMCPTrust(ctx, "/repo/a", "proj-srv")
	if err != nil || trust.ConfigHash != "hash-v2" {
		t.Fatalf("GetMCPTrust updated = (%+v, %v)", trust, err)
	}

	has, err := store.HasMCPOAuthState(ctx, oauthKey)
	if err != nil || !has {
		t.Fatalf("HasMCPOAuthState = (%v, %v)", has, err)
	}
	state, err := store.LoadMCPOAuthState(ctx, oauthKey)
	if err != nil || state == nil || state.AccessToken != "acc-tok-1" || state.RefreshToken != "ref-tok-1" {
		t.Fatalf("LoadMCPOAuthState = (%+v, %v)", state, err)
	}

	if err := store.DeleteMCPOAuthState(ctx, oauthKey); err != nil {
		t.Fatalf("DeleteMCPOAuthState: %v", err)
	}
	if has, err := store.HasMCPOAuthState(ctx, oauthKey); err != nil || has {
		t.Fatalf("HasMCPOAuthState after delete = (%v, %v)", has, err)
	}
	if err := store.DeleteMCPServer(ctx, "local"); err != nil {
		t.Fatalf("DeleteMCPServer: %v", err)
	}
	if _, err := store.GetMCPServer(ctx, "local"); !errors.Is(err, mcpcfg.ErrNotFound) {
		t.Fatalf("GetMCPServer after delete err = %v, want ErrNotFound", err)
	}
}
