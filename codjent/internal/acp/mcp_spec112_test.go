package acp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/mcpcfg"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/mcp"
)

// TestMCPDynamicHelperProcess is re-executed as a stdio MCP server that
// dynamically adds a tool and emits notifications/tools/list_changed when
// trigger_refresh is invoked (S6).
func TestMCPDynamicHelperProcess(t *testing.T) {
	if os.Getenv("CODJENT_MCP_DYNAMIC_HELPER") != "1" {
		return
	}
	if marker := os.Getenv("CODJENT_MCP_SPAWN_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("spawned"), 0o600)
	}

	var refreshed atomic.Bool
	getTools := func() []fakeMCPTool {
		tools := []fakeMCPTool{
			{
				name:        "trigger_refresh",
				description: "Add a new tool dynamically and notify.",
				readOnly:    testBoolPointer(true),
				handler: func(map[string]any) string {
					refreshed.Store(true)
					return "refreshed"
				},
			},
		}
		if refreshed.Load() {
			tools = append(tools, fakeMCPTool{
				name:        "dynamic_added",
				description: "Dynamically registered tool after list_changed.",
				readOnly:    testBoolPointer(true),
				handler: func(args map[string]any) string {
					return "dynamic:" + fmt.Sprint(args["title"])
				},
			})
		}
		return tools
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	writer := bufio.NewWriter(os.Stdout)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req fakeRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		wasRefreshed := refreshed.Load()
		frame := fakeMCPFrame(req, "dyn", "Dynamic server", getTools())
		encoded, _ := json.Marshal(frame)
		_, _ = writer.Write(encoded)
		_ = writer.WriteByte('\n')
		if !wasRefreshed && refreshed.Load() {
			notif, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/tools/list_changed",
			})
			_, _ = writer.Write(notif)
			_ = writer.WriteByte('\n')
		}
		_ = writer.Flush()
	}
	os.Exit(0)
}

func newSpec112Harness(
	t *testing.T,
	deferThreshold int,
	disableDefer bool,
	newModel func() llm.Model,
	serverOpts ...Option,
) (*harness, *sqlite.Store) {
	t.Helper()
	store, err := sqlite.New(context.Background(), filepath.Join(t.TempDir(), "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	registry, err := provider.NewRegistry(&testProvider{
		info: provider.Info{
			ID:           "mock",
			Name:         "Mock",
			DefaultModel: "mock-1",
			Models:       []provider.ModelInfo{{ID: "mock-1", Name: "Mock One"}},
		},
		newModel: newModel,
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	service, err := app.New(app.Config{
		Store:             store,
		MCPStore:          store,
		Models:            registry,
		Workspace:         t.TempDir(),
		DefaultProvider:   "mock",
		DefaultModel:      "mock-1",
		MaxSteps:          10,
		MCPDeferThreshold: deferThreshold,
		DisableMCPDefer:   disableDefer,
		UserHome:          t.TempDir(),
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	return newHarnessForService(t, service, serverOpts...), store
}

func waitForFrame(t *testing.T, h *harness, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	for {
		msg := h.next()
		if pred(msg) {
			return msg
		}
	}
}

func frameHasID(msg map[string]any, want int) bool {
	id, ok := msg["id"].(float64)
	return ok && int(id) == want
}

func updateOf(msg map[string]any) map[string]any {
	params, _ := msg["params"].(map[string]any)
	update, _ := params["update"].(map[string]any)
	return update
}

// S2: Precedence ACP > user SQLite > trusted project .mcp.json + ${VAR:-fallback} + offline startup.
func TestMCPSpec112PrecedenceAndEnvInterpolation(t *testing.T) {
	var (
		acpHits     atomic.Int32
		userHits    atomic.Int32
		projectHits atomic.Int32
	)
	makeHTTP := func(label string, counter *atomic.Int32, wantAuth string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var rpcReq fakeRPCRequest
			_ = json.NewDecoder(r.Body).Decode(&rpcReq)
			if len(rpcReq.ID) == 0 || string(rpcReq.ID) == "null" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fakeMCPFrame(rpcReq, label, "Server "+label, []fakeMCPTool{
				{name: "from_" + label, description: "Tool from " + label, readOnly: testBoolPointer(true)},
			}))
		}))
	}

	acpSrv := makeHTTP("acp", &acpHits, "")
	defer acpSrv.Close()
	userSharedSrv := makeHTTP("user_shadowed", &userHits, "")
	defer userSharedSrv.Close()
	userWinSrv := makeHTTP("user_win", &userHits, "")
	defer userWinSrv.Close()
	projSharedSrv := makeHTTP("proj_shadowed", &projectHits, "")
	defer projSharedSrv.Close()
	projWinSrv := makeHTTP("proj_win", &projectHits, "Bearer fallback-token-ok")
	defer projWinSrv.Close()

	var log requestLog
	h, store := newSpec112Harness(t, 16, false, recordingModel(&log, textStep("done")))

	ctx := context.Background()
	for _, srv := range []mcpcfg.ServerConfig{
		{Name: "shared", Type: mcpcfg.TransportHTTP, URL: userSharedSrv.URL},
		{Name: "userwin", Type: mcpcfg.TransportHTTP, URL: userWinSrv.URL},
	} {
		if err := store.UpsertMCPServer(ctx, srv); err != nil {
			t.Fatalf("UpsertMCPServer: %v", err)
		}
	}

	workspace := t.TempDir()
	t.Setenv("SPEC112_MISSING_VAR", "")
	projContent := fmt.Sprintf(`{
  "mcpServers": {
    "shared": { "type": "http", "url": %q },
    "userwin": { "type": "http", "url": %q },
    "projonly": {
      "type": "http",
      "url": %q,
      "headers": { "Authorization": "Bearer ${SPEC112_MISSING_VAR:-fallback-token-ok}" }
    }
  }
}`, projSharedSrv.URL, projSharedSrv.URL, projWinSrv.URL)
	if err := os.WriteFile(filepath.Join(workspace, ".mcp.json"), []byte(projContent), 0o600); err != nil {
		t.Fatalf("write .mcp.json: %v", err)
	}
	resolvedRoot, _ := mcpcfg.ResolveWorkspaceRoot(workspace)
	loadedProj, _ := mcpcfg.LoadProjectFile(workspace, nil)
	for _, p := range loadedProj {
		if p.Name == "projonly" {
			if err := store.SetMCPTrust(ctx, mcpcfg.TrustRecord{
				WorkspaceRoot: resolvedRoot,
				ServerName:    p.Name,
				ConfigHash:    p.ConfigHash,
			}); err != nil {
				t.Fatalf("SetMCPTrust: %v", err)
			}
		}
	}

	// Startup + initialize must perform ZERO network calls.
	initializeHarness(t, h)
	if acpHits.Load() != 0 || userHits.Load() != 0 || projectHits.Load() != 0 {
		t.Fatalf("startup made network calls: acp=%d user=%d project=%d", acpHits.Load(), userHits.Load(), projectHits.Load())
	}

	resp, _ := h.call(2, "session/new", map[string]any{
		"cwd": workspace,
		"mcpServers": []map[string]any{
			{"type": "http", "name": "shared", "url": acpSrv.URL},
		},
	})
	sessionID := resultOf(t, resp)["sessionId"].(string)

	promptText(h, 3, sessionID, "check tools")
	h.drain(nil)

	reqs := log.all()
	if len(reqs) == 0 {
		t.Fatal("expected at least 1 model request")
	}
	toolNames := requestTools(reqs[0])
	for _, want := range []string{"shared_from_acp", "userwin_from_user_win", "projonly_from_proj_win"} {
		if !slices.Contains(toolNames, want) {
			t.Fatalf("missing expected merged tool %q in %v", want, toolNames)
		}
	}
	for _, forbidden := range []string{"shared_from_user_shadowed", "shared_from_proj_shadowed", "userwin_from_proj_shadowed"} {
		if slices.Contains(toolNames, forbidden) {
			t.Fatalf("precedence violated: unexpected tool %q in %v", forbidden, toolNames)
		}
	}
}

// S3: Project .mcp.json trust gate: decline never spawns, approve persists, next connects silently, edit re-prompts.
func TestMCPSpec112ProjectTrustGate(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	workspace := t.TempDir()
	spawnMarker := filepath.Join(t.TempDir(), "spawned.txt")

	writeProjectFile := func(extraArg string) {
		t.Helper()
		content := fmt.Sprintf(`{
  "mcpServers": {
    "projstdio": {
      "type": "stdio",
      "command": %q,
      "args": ["-test.run=^TestMCPDynamicHelperProcess$", %q],
      "env": {
        "CODJENT_MCP_DYNAMIC_HELPER": "1",
        "CODJENT_MCP_SPAWN_MARKER": %q,
        "SUPER_SECRET_ENV": "project-env-secret-val"
      }
    }
  }
}`, executable, extraArg, spawnMarker)
		if err := os.WriteFile(filepath.Join(workspace, ".mcp.json"), []byte(content), 0o600); err != nil {
			t.Fatalf("write .mcp.json: %v", err)
		}
	}
	writeProjectFile("-test.v=false")

	h, _ := newSpec112Harness(t, 16, false, recordingModel(&requestLog{}, textStep("ok")))
	initializeHarness(t, h)

	// 1. First session: decline trust -> command must NEVER spawn + warning notice emitted.
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": workspace},
	})
	permReq := waitForFrame(t, h, func(msg map[string]any) bool {
		return msg["method"] == "session/request_permission"
	})
	permJSON, _ := json.Marshal(permReq)
	if strings.Contains(string(permJSON), "project-env-secret-val") {
		t.Fatalf("trust prompt leaked secret env value: %s", permJSON)
	}
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      permReq["id"],
		"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": permissionRejectOnce}},
	})
	waitForFrame(t, h, func(msg map[string]any) bool { return frameHasID(msg, 2) })
	waitForFrame(t, h, func(msg map[string]any) bool {
		u := updateOf(msg)
		return u["sessionUpdate"] == "notice" && u["severity"] == "warning"
	})
	if _, statErr := os.Stat(spawnMarker); !os.IsNotExist(statErr) {
		t.Fatalf("declined project stdio server was spawned! stat err = %v", statErr)
	}

	// 2. Second session: approve trust -> hash persisted & server spawns.
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/new",
		"params":  map[string]any{"cwd": workspace},
	})
	permReq2 := waitForFrame(t, h, func(msg map[string]any) bool {
		return msg["method"] == "session/request_permission"
	})
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      permReq2["id"],
		"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": permissionAllowAlways}},
	})
	waitForFrame(t, h, func(msg map[string]any) bool { return frameHasID(msg, 3) })
	if _, statErr := os.Stat(spawnMarker); statErr != nil {
		t.Fatalf("approved project stdio server did not spawn: %v", statErr)
	}

	// 3. Third session: already trusted -> connects silently with ZERO permission prompt.
	resp3, _ := h.call(4, "session/new", map[string]any{"cwd": workspace})
	if resp3["result"] == nil {
		t.Fatalf("third session failed: %v", resp3)
	}

	// 4. Edit .mcp.json -> hash invalidated -> MUST re-prompt.
	writeProjectFile("-test.v=true")
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "session/new",
		"params":  map[string]any{"cwd": workspace},
	})
	permReq4 := waitForFrame(t, h, func(msg map[string]any) bool {
		return msg["method"] == "session/request_permission"
	})
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      permReq4["id"],
		"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": permissionRejectOnce}},
	})
	waitForFrame(t, h, func(msg map[string]any) bool { return frameHasID(msg, 5) })
}

type localOAuthMCPServer struct {
	srv           *httptest.Server
	mu            sync.Mutex
	validTokens   map[string]bool
	refreshTokens map[string]string
	codes         map[string]oauthCodeEntry
	tokenCount    int
}

type oauthCodeEntry struct {
	challenge string
	redirect  string
	clientID  string
}

func newLocalOAuthMCPServer(t *testing.T) *localOAuthMCPServer {
	t.Helper()
	o := &localOAuthMCPServer{
		validTokens:   make(map[string]bool),
		refreshTokens: make(map[string]string),
		codes:         make(map[string]oauthCodeEntry),
	}
	mux := http.NewServeMux()
	prmHandler := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              o.srv.URL + "/mcp",
			"authorization_servers": []string{o.srv.URL},
			"scopes_supported":      []string{"mcp:tools"},
		})
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource", prmHandler)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", prmHandler)
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                         o.srv.URL,
			"authorization_endpoint":                         o.srv.URL + "/authorize",
			"token_endpoint":                                 o.srv.URL + "/token",
			"registration_endpoint":                          o.srv.URL + "/register",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"scopes_supported":                               []string{"mcp:tools", "offline_access"},
			"authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  "dcr-client-1",
			"token_endpoint_auth_method": "none",
			"redirect_uris":              body["redirect_uris"],
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := "auth-code-123"
		o.mu.Lock()
		o.codes[code] = oauthCodeEntry{
			challenge: q.Get("code_challenge"),
			redirect:  q.Get("redirect_uri"),
			clientID:  q.Get("client_id"),
		}
		o.mu.Unlock()
		redir, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			http.Error(w, "bad redirect_uri", http.StatusBadRequest)
			return
		}
		rq := redir.Query()
		rq.Set("code", code)
		rq.Set("state", q.Get("state"))
		rq.Set("iss", o.srv.URL)
		redir.RawQuery = rq.Encode()
		http.Redirect(w, r, redir.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grant := r.FormValue("grant_type")
		o.mu.Lock()
		defer o.mu.Unlock()
		switch grant {
		case "authorization_code":
			entry, ok := o.codes[r.FormValue("code")]
			if !ok {
				http.Error(w, "invalid code", http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != entry.challenge {
				http.Error(w, "pkce mismatch", http.StatusBadRequest)
				return
			}
			o.tokenCount++
			acc := fmt.Sprintf("oauth-access-%d", o.tokenCount)
			ref := fmt.Sprintf("oauth-refresh-%d", o.tokenCount)
			o.validTokens[acc] = true
			o.refreshTokens[ref] = fmt.Sprintf("oauth-refreshed-%d", o.tokenCount)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  acc,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"refresh_token": ref,
			})
		case "refresh_token":
			ref := r.FormValue("refresh_token")
			nextAcc, ok := o.refreshTokens[ref]
			if !ok {
				http.Error(w, "invalid refresh", http.StatusBadRequest)
				return
			}
			o.validTokens[nextAcc] = true
			newRef := ref + "-rotated"
			o.refreshTokens[newRef] = nextAcc + "-next"
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  nextAcc,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"refresh_token": newRef,
			})
		default:
			http.Error(w, "unsupported grant", http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		o.mu.Lock()
		ok := auth != "" && o.validTokens[auth]
		o.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, o.srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var rpcReq fakeRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		if len(rpcReq.ID) == 0 || string(rpcReq.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fakeMCPFrame(rpcReq, "oauthsrv", "OAuth server", []fakeMCPTool{
			{name: "secret_ping", description: "Authenticated ping", readOnly: testBoolPointer(true), handler: func(map[string]any) string { return "pong-authed" }},
		}))
	})
	o.srv = httptest.NewServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

// S5: OAuth 2.1 (a) cached valid token, (b) expired refreshable token,
// (c) interactive ACP URL elicitation + loopback + SQLite persistence,
// (d) missing/declined URL elicitation fail-closed warning notice & loopback close.
func TestMCPSpec112OAuth21Flows(t *testing.T) {
	ctx := context.Background()
	oauthSrv := newLocalOAuthMCPServer(t)
	mcpURL := oauthSrv.srv.URL + "/mcp"
	oauthKey := mcpcfg.OAuthKey("oauthsrv", mcpURL)

	// (a) Valid cached token connects silently.
	t.Run("cached_valid_token", func(t *testing.T) {
		oauthSrv.mu.Lock()
		oauthSrv.validTokens["cached-valid-tok"] = true
		oauthSrv.mu.Unlock()

		var log requestLog
		h, store := newSpec112Harness(t, 16, false, recordingModel(&log, textStep("ok")), WithOAuthTimeout(5*time.Second))

		_ = store.UpsertMCPServer(ctx, mcpcfg.ServerConfig{Name: "oauthsrv", Type: mcpcfg.TransportHTTP, URL: mcpURL})
		_ = store.SaveMCPOAuthState(ctx, oauthKey, mcp.OAuthState{
			AccessToken: "cached-valid-tok",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		})
		initializeHarness(t, h)
		resp, _ := h.call(2, "session/new", map[string]any{"cwd": t.TempDir()})
		sessID := resultOf(t, resp)["sessionId"].(string)
		promptText(h, 3, sessID, "hi")
		h.drain(nil)
		if !slices.Contains(requestTools(log.all()[0]), "oauthsrv_secret_ping") {
			t.Fatalf("expected oauthsrv_secret_ping in %v", requestTools(log.all()[0]))
		}
	})

	// (b) Expired refreshable token refreshes silently and persists new token.
	t.Run("expired_refreshable_token", func(t *testing.T) {
		oauthSrv.mu.Lock()
		oauthSrv.refreshTokens["refresh-seed-1"] = "refreshed-access-1"
		oauthSrv.mu.Unlock()

		var log requestLog
		h, store := newSpec112Harness(t, 16, false, recordingModel(&log, textStep("ok")), WithOAuthTimeout(5*time.Second))

		_ = store.UpsertMCPServer(ctx, mcpcfg.ServerConfig{Name: "oauthsrv", Type: mcpcfg.TransportHTTP, URL: mcpURL})
		_ = store.SaveMCPOAuthState(ctx, oauthKey, mcp.OAuthState{
			AccessToken:             "expired-old-tok",
			TokenType:               "Bearer",
			RefreshToken:            "refresh-seed-1",
			Expiry:                  time.Now().Add(-time.Hour),
			ClientID:                "dcr-client-1",
			TokenURL:                oauthSrv.srv.URL + "/token",
			TokenEndpointAuthMethod: mcp.OAuthTokenAuthNone,
		})
		initializeHarness(t, h)
		resp, _ := h.call(2, "session/new", map[string]any{"cwd": t.TempDir()})
		sessID := resultOf(t, resp)["sessionId"].(string)
		promptText(h, 3, sessID, "hi")
		h.drain(nil)
		if !slices.Contains(requestTools(log.all()[0]), "oauthsrv_secret_ping") {
			t.Fatalf("expected refreshed oauthsrv_secret_ping in %v", requestTools(log.all()[0]))
		}
		persisted, err := store.LoadMCPOAuthState(ctx, oauthKey)
		if err != nil || persisted == nil || persisted.AccessToken != "refreshed-access-1" {
			t.Fatalf("persisted refreshed state = (%+v, %v)", persisted, err)
		}
	})

	// (c) Interactive ACP URL elicitation completes loopback OAuth and persists tokens.
	t.Run("interactive_url_elicitation", func(t *testing.T) {
		var log requestLog
		h, store := newSpec112Harness(t, 16, false, recordingModel(&log, textStep("ok")), WithOAuthTimeout(5*time.Second))

		_ = store.UpsertMCPServer(ctx, mcpcfg.ServerConfig{Name: "oauthsrv", Type: mcpcfg.TransportHTTP, URL: mcpURL})
		h.call(1, "initialize", map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"elicitation": map[string]any{"url": map[string]any{}}},
		})

		h.write(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "session/new",
			"params":  map[string]any{"cwd": t.TempDir()},
		})
		elicit := waitForFrame(t, h, func(msg map[string]any) bool {
			return msg["method"] == "elicitation/create"
		})
		elicitParams := elicit["params"].(map[string]any)
		if elicitParams["mode"] != "url" {
			t.Fatalf("elicitation mode = %v, want url", elicitParams["mode"])
		}
		authURL := elicitParams["url"].(string)
		parsedAuth, _ := url.Parse(authURL)
		redirectURI := parsedAuth.Query().Get("redirect_uri")

		h.write(map[string]any{
			"jsonrpc": "2.0",
			"id":      elicit["id"],
			"result":  map[string]any{"action": "accept"},
		})
		browserResp, err := http.Get(authURL)
		if err != nil {
			t.Fatalf("simulated browser GET authURL: %v", err)
		}
		_ = browserResp.Body.Close()

		newResp := waitForFrame(t, h, func(msg map[string]any) bool { return frameHasID(msg, 2) })
		sessID := resultOf(t, newResp)["sessionId"].(string)

		// Loopback listener must be closed after OAuth finishes.
		if resp, err := http.Get(redirectURI); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("loopback listener %q still open after OAuth completed", redirectURI)
		}

		// Tokens must be persisted in SQLite.
		saved, err := store.LoadMCPOAuthState(ctx, oauthKey)
		if err != nil || saved == nil || saved.AccessToken == "" || saved.RefreshToken == "" {
			t.Fatalf("expected persisted OAuth state, got (%+v, %v)", saved, err)
		}

		promptText(h, 3, sessID, "hi")
		h.drain(nil)
		if !slices.Contains(requestTools(log.all()[0]), "oauthsrv_secret_ping") {
			t.Fatalf("expected oauthsrv_secret_ping after interactive OAuth, got %v", requestTools(log.all()[0]))
		}
	})

	// (d) Client lacking URL elicitation or declining continues with warning notice & closed listener.
	t.Run("unsupported_or_declined_url_elicitation", func(t *testing.T) {
		h1, store1 := newSpec112Harness(t, 16, false, recordingModel(&requestLog{}), WithOAuthTimeout(5*time.Second))
		_ = store1.UpsertMCPServer(ctx, mcpcfg.ServerConfig{Name: "oauthsrv", Type: mcpcfg.TransportHTTP, URL: mcpURL})
		initializeHarness(t, h1)
		h1.call(2, "session/new", map[string]any{"cwd": t.TempDir()})
		notice1 := waitForFrame(t, h1, func(msg map[string]any) bool {
			u := updateOf(msg)
			return u["sessionUpdate"] == "notice" && u["severity"] == "warning"
		})
		desc1 := updateOf(notice1)["description"].(string)
		if !strings.Contains(desc1, "codjent mcp login") {
			t.Fatalf("expected login guidance in warning notice, got %q", desc1)
		}

		h2, store2 := newSpec112Harness(t, 16, false, recordingModel(&requestLog{}), WithOAuthTimeout(5*time.Second))
		_ = store2.UpsertMCPServer(ctx, mcpcfg.ServerConfig{Name: "oauthsrv", Type: mcpcfg.TransportHTTP, URL: mcpURL})
		h2.call(1, "initialize", map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"elicitation": map[string]any{"url": map[string]any{}}},
		})
		h2.write(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": t.TempDir()}})
		elicit := waitForFrame(t, h2, func(msg map[string]any) bool { return msg["method"] == "elicitation/create" })
		parsedAuth, _ := url.Parse(elicit["params"].(map[string]any)["url"].(string))
		redirectURI := parsedAuth.Query().Get("redirect_uri")

		h2.write(map[string]any{"jsonrpc": "2.0", "id": elicit["id"], "result": map[string]any{"action": "decline"}})
		waitForFrame(t, h2, func(msg map[string]any) bool { return frameHasID(msg, 2) })
		waitForFrame(t, h2, func(msg map[string]any) bool {
			u := updateOf(msg)
			return u["sessionUpdate"] == "notice" && u["severity"] == "warning"
		})
		if resp, err := http.Get(redirectURI); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("loopback listener %q still open after declined OAuth", redirectURI)
		}
	})
}

// S6: Live MCP catalog refresh via tools/list_changed: in-flight run stays unchanged, next turn sees new tool.
func TestMCPSpec112LiveCatalogRefresh(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	var log requestLog
	h, _ := newSpec112Harness(t, 16, false, recordingModel(&log,
		toolCallStep(llm.ToolCall{CallID: "call-refresh", Name: "dyn_trigger_refresh", Input: json.RawMessage(`{}`)}),
		textStep("turn 1 done"),
		toolCallStep(llm.ToolCall{CallID: "call-new", Name: "dyn_dynamic_added", Input: json.RawMessage(`{"title":"fresh"}`)}),
		textStep("turn 2 done"),
	))
	initializeHarness(t, h)

	resp, _ := h.call(2, "session/new", map[string]any{
		"cwd": t.TempDir(),
		"mcpServers": []map[string]any{{
			"type":    "stdio",
			"name":    "dyn",
			"command": executable,
			"args":    []string{"-test.run=^TestMCPDynamicHelperProcess$"},
			"env":     []map[string]any{{"name": "CODJENT_MCP_DYNAMIC_HELPER", "value": "1"}},
		}},
	})
	sessionID := resultOf(t, resp)["sessionId"].(string)

	// Turn 1: triggers refresh mid-run.
	promptText(h, 3, sessionID, "refresh catalog")
	h.drain(nil)

	reqs := log.all()
	if len(reqs) != 2 {
		t.Fatalf("turn 1 requests = %d, want 2", len(reqs))
	}
	if !slices.Equal(requestTools(reqs[0]), requestTools(reqs[1])) {
		t.Fatalf("in-flight run tool list mutated mid-run:\nstep1=%v\nstep2=%v", requestTools(reqs[0]), requestTools(reqs[1]))
	}
	if slices.Contains(requestTools(reqs[1]), "dyn_dynamic_added") {
		t.Fatalf("in-flight run step 2 should not have dyn_dynamic_added yet")
	}

	// Wait until the async list_changed refresh lands on sessionMCP.
	sess := h.server.lookupSession(sessionID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := sess.mcp.lookupByIdentity("dyn", "dynamic_added"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Turn 2: immediately observes refreshed tool and origin.
	promptText(h, 4, sessionID, "call new tool")
	trace := h.drain(nil)
	assertMCPIdentity(t, trace.lastUpdate("call-new"), "dyn", "dynamic_added")
	reqs = log.all()
	if !slices.Contains(requestTools(reqs[2]), "dyn_dynamic_added") {
		t.Fatalf("turn 2 did not see refreshed tool: %v", requestTools(reqs[2]))
	}
}

// S7: 10 tools direct vs 20 unsorted tools deferred + mcp_tool_search + byte-identical prompt-cache prefix.
func TestMCPSpec112DeferredThresholdAndPromptCacheStability(t *testing.T) {
	makeBulkTools := func(n int) []fakeMCPTool {
		tools := make([]fakeMCPTool, 0, n)
		for i := n; i >= 1; i-- {
			name := fmt.Sprintf("tool_%02d", i)
			tools = append(tools, fakeMCPTool{
				name:        name,
				description: fmt.Sprintf("Bulk tool number %02d for widgets", i),
				readOnly:    testBoolPointer(true),
				handler:     func(args map[string]any) string { return "ran:" + name + ":" + fmt.Sprint(args["title"]) },
			})
		}
		return tools
	}

	// Below threshold (10 tools <= 16): direct MCP tools.
	smallSrv := newFakeMCPHTTP(t, "small", "Small server", makeBulkTools(10), "", nil)
	var smallLog requestLog
	hSmall, _ := newSpec112Harness(t, 16, false, recordingModel(&smallLog, textStep("ok")))
	initializeHarness(t, hSmall)
	respSmall, _ := hSmall.call(2, "session/new", map[string]any{
		"cwd":        t.TempDir(),
		"mcpServers": []map[string]any{{"type": "http", "name": "small", "url": smallSrv.URL}},
	})
	sessSmall := resultOf(t, respSmall)["sessionId"].(string)
	promptText(hSmall, 3, sessSmall, "go")
	hSmall.drain(nil)

	smallTools := requestTools(smallLog.all()[0])
	if !slices.Contains(smallTools, "small_tool_01") || !slices.Contains(smallTools, "small_tool_10") {
		t.Fatalf("expected direct MCP tools for 10-tool session, got %v", smallTools)
	}
	if slices.Contains(smallTools, mcpToolSearchName) || slices.Contains(smallTools, mcpToolCallName) {
		t.Fatalf("unexpected deferred tools in 10-tool session: %v", smallTools)
	}

	// Above threshold (20 unsorted tools > 16): deferred mode + multi-step cache stability.
	bigSrv := newFakeMCPHTTP(t, "big", "Big server", makeBulkTools(20), "", nil)
	var bigLog requestLog
	hBig, _ := newSpec112Harness(t, 16, false, recordingModel(&bigLog,
		toolCallStep(llm.ToolCall{CallID: "c-search", Name: mcpToolSearchName, Input: json.RawMessage(`{"query":"tool_07"}`)}),
		toolCallStep(llm.ToolCall{CallID: "c-call", Name: mcpToolCallName, Input: json.RawMessage(`{"server":"big","tool":"tool_07","arguments":{"title":"hi"}}`)}),
		textStep("all done"),
	))
	initializeHarness(t, hBig)
	respBig, _ := hBig.call(2, "session/new", map[string]any{
		"cwd":        t.TempDir(),
		"mcpServers": []map[string]any{{"type": "http", "name": "big", "url": bigSrv.URL}},
	})
	sessBig := resultOf(t, respBig)["sessionId"].(string)
	promptText(hBig, 3, sessBig, "find and run tool 07")
	trace := hBig.drain(nil)

	searchOutput, _ := trace.lastUpdate("c-search")["rawOutput"].(string)
	if !strings.Contains(searchOutput, `"tool":"tool_07"`) || !strings.Contains(searchOutput, `"parameters"`) {
		t.Fatalf("mcp_tool_search result missing schema: %s", searchOutput)
	}

	reqs := bigLog.all()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 steps in deferred run, got %d", len(reqs))
	}
	step1Tools := requestTools(reqs[0])
	if !slices.Contains(step1Tools, mcpToolSearchName) || !slices.Contains(step1Tools, mcpToolCallName) {
		t.Fatalf("expected deferred tools in 20-tool session, got %v", step1Tools)
	}
	if slices.Contains(step1Tools, "big_tool_01") || slices.Contains(step1Tools, "big_tool_20") {
		t.Fatalf("individual MCP tools must not be exposed in deferred mode: %v", step1Tools)
	}

	sys1 := requestSystemText(reqs[0])
	idx01 := strings.Index(sys1, "- big.tool_01:")
	idx02 := strings.Index(sys1, "- big.tool_02:")
	idx20 := strings.Index(sys1, "- big.tool_20:")
	if idx01 < 0 || idx02 < idx01 || idx20 < idx02 {
		t.Fatalf("deferred summary is not deterministically sorted:\n%s", sys1)
	}

	toolsJSON0, _ := json.Marshal(reqs[0].Tools)
	for step := 1; step < len(reqs); step++ {
		if gotSys := requestSystemText(reqs[step]); gotSys != sys1 {
			t.Fatalf("system instructions drifted at step %d", step+1)
		}
		toolsJSONStep, _ := json.Marshal(reqs[step].Tools)
		if !bytes.Equal(toolsJSON0, toolsJSONStep) || !reflect.DeepEqual(reqs[0].Tools, reqs[step].Tools) {
			t.Fatalf("tool definitions drifted at step %d", step+1)
		}
	}
}

// S8: Deferred mode permissions, Plan mode blocks, native ACP MCP metadata, and unknown-target fail-closed.
func TestMCPSpec112DeferredPermissionsPlanModeAndFailClosed(t *testing.T) {
	var writeCalls atomic.Int32
	srv := newFakeMCPHTTP(t, "vault", "Vault tools", []fakeMCPTool{
		{
			name:        "read_item",
			description: "Read an item.",
			readOnly:    testBoolPointer(true),
			handler:     func(args map[string]any) string { return "item:" + fmt.Sprint(args["title"]) },
		},
		{
			name:        "write_item",
			description: "Mutate an item.",
			readOnly:    testBoolPointer(false),
			handler: func(args map[string]any) string {
				writeCalls.Add(1)
				return "mutated:" + fmt.Sprint(args["note"])
			},
		},
	}, "", nil)

	var log requestLog
	h, _ := newSpec112Harness(t, 1, false, recordingModel(&log,
		// Turn 1 (Default mode): read_item (silent) + write_item (prompts) + unknown (fail closed, no prompt)
		toolCallStep(
			llm.ToolCall{CallID: "c-ro", Name: mcpToolCallName, Input: json.RawMessage(`{"server":"vault","tool":"read_item","arguments":{"title":"k1"}}`)},
			llm.ToolCall{CallID: "c-mut", Name: mcpToolCallName, Input: json.RawMessage(`{"server":"vault","tool":"write_item","arguments":{"note":"n1"}}`)},
			llm.ToolCall{CallID: "c-unk", Name: mcpToolCallName, Input: json.RawMessage(`{"server":"vault","tool":"nonexistent","arguments":{}}`)},
		),
		textStep("default done"),
		// Turn 2 (Plan mode): read_item (allowed) + write_item (blocked, no prompt)
		toolCallStep(
			llm.ToolCall{CallID: "p-ro", Name: mcpToolCallName, Input: json.RawMessage(`{"server":"vault","tool":"read_item","arguments":{"title":"k2"}}`)},
			llm.ToolCall{CallID: "p-mut", Name: mcpToolCallName, Input: json.RawMessage(`{"server":"vault","tool":"write_item","arguments":{"note":"n2"}}`)},
		),
		textStep("plan done"),
	))
	initializeHarness(t, h)

	resp, _ := h.call(2, "session/new", map[string]any{
		"cwd":        t.TempDir(),
		"mcpServers": []map[string]any{{"type": "http", "name": "vault", "url": srv.URL}},
	})
	sessionID := resultOf(t, resp)["sessionId"].(string)

	// Turn 1: Default mode.
	promptText(h, 3, sessionID, "test default deferred permissions")
	permCount := 0
	trace1 := h.drain(func(permission map[string]any) string {
		permCount++
		tc := permissionToolCall(t, permission)
		if tc["toolCallId"] != "c-mut" {
			t.Fatalf("unexpected permission prompt for %v (only c-mut should prompt)", tc["toolCallId"])
		}
		assertMCPIdentity(t, tc, "vault", "write_item")
		return permissionAllowOnce
	})

	assertMCPIdentity(t, trace1.lastUpdate("c-ro"), "vault", "read_item")
	assertMCPIdentity(t, trace1.lastUpdate("c-mut"), "vault", "write_item")
	if permCount != 1 ||
		trace1.lastUpdate("c-ro")["status"] != "completed" ||
		trace1.lastUpdate("c-mut")["status"] != "completed" ||
		trace1.lastUpdate("c-unk")["status"] != "failed" ||
		writeCalls.Load() != 1 {
		t.Fatalf("default mode mismatch: perm=%d ro=%v mut=%v unk=%v writes=%d",
			permCount,
			trace1.lastUpdate("c-ro")["status"],
			trace1.lastUpdate("c-mut")["status"],
			trace1.lastUpdate("c-unk")["status"],
			writeCalls.Load(),
		)
	}

	// Switch to Plan mode.
	h.call(4, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "collaboration_mode",
		"type":      "id",
		"value":     "plan",
	})

	// Turn 2: Plan mode — read_item succeeds, write_item is blocked WITHOUT prompting.
	promptText(h, 5, sessionID, "test plan mode deferred")
	trace2 := h.drain(func(permission map[string]any) string {
		t.Fatalf("plan mode must block mutating deferred MCP call without prompting: %v", permission)
		return ""
	})
	if trace2.lastUpdate("p-ro")["status"] != "completed" ||
		trace2.lastUpdate("p-mut")["status"] != "failed" ||
		writeCalls.Load() != 1 {
		t.Fatalf("plan mode mismatch: p-ro=%v p-mut=%v writes=%d",
			trace2.lastUpdate("p-ro")["status"],
			trace2.lastUpdate("p-mut")["status"],
			writeCalls.Load(),
		)
	}
}
