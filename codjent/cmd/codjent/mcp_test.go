package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/mcp"
)

func TestMCPCLILifecycleAndZeroSecretLeakage(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	workspace := t.TempDir()

	// Write a workspace .mcp.json to test trust & revoke too.
	projJSON := `{"mcpServers":{"proj":{"type":"stdio","command":"echo","args":["ok"],"env":{"PROJ_SECRET":"proj-secret-999"}}}}`
	if err := os.WriteFile(filepath.Join(workspace, ".mcp.json"), []byte(projJSON), 0o600); err != nil {
		t.Fatalf("write .mcp.json: %v", err)
	}

	secrets := []string{
		"env-secret-alpha",
		"header-secret-beta",
		"client-secret-gamma",
		"access-tok-delta",
		"refresh-tok-epsilon",
		"proj-secret-999",
	}
	assertNoSecrets := func(label, text string) {
		t.Helper()
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Fatalf("%s leaked secret %q in output:\n%s", label, secret, text)
			}
		}
	}

	run := func(args []string, opts mcpCLIOptions) (string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		if err := runMCPCommand(ctx, args, &out, &errBuf, opts); err != nil {
			t.Fatalf("runMCPCommand(%v): %v\nstderr: %s", args, err, errBuf.String())
		}
		assertNoSecrets("stdout "+strings.Join(args, " "), out.String())
		assertNoSecrets("stderr "+strings.Join(args, " "), errBuf.String())
		return out.String(), errBuf.String()
	}

	// 1. Add stdio server with write-only env secret.
	out, _ := run([]string{
		"add", "--data-dir", dataDir,
		"--name", "local-cli",
		"--type", "stdio",
		"--command", "/usr/bin/env",
		"--arg", "foo",
		"--env", "API_TOKEN=env-secret-alpha",
		"--json",
	}, mcpCLIOptions{})
	if !strings.Contains(out, `"env_keys"`) || !strings.Contains(out, `"API_TOKEN"`) {
		t.Fatalf("add stdio JSON missing env_keys: %s", out)
	}

	// 2. Add HTTP server with write-only header and OAuth client secret.
	out, _ = run([]string{
		"add", "--data-dir", dataDir,
		"--name", "remote-api",
		"--type", "http",
		"--url", "https://api.example.com/mcp",
		"--header", "Authorization: Bearer header-secret-beta",
		"--oauth-client-id", "cid-1",
		"--oauth-client-secret", "client-secret-gamma",
		"--oauth-scope", "read",
		"--json",
	}, mcpCLIOptions{})
	if !strings.Contains(out, `"oauth_client_secret_set": true`) {
		t.Fatalf("add http JSON missing oauth_client_secret_set: %s", out)
	}

	// 3. Edit HTTP server without re-specifying secret header/client secret; verify preserved in DB.
	run([]string{
		"edit", "--data-dir", dataDir,
		"--name", "remote-api",
		"--oauth-scope", "read",
		"--oauth-scope", "write",
		"--json",
	}, mcpCLIOptions{})

	// 4. Disable & re-enable.
	run([]string{"disable", "--data-dir", dataDir, "local-cli"}, mcpCLIOptions{})
	run([]string{"enable", "--data-dir", dataDir, "local-cli"}, mcpCLIOptions{})

	// 5. Trust workspace .mcp.json.
	run([]string{"trust", "--data-dir", dataDir, "--workspace", workspace, "proj"}, mcpCLIOptions{})

	// 6. Login via injectable loginFunc that writes OAuth tokens to SQLite.
	loginCalled := false
	run([]string{"login", "--data-dir", dataDir, "--no-browser", "remote-api"}, mcpCLIOptions{
		loginFunc: func(loginCtx context.Context, store mcpcfg.Store, cfg mcpcfg.ServerConfig, present func(context.Context, string) error) error {
			loginCalled = true
			if err := present(loginCtx, "https://auth.example.com/authorize?state=ok"); err != nil {
				return err
			}
			return store.SaveMCPOAuthState(loginCtx, mcpcfg.OAuthKey(cfg.Name, cfg.URL), mcp.OAuthState{
				AccessToken:  "access-tok-delta",
				RefreshToken: "refresh-tok-epsilon",
				ClientID:     "cid-1",
				Expiry:       time.Now().Add(time.Hour),
			})
		},
	})
	if !loginCalled {
		t.Fatal("expected loginFunc to be called")
	}

	// 7. List JSON includes servers + project trust + oauth_authenticated=true and zero secrets.
	listOut, _ := run([]string{"list", "--data-dir", dataDir, "--workspace", workspace, "--json"}, mcpCLIOptions{})
	var listed struct {
		Servers        []mcpcfg.PublicServer `json:"servers"`
		ProjectServers []struct {
			Server  mcpcfg.PublicServer `json:"server"`
			Trusted bool                `json:"trusted"`
		} `json:"project_servers"`
	}
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("unmarshal list JSON: %v\n%s", err, listOut)
	}
	if len(listed.Servers) != 2 {
		t.Fatalf("listed servers = %d, want 2", len(listed.Servers))
	}
	if len(listed.ProjectServers) != 1 || !listed.ProjectServers[0].Trusted {
		t.Fatalf("listed project servers = %+v, want 1 trusted", listed.ProjectServers)
	}
	var foundRemote bool
	for _, s := range listed.Servers {
		if s.Name == "remote-api" {
			foundRemote = true
			if !s.OAuthAuthenticated || !s.OAuthClientSecret {
				t.Fatalf("remote-api public flags = %+v", s)
			}
		}
	}
	if !foundRemote {
		t.Fatal("remote-api missing from list")
	}

	// Verify secrets were actually persisted intact in SQLite.
	store, err := sqlite.New(ctx, filepath.Join(dataDir, "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	srv, err := store.GetMCPServer(ctx, "remote-api")
	if err != nil {
		t.Fatalf("GetMCPServer: %v", err)
	}
	if srv.Headers["Authorization"] != "Bearer header-secret-beta" || srv.OAuth.ClientSecret != "client-secret-gamma" {
		t.Fatalf("secrets not preserved after edit: %+v", srv)
	}
	_ = store.Close()

	// 8. Revoke trust, logout, delete.
	run([]string{"trust", "--data-dir", dataDir, "--workspace", workspace, "--revoke", "proj"}, mcpCLIOptions{})
	run([]string{"logout", "--data-dir", dataDir, "remote-api"}, mcpCLIOptions{})
	run([]string{"delete", "--data-dir", dataDir, "local-cli"}, mcpCLIOptions{})
	run([]string{"delete", "--data-dir", dataDir, "remote-api"}, mcpCLIOptions{})
}
