package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/provider/catalog"
	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/mcp"
)

func TestTUIMCPManagementWriteOnlyAndOAuthLogin(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "codjent.db")
	store, err := sqlite.New(ctx, dbPath)
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cat, err := catalog.New(ctx, store)
	if err != nil {
		t.Fatalf("catalog.New: %v", err)
	}

	workspace := t.TempDir()
	projFile := `{"mcpServers":{"repo-mcp":{"type":"http","url":"https://repo.example.com/mcp","headers":{"Authorization":"Bearer repo-secret-xyz"}}}}`
	if err := os.WriteFile(filepath.Join(workspace, ".mcp.json"), []byte(projFile), 0o600); err != nil {
		t.Fatalf("write .mcp.json: %v", err)
	}

	loginCalls := 0
	model, err := NewModel(ctx, Options{
		Catalog:   cat,
		Presets:   presets.NewManager(filepath.Join(t.TempDir(), "preset-catalog.json")),
		MCPStore:  store,
		Workspace: workspace,
		MCPLogin: func(loginCtx context.Context, s mcpcfg.Store, cfg mcpcfg.ServerConfig, _ func(context.Context, string) error) error {
			loginCalls++
			return s.SaveMCPOAuthState(loginCtx, mcpcfg.OAuthKey(cfg.Name, cfg.URL), mcp.OAuthState{
				AccessToken:  "tui-access-secret-111",
				RefreshToken: "tui-refresh-secret-222",
				Expiry:       time.Now().Add(time.Hour),
			})
		},
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	if loginCalls != 0 {
		t.Fatalf("TUI startup must stay offline; loginCalls = %d", loginCalls)
	}

	// Open MCP list with 'M'.
	pressRunes(model, "M")
	if model.mode != viewMCPList {
		t.Fatalf("mode = %v, want viewMCPList", model.mode)
	}
	view := model.View()
	if !strings.Contains(view, "repo-mcp") || !strings.Contains(view, "project:untrusted") {
		t.Fatalf("expected untrusted project server in view:\n%s", view)
	}
	if strings.Contains(view, "repo-secret-xyz") {
		t.Fatalf("MCP list view leaked project secret:\n%s", view)
	}

	// Pressing 'l' on an untrusted project server MUST fail closed without calling MCPLogin (F1).
	untrustedCmd := pressKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	runCmd(model, untrustedCmd)
	if loginCalls != 0 {
		t.Fatalf("untrusted project server triggered login: loginCalls = %d, want 0", loginCalls)
	}
	if !strings.Contains(model.notice.text, "not trusted") {
		t.Fatalf("expected untrusted notice, got %q", model.notice.text)
	}

	// Toggle trust on project server with 't'.
	pressRunes(model, "t")
	if view = model.View(); !strings.Contains(view, "project:trusted") {
		t.Fatalf("expected project:trusted after toggle:\n%s", view)
	}

	// Add a new HTTP MCP server with a secret header via form.
	pressRunes(model, "a")
	if model.mode != viewMCPForm {
		t.Fatalf("mode = %v, want viewMCPForm", model.mode)
	}
	pressRunes(model, "docs")
	pressSpecial(model, tea.KeyTab) // transport (default http)
	pressSpecial(model, tea.KeyTab) // url
	pressRunes(model, "https://docs.example.com/mcp")
	pressSpecial(model, tea.KeyTab) // client id
	pressRunes(model, "cid-docs")
	pressSpecial(model, tea.KeyTab) // header secret
	pressRunes(model, "Authorization: Bearer tui-header-secret-333")
	pressSpecial(model, tea.KeyCtrlS)

	if model.mode != viewMCPList {
		t.Fatalf("expected save to return to viewMCPList, got %v (notice: %q)", model.mode, model.notice.text)
	}

	// Verify list view shows server and zero secrets.
	view = model.View()
	for _, secret := range []string{"tui-header-secret-333", "repo-secret-xyz"} {
		if strings.Contains(view, secret) {
			t.Fatalf("view leaked secret %q:\n%s", secret, view)
		}
	}
	if !strings.Contains(view, "docs") || !strings.Contains(view, "1 header(s)") {
		t.Fatalf("expected docs row with header count:\n%s", view)
	}

	// Edit form must NEVER display stored secret value.
	model.mcpCursor = 0
	pressRunes(model, "e")
	if model.mode != viewMCPForm {
		t.Fatalf("mode = %v, want viewMCPForm", model.mode)
	}
	editView := model.View()
	if strings.Contains(editView, "tui-header-secret-333") {
		t.Fatalf("edit view leaked stored header secret:\n%s", editView)
	}
	pressSpecial(model, tea.KeyEsc)

	// Trigger OAuth login with 'l' on docs server.
	model.mcpCursor = 0
	cmd := pressKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	runCmd(model, cmd)
	if loginCalls != 1 {
		t.Fatalf("loginCalls = %d, want 1", loginCalls)
	}
	view = model.View()
	if !strings.Contains(view, "oauth: signed in") {
		t.Fatalf("expected oauth: signed in badge:\n%s", view)
	}
	for _, secret := range []string{"tui-access-secret-111", "tui-refresh-secret-222", "tui-header-secret-333"} {
		if strings.Contains(view, secret) {
			t.Fatalf("view after oauth login leaked secret %q:\n%s", secret, view)
		}
	}

	// Disable then delete user server.
	pressRunes(model, "t")
	if !strings.Contains(model.View(), "disabled") {
		t.Fatalf("expected disabled badge:\n%s", model.View())
	}
	pressRunes(model, "d")
	pressRunes(model, "y")
	if _, err := store.GetMCPServer(ctx, "docs"); err == nil {
		t.Fatal("expected docs server to be deleted from SQLite")
	}
}
