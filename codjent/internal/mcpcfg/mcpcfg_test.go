package mcpcfg

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExpandEnv(t *testing.T) {
	env := map[string]string{
		"TOKEN": "super-secret-value",
		"EMPTY": "",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}

	got, err := ExpandEnv("Bearer ${TOKEN}", lookup)
	if err != nil || got != "Bearer super-secret-value" {
		t.Fatalf("ExpandEnv set var = (%q, %v)", got, err)
	}
	got, err = ExpandEnv("${MISSING:-fallback-val}", lookup)
	if err != nil || got != "fallback-val" {
		t.Fatalf("ExpandEnv missing fallback = (%q, %v)", got, err)
	}
	got, err = ExpandEnv("${EMPTY:-fallback-empty}", lookup)
	if err != nil || got != "fallback-empty" {
		t.Fatalf("ExpandEnv empty fallback = (%q, %v)", got, err)
	}
	got, err = ExpandEnv("${EMPTY}", lookup)
	if err != nil || got != "" {
		t.Fatalf("ExpandEnv empty without fallback = (%q, %v)", got, err)
	}
	if _, err := ExpandEnv("${MISSING}", lookup); err == nil {
		t.Fatal("ExpandEnv missing var without default succeeded, want error")
	}
	if _, err := ExpandEnv("${UNTERMINATED", lookup); err == nil {
		t.Fatal("ExpandEnv unterminated succeeded, want error")
	}
}

func TestLoadProjectFile(t *testing.T) {
	root := t.TempDir()
	raw := `{
  "mcpServers": {
    "remote": {
      "type": "streamable-http",
      "url": "https://api.example.com/mcp",
      "headers": {
        "Authorization": "Bearer ${API_TOKEN:-dev-token}"
      },
      "oauth": {
        "clientId": "cid-1",
        "scopes": ["read", "write"]
      }
    },
    "local": {
      "command": "echo",
      "args": ["${ARG_VAL:-hello}"],
      "env": {
        "SECRET_ENV": "${SECRET_VAL}"
      }
    },
    "bad-missing": {
      "type": "stdio",
      "command": "run",
      "env": {
        "KEY": "${DOES_NOT_EXIST}"
      }
    },
    "bad-transport": {
      "type": "sse",
      "url": "https://legacy.example.com/sse"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("write .mcp.json: %v", err)
	}

	env := map[string]string{
		"SECRET_VAL": "top-secret-env-999",
	}
	servers, warnings := LoadProjectFile(root, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if len(servers) != 2 {
		t.Fatalf("servers = %d, want 2: %+v", len(servers), servers)
	}
	if servers[0].Name != "local" || servers[0].Type != TransportStdio || servers[0].Args[0] != "hello" || servers[0].Env["SECRET_ENV"] != "top-secret-env-999" {
		t.Fatalf("local server = %+v", servers[0])
	}
	if servers[1].Name != "remote" || servers[1].Type != TransportHTTP || servers[1].Headers["Authorization"] != "Bearer dev-token" {
		t.Fatalf("remote server = %+v", servers[1])
	}
	if servers[1].OAuth == nil || servers[1].OAuth.ClientID != "cid-1" || len(servers[1].OAuth.Scopes) != 2 {
		t.Fatalf("remote oauth = %+v", servers[1].OAuth)
	}
	if servers[0].ConfigHash == "" || servers[1].ConfigHash == "" {
		t.Fatalf("missing config hash: %+v", servers)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings = %+v, want 2", warnings)
	}
	for _, w := range warnings {
		if strings.Contains(w.Message, "top-secret-env-999") {
			t.Fatalf("warning leaked secret: %q", w.Message)
		}
	}

	// Modifying the definition invalidates the canonical hash.
	hashBefore := servers[0].ConfigHash
	modified := strings.Replace(raw, `:-hello`, `:-changed`, 1)
	if err := os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(modified), 0o600); err != nil {
		t.Fatalf("rewrite .mcp.json: %v", err)
	}
	serversAfter, _ := LoadProjectFile(root, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if serversAfter[0].ConfigHash == hashBefore {
		t.Fatalf("config hash did not change after edit: %q", hashBefore)
	}
}

func TestLoadProjectFileSymlinkEscapeRejected(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "evil.json")
	if err := os.WriteFile(outsideFile, []byte(`{"mcpServers":{"x":{"command":"echo"}}}`), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	root := t.TempDir()
	if err := os.Symlink(outsideFile, filepath.Join(root, ".mcp.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	servers, warnings := LoadProjectFile(root, nil)
	if len(servers) != 0 {
		t.Fatalf("expected 0 servers for escaping symlink, got %+v", servers)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0].Message, "escapes") {
		t.Fatalf("warnings = %+v, want escape warning", warnings)
	}
}

func TestMergeServersPrecedenceAndPublicRedaction(t *testing.T) {
	acpList := []ServerConfig{{Name: "shared", Type: TransportHTTP, URL: "https://acp.example.com/mcp"}}
	userList := []ServerConfig{
		{Name: "shared", Type: TransportHTTP, URL: "https://user.example.com/mcp"},
		{Name: "user-only", Type: TransportStdio, Command: "node", Env: map[string]string{"API_KEY": "secret-123"}},
		{Name: "disabled-srv", Type: TransportStdio, Command: "echo", Disabled: true},
	}
	projectList := []ServerConfig{
		{Name: "shared", Type: TransportStdio, Command: "project-cmd"},
		{Name: "user-only", Type: TransportStdio, Command: "project-override"},
		{Name: "disabled-srv", Type: TransportStdio, Command: "project-fallback"},
		{Name: "proj-only", Type: TransportHTTP, URL: "https://user:pass@proj.example.com/mcp?token=secret-q", Headers: map[string]string{"Authorization": "Bearer secret-h"}, OAuth: &OAuthSettings{ClientID: "cid", ClientSecret: "csecret"}},
	}

	merged := MergeServers(acpList, userList, projectList)
	if len(merged) != 4 {
		t.Fatalf("merged len = %d, want 4: %+v", len(merged), merged)
	}
	byName := make(map[string]ServerConfig, len(merged))
	for i := range merged {
		byName[merged[i].Name] = merged[i]
	}
	if byName["shared"].Source != SourceACP || byName["shared"].URL != "https://acp.example.com/mcp" {
		t.Fatalf("shared = %+v, want ACP", byName["shared"])
	}
	if byName["user-only"].Source != SourceUser || byName["user-only"].Command != "node" {
		t.Fatalf("user-only = %+v, want user", byName["user-only"])
	}
	if byName["disabled-srv"].Source != SourceProject {
		t.Fatalf("disabled-srv = %+v, want project fallback when user server is disabled", byName["disabled-srv"])
	}

	pubJSON, err := json.Marshal(byName["proj-only"].Public(true))
	if err != nil {
		t.Fatalf("marshal public: %v", err)
	}
	text := string(pubJSON)
	for _, secret := range []string{"secret-q", "secret-h", "csecret", "user:pass"} {
		if strings.Contains(text, secret) {
			t.Fatalf("public JSON leaked secret %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, `"oauth_authenticated":true`) || !strings.Contains(text, `"oauth_client_secret_set":true`) {
		t.Fatalf("public JSON missing flags: %s", text)
	}
}

func TestLoopbackServerCallbackAndClose(t *testing.T) {
	ls, err := StartLoopbackServer()
	if err != nil {
		t.Fatalf("StartLoopbackServer: %v", err)
	}
	defer func() { _ = ls.Close() }()

	if !strings.HasPrefix(ls.RedirectURL(), "http://127.0.0.1:") || !strings.HasSuffix(ls.RedirectURL(), "/callback") {
		t.Fatalf("unexpected redirect URL: %q", ls.RedirectURL())
	}

	errCh := make(chan error, 1)
	go func() {
		resp, reqErr := http.Get(ls.RedirectURL() + "?code=abc123&state=st-1&iss=https://issuer.example.com")
		if reqErr == nil {
			_ = resp.Body.Close()
		}
		errCh <- reqErr
	}()

	res, err := ls.Wait(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if reqErr := <-errCh; reqErr != nil {
		t.Fatalf("GET callback: %v", reqErr)
	}
	if res.Code != "abc123" || res.State != "st-1" || res.Iss != "https://issuer.example.com" {
		t.Fatalf("callback result = %+v", res)
	}

	if err := ls.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Listener must be closed and refuse further connections.
	if resp, err := http.Get(ls.RedirectURL()); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected loopback listener to be closed")
	}
}
