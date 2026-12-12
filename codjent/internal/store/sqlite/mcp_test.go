package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/mcp"
)

func TestMCPStoreCRUDTrustOAuthAndIdempotentMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "codjent.db")

	store, err := New(ctx, dbPath)
	if err != nil {
		t.Fatalf("New (1): %v", err)
	}

	// Seed existing thread and provider rows to confirm migrations preserve them.
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.CreateThread(ctx, &app.Thread{
		ID:                "th_existing",
		Title:             "Existing thread",
		Provider:          "openai",
		Model:             "gpt-4.1",
		CollaborationMode: app.CollaborationDefault,
		CreatedAt:         now,
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := store.CreateProviderConfig(ctx, &provider.Config{
		ID:           "openai",
		Name:         "OpenAI",
		Format:       provider.FormatOpenAICompletion,
		DefaultModel: "gpt-4.1",
		APIKey:       "sk-secret",
		Models:       []provider.ModelInfo{{ID: "gpt-4.1", Name: "GPT-4.1"}},
		CreatedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		t.Fatalf("CreateProviderConfig: %v", err)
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
