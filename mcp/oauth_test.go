package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type memoryOAuthStore struct {
	mu      sync.Mutex
	state   *OAuthState
	saves   []OAuthState
	loadErr error
	saveErr error
}

func (s *memoryOAuthStore) Load(_ context.Context) (*OAuthState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	if s.state == nil {
		return nil, nil
	}
	cp := *s.state
	cp.Scopes = slices.Clone(cp.Scopes)
	return &cp, nil
}

func (s *memoryOAuthStore) Save(_ context.Context, state OAuthState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	cp := state
	cp.Scopes = slices.Clone(cp.Scopes)
	s.state = &cp
	s.saves = append(s.saves, cp)
	return nil
}

func (s *memoryOAuthStore) saveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.saves)
}

func (s *memoryOAuthStore) current() *OAuthState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		return nil
	}
	cp := *s.state
	cp.Scopes = slices.Clone(cp.Scopes)
	return &cp
}

type fakeOAuthEnv struct {
	t *testing.T

	asServer  *httptest.Server
	mcpServer *httptest.Server

	mu                    sync.Mutex
	supportCIMD           bool
	supportDCR            bool
	advertiseIss          bool
	advertiseOfflineScope bool
	scopesSupported       []string
	requireWriteScope     bool

	// Issued records & verification
	registeredClients map[string]string // client_id -> client_secret
	dcrCalls          int
	authCodeCalls     int
	tokenCalls        int
	refreshCalls      int
	lastAuthParams    url.Values
	lastTokenClientID string
	lastResource      string

	validTokens   map[string][]string // access_token -> scopes
	refreshTokens map[string]string   // refresh_token -> client_id
	codes         map[string]issuedCode
	nextSeq       int
	overrideIss   string
}

type issuedCode struct {
	clientID      string
	redirectURI   string
	codeChallenge string
	resource      string
	scopes        []string
}

func newFakeOAuthEnv(t *testing.T, useTLS bool) *fakeOAuthEnv {
	t.Helper()

	env := &fakeOAuthEnv{
		t:                     t,
		advertiseOfflineScope: true,
		scopesSupported:       []string{"mcp:read", "mcp:write", "mcp:drop"},
		registeredClients:     map[string]string{"pre-client": "pre-secret"},
		validTokens:           make(map[string][]string),
		refreshTokens:         make(map[string]string),
		codes:                 make(map[string]issuedCode),
	}

	asMux := http.NewServeMux()
	asMux.HandleFunc("/.well-known/oauth-authorization-server", env.handleASMetadata)
	asMux.HandleFunc("/register", env.handleRegister)
	asMux.HandleFunc("/token", env.handleToken)

	if useTLS {
		env.asServer = httptest.NewTLSServer(asMux)
	} else {
		env.asServer = httptest.NewServer(asMux)
	}
	t.Cleanup(env.asServer.Close)

	srv := sdk.NewServer(&sdk.Implementation{Name: "oauth-test", Version: "1.0.0"}, nil)
	addTextTool(srv, "echo", "Echo text.", echoHandler)
	sdkHandler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil)

	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/.well-known/oauth-protected-resource", env.handlePRM)
	mcpMux.HandleFunc("/.well-known/oauth-protected-resource/mcp", env.handlePRM)
	mcpMux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		env.handleMCP(w, r, sdkHandler)
	})

	if useTLS {
		env.mcpServer = httptest.NewTLSServer(mcpMux)
	} else {
		env.mcpServer = httptest.NewServer(mcpMux)
	}
	t.Cleanup(env.mcpServer.Close)

	return env
}

func (e *fakeOAuthEnv) httpClient() *http.Client {
	if strings.HasPrefix(e.asServer.URL, "https://") {
		return e.asServer.Client()
	}
	return nil
}

func (e *fakeOAuthEnv) mcpURL() string {
	return e.mcpServer.URL + "/mcp"
}

func (e *fakeOAuthEnv) handlePRM(w http.ResponseWriter, _ *http.Request) {
	e.mu.Lock()
	scopes := slices.Clone(e.scopesSupported)
	e.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource":                 e.mcpURL(),
		"authorization_servers":    []string{e.asServer.URL},
		"scopes_supported":         scopes,
		"bearer_methods_supported": []string{"header"},
	})
}

func (e *fakeOAuthEnv) handleASMetadata(w http.ResponseWriter, _ *http.Request) {
	e.mu.Lock()
	cimd := e.supportCIMD
	dcr := e.supportDCR
	advIss := e.advertiseIss
	advOffline := e.advertiseOfflineScope
	e.mu.Unlock()

	scopes := []string{"mcp:read", "mcp:write", "mcp:drop"}
	if advOffline {
		scopes = append(scopes, "offline_access")
	}
	meta := map[string]any{
		"issuer":                                         e.asServer.URL,
		"authorization_endpoint":                         e.asServer.URL + "/authorize",
		"token_endpoint":                                 e.asServer.URL + "/token",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               scopes,
		"token_endpoint_auth_methods_supported":          []string{"client_secret_post", "client_secret_basic", "none"},
		"client_id_metadata_document_supported":          cimd,
		"authorization_response_iss_parameter_supported": advIss,
	}
	if dcr {
		meta["registration_endpoint"] = e.asServer.URL + "/register"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(meta)
}

func (e *fakeOAuthEnv) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	e.mu.Lock()
	e.dcrCalls++
	id := fmt.Sprintf("dcr-client-%d", e.dcrCalls)
	secret := fmt.Sprintf("dcr-secret-%d", e.dcrCalls)
	e.registeredClients[id] = secret
	e.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id":                  id,
		"client_secret":              secret,
		"redirect_uris":              req["redirect_uris"],
		"token_endpoint_auth_method": "client_secret_post",
	})
}

func (e *fakeOAuthEnv) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	clientID := r.Form.Get("client_id")
	clientSecret := r.Form.Get("client_secret")
	if basicID, basicSecret, ok := r.BasicAuth(); ok {
		if unescaped, err := url.QueryUnescape(basicID); err == nil {
			basicID = unescaped
		}
		if unescaped, err := url.QueryUnescape(basicSecret); err == nil {
			basicSecret = unescaped
		}
		clientID = basicID
		clientSecret = basicSecret
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	grantType := r.Form.Get("grant_type")
	switch grantType {
	case "authorization_code":
		e.tokenCalls++
		codeVal := r.Form.Get("code")
		issued, ok := e.codes[codeVal]
		if !ok {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		delete(e.codes, codeVal)

		// Verify PKCE S256
		verifier := r.Form.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if gotChallenge != issued.codeChallenge {
			http.Error(w, `{"error":"invalid_grant","error_description":"pkce mismatch"}`, http.StatusBadRequest)
			return
		}
		if expectedSecret, known := e.registeredClients[clientID]; known && expectedSecret != "" && expectedSecret != clientSecret {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		e.lastTokenClientID = clientID
		e.lastResource = r.Form.Get("resource")

		e.nextSeq++
		accessTok := fmt.Sprintf("access-tok-%d", e.nextSeq)
		refreshTok := fmt.Sprintf("refresh-tok-%d", e.nextSeq)
		e.validTokens[accessTok] = slices.Clone(issued.scopes)
		e.refreshTokens[refreshTok] = clientID

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  accessTok,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": refreshTok,
			"scope":         strings.Join(issued.scopes, " "),
		})
	case "refresh_token":
		e.refreshCalls++
		refreshTok := r.Form.Get("refresh_token")
		ownerClient, ok := e.refreshTokens[refreshTok]
		if !ok || (ownerClient != "" && ownerClient != clientID) {
			http.Error(w, `{"error":"invalid_grant","error_description":"revoked refresh token"}`, http.StatusBadRequest)
			return
		}
		delete(e.refreshTokens, refreshTok)
		e.nextSeq++
		newAccess := fmt.Sprintf("refreshed-access-%d", e.nextSeq)
		newRefresh := fmt.Sprintf("rotated-refresh-%d", e.nextSeq)
		e.validTokens[newAccess] = []string{"mcp:read"}
		e.refreshTokens[newRefresh] = clientID

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": newRefresh,
			"scope":         "mcp:read",
		})
	default:
		http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
	}
}

func (e *fakeOAuthEnv) handleMCP(w http.ResponseWriter, r *http.Request, next http.Handler) {
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, e.mcpServer.URL))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	bearerTok := strings.TrimPrefix(authHeader, "Bearer ")
	e.mu.Lock()
	scopes, valid := e.validTokens[bearerTok]
	needWrite := e.requireWriteScope
	e.mu.Unlock()
	if !valid {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="invalid_token", resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, e.mcpServer.URL))
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	if needWrite && !slices.Contains(scopes, "mcp:write") {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="insufficient_scope", scope="mcp:write", resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, e.mcpServer.URL))
		http.Error(w, "insufficient scope", http.StatusForbidden)
		return
	}
	next.ServeHTTP(w, r)
}

func (e *fakeOAuthEnv) authorizer() OAuthAuthorizer {
	return func(_ context.Context, req OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
		parsed, err := url.Parse(req.URL)
		if err != nil {
			return OAuthAuthorizationResponse{}, err
		}
		q := parsed.Query()
		e.mu.Lock()
		defer e.mu.Unlock()
		e.authCodeCalls++
		e.lastAuthParams = q
		e.nextSeq++
		codeVal := fmt.Sprintf("auth-code-%d", e.nextSeq)
		e.codes[codeVal] = issuedCode{
			clientID:      q.Get("client_id"),
			redirectURI:   q.Get("redirect_uri"),
			codeChallenge: q.Get("code_challenge"),
			resource:      q.Get("resource"),
			scopes:        strings.Fields(q.Get("scope")),
		}
		iss := ""
		if e.overrideIss != "" {
			iss = e.overrideIss
		} else if e.advertiseIss {
			iss = e.asServer.URL
		}
		return OAuthAuthorizationResponse{
			Code:  codeVal,
			State: q.Get("state"),
			Iss:   iss,
		}, nil
	}
}

func TestOAuthConfigValidationAndNoSDKTypesExported(t *testing.T) {
	noopAuth := func(context.Context, OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
		return OAuthAuthorizationResponse{}, nil
	}
	validClient := &OAuthClientCredentials{ClientID: "cid"}

	tests := []struct {
		name string
		cfg  OAuthConfig
	}{
		{
			name: "missing authorize callback",
			cfg: OAuthConfig{
				Client:      validClient,
				RedirectURL: "http://127.0.0.1:8080/cb",
			},
		},
		{
			name: "missing registration method",
			cfg: OAuthConfig{
				RedirectURL: "http://127.0.0.1:8080/cb",
				Authorize:   noopAuth,
			},
		},
		{
			name: "missing redirect url",
			cfg: OAuthConfig{
				Client:    validClient,
				Authorize: noopAuth,
			},
		},
		{
			name: "plain http non-loopback redirect url",
			cfg: OAuthConfig{
				Client:      validClient,
				RedirectURL: "http://example.com/cb",
				Authorize:   noopAuth,
			},
		},
		{
			name: "javascript redirect url",
			cfg: OAuthConfig{
				Client:      validClient,
				RedirectURL: "javascript:alert(1)",
				Authorize:   noopAuth,
			},
		},
		{
			name: "root cimd url rejected",
			cfg: OAuthConfig{
				ClientIDMetadataURL: "https://client.example.com/",
				RedirectURL:         "http://127.0.0.1:8080/cb",
				Authorize:           noopAuth,
			},
		},
		{
			name: "http cimd url rejected",
			cfg: OAuthConfig{
				ClientIDMetadataURL: "http://127.0.0.1:8080/client.json",
				RedirectURL:         "http://127.0.0.1:8080/cb",
				Authorize:           noopAuth,
			},
		},
		{
			name: "pre-registered missing client id",
			cfg: OAuthConfig{
				Client:      &OAuthClientCredentials{ClientSecret: "super-secret-value"},
				RedirectURL: "http://127.0.0.1:8080/cb",
				Authorize:   noopAuth,
			},
		},
		{
			name: "pre-registered plain http non-loopback issuer",
			cfg: OAuthConfig{
				Client:      &OAuthClientCredentials{ClientID: "cid", Issuer: "http://auth.example.com"},
				RedirectURL: "http://127.0.0.1:8080/cb",
				Authorize:   noopAuth,
			},
		},
		{
			name: "dcr missing redirect uris",
			cfg: OAuthConfig{
				DynamicRegistration: &OAuthDynamicRegistration{ClientName: "app"},
				Authorize:           noopAuth,
			},
		},
		{
			name: "dcr redirect url mismatch",
			cfg: OAuthConfig{
				DynamicRegistration: &OAuthDynamicRegistration{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}},
				RedirectURL:         "http://127.0.0.1:9001/cb",
				Authorize:           noopAuth,
			},
		},
		{
			name: "dcr unsupported auth method",
			cfg: OAuthConfig{
				DynamicRegistration: &OAuthDynamicRegistration{
					RedirectURIs:            []string{"http://127.0.0.1:9000/cb"},
					TokenEndpointAuthMethod: "private_key_jwt",
				},
				Authorize: noopAuth,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hook, err := NewOAuthHook(tc.cfg)
			if err == nil || hook != nil {
				t.Fatalf("NewOAuthHook = (%v, %v), want error", hook, err)
			}
			if strings.Contains(err.Error(), "super-secret-value") {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}

	// Verify exported Go API in mcp package never references vendor SDK or oauth2 types.
	t.Run("public API exposes zero vendor SDK or oauth2 types", func(t *testing.T) {
		entries, err := os.ReadDir(".")
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		fset := token.NewFileSet()
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, filepath.Clean(entry.Name()), nil, 0)
			if err != nil {
				t.Fatalf("ParseFile %s: %v", entry.Name(), err)
			}
			forbiddenAliases := map[string]bool{}
			for _, imp := range file.Imports {
				path := strings.Trim(imp.Path.Value, `"`)
				if strings.HasPrefix(path, "github.com/modelcontextprotocol/go-sdk") ||
					strings.HasPrefix(path, "golang.org/x/oauth2") {
					alias := filepath.Base(path)
					if imp.Name != nil {
						alias = imp.Name.Name
					}
					forbiddenAliases[alias] = true
				}
			}
			if len(forbiddenAliases) == 0 {
				continue
			}
			checkNode := func(node ast.Node, contextName string) {
				ast.Inspect(node, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if ident, ok := sel.X.(*ast.Ident); ok && forbiddenAliases[ident.Name] {
						t.Errorf("%s: exported symbol %s references forbidden package %s.%s",
							entry.Name(), contextName, ident.Name, sel.Sel.Name)
					}
					return true
				})
			}
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Name.IsExported() && (d.Recv == nil || isExportedRecv(d.Recv)) {
						checkNode(d.Type, d.Name.Name)
					}
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if ok && ts.Name.IsExported() {
							checkNode(ts.Type, ts.Name.Name)
						}
					}
				}
			}
		}
	})
}

func isExportedRecv(recv *ast.FieldList) bool {
	if recv == nil || len(recv.List) == 0 {
		return false
	}
	expr := recv.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	ident, ok := expr.(*ast.Ident)
	return ok && ident.IsExported()
}

func TestOAuthDiscoveryRegistrationPriorityPKCEAndStepUp(t *testing.T) {
	t.Run("CIMD takes priority over pre-registered and DCR", func(t *testing.T) {
		env := newFakeOAuthEnv(t, true)
		env.supportCIMD = true
		env.supportDCR = true

		cimdURL := "https://client.example.com/oauth/client-metadata.json"
		hook, err := NewOAuthHook(OAuthConfig{
			ClientIDMetadataURL: cimdURL,
			Client:              &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			DynamicRegistration: &OAuthDynamicRegistration{RedirectURIs: []string{"http://127.0.0.1:8080/cb"}},
			RedirectURL:         "http://127.0.0.1:8080/cb",
			Authorize:           env.authorizer(),
			HTTPClient:          env.httpClient(),
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name:       "oauth",
			URL:        env.mcpURL(),
			HTTPClient: env.httpClient(),
			Auth:       hook,
		}})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("statuses = %+v, want connected", statuses)
		}

		env.mu.Lock()
		gotClientID := env.lastTokenClientID
		gotDCR := env.dcrCalls
		gotMethod := env.lastAuthParams.Get("code_challenge_method")
		gotResource := env.lastResource
		env.mu.Unlock()

		if gotClientID != cimdURL {
			t.Fatalf("client_id = %q, want CIMD %q", gotClientID, cimdURL)
		}
		if gotDCR != 0 {
			t.Fatalf("dcrCalls = %d, want 0", gotDCR)
		}
		if gotMethod != "S256" {
			t.Fatalf("code_challenge_method = %q, want S256", gotMethod)
		}
		if gotResource != env.mcpURL() {
			t.Fatalf("resource = %q, want %q", gotResource, env.mcpURL())
		}
	})

	t.Run("DCR and 403 insufficient_scope step-up", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		env.supportDCR = true
		env.scopesSupported = []string{"mcp:read"}

		store := &memoryOAuthStore{}
		hook, err := NewOAuthHook(OAuthConfig{
			DynamicRegistration: &OAuthDynamicRegistration{
				ClientName:   "codjent-test",
				RedirectURIs: []string{"http://127.0.0.1:8080/cb"},
			},
			Authorize:           env.authorizer(),
			Store:               store,
			RequestRefreshToken: true,
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "dcr",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("statuses = %+v, want connected", statuses)
		}

		saved := store.current()
		if saved == nil || !strings.HasPrefix(saved.ClientID, "dcr-client-") || saved.RefreshToken == "" {
			t.Fatalf("persisted DCR state = %+v", saved)
		}
		if !slices.Contains(saved.Scopes, "offline_access") {
			t.Fatalf("persisted scopes = %v, want offline_access included", saved.Scopes)
		}

		// Now require mcp:write so the next tool call gets 403 insufficient_scope and steps up once.
		env.mu.Lock()
		env.requireWriteScope = true
		env.mu.Unlock()

		tools, err := client.Tools()
		if err != nil {
			t.Fatalf("Tools: %v", err)
		}
		res, err := findTool(t, tools, "dcr_echo").Execute(context.Background(), tool.Call{
			ID:        "c1",
			Name:      "dcr_echo",
			Arguments: json.RawMessage(`{"text":"stepped up"}`),
		})
		if err != nil {
			t.Fatalf("step-up execute failed: %v", err)
		}
		if res.Text() != "stepped up" {
			t.Fatalf("result = %q, want stepped up", res.Text())
		}
		env.mu.Lock()
		authCalls := env.authCodeCalls
		env.mu.Unlock()
		if authCalls != 2 {
			t.Fatalf("authCodeCalls = %d, want 2 (initial + step-up)", authCalls)
		}
	})
}

func TestOAuthChallengeFailureSingleRetryAndCancellation(t *testing.T) {
	t.Run("authorizer error fails closed without loop", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		var attempts atomic.Int32
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Authorize: func(context.Context, OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
				attempts.Add(1)
				return OAuthAuthorizationResponse{}, errors.New("user declined login with secret=dont-leak")
			},
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "declined",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if len(statuses) != 1 || statuses[0].Status != StatusAuthRequired {
			t.Fatalf("statuses = %+v, want StatusAuthRequired", statuses)
		}
		if !errors.Is(statuses[0].Err, ErrAuthRequired) {
			t.Fatalf("err = %v, want ErrAuthRequired", statuses[0].Err)
		}
		if strings.Contains(statuses[0].Err.Error(), "dont-leak") {
			t.Fatalf("error leaked sensitive text: %v", statuses[0].Err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("authorize attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("cancellation propagates without masking", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		ctx, cancel := context.WithCancel(context.Background())
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Authorize: func(ctx context.Context, _ OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
				cancel()
				return OAuthAuthorizationResponse{}, ctx.Err()
			},
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(ctx, []ServerConfig{{
			Name: "canceled",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if len(statuses) != 1 || !errors.Is(statuses[0].Err, context.Canceled) {
			t.Fatalf("statuses = %+v, want context.Canceled", statuses)
		}
	})
}

func TestOAuthTokenPersistenceSilentRefreshAndRevokedFallback(t *testing.T) {
	t.Run("valid cached token skips interactive auth", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		env.validTokens["cached-valid"] = []string{"mcp:read"}

		store := &memoryOAuthStore{
			state: &OAuthState{
				AccessToken: "cached-valid",
				TokenType:   "Bearer",
				Expiry:      time.Now().Add(time.Hour),
				ClientID:    "pre-client",
				TokenURL:    env.asServer.URL + "/token",
			},
		}
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Store:       store,
			Authorize: func(context.Context, OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
				t.Fatal("Authorize should not be called when cached token is valid")
				return OAuthAuthorizationResponse{}, nil
			},
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "cached",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("Connect = (%+v, %v), want connected", statuses, err)
		}
	})

	t.Run("expired token silently refreshes and persists rotated token", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		env.refreshTokens["valid-refresh-1"] = "pre-client"

		store := &memoryOAuthStore{
			state: &OAuthState{
				AccessToken:             "expired-access",
				TokenType:               "Bearer",
				RefreshToken:            "valid-refresh-1",
				Expiry:                  time.Now().Add(-time.Minute),
				ClientID:                "pre-client",
				ClientSecret:            "pre-secret",
				TokenURL:                env.asServer.URL + "/token",
				TokenEndpointAuthMethod: OAuthTokenAuthPost,
			},
		}
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Store:       store,
			Authorize: func(context.Context, OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
				t.Fatal("Authorize should not be called when refresh succeeds")
				return OAuthAuthorizationResponse{}, nil
			},
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "refreshed",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("Connect = (%+v, %v), want connected", statuses, err)
		}
		if store.saveCount() == 0 {
			t.Fatal("expected refreshed token to be saved")
		}
		saved := store.current()
		if !strings.HasPrefix(saved.AccessToken, "refreshed-access-") || !strings.HasPrefix(saved.RefreshToken, "rotated-refresh-") {
			t.Fatalf("saved state = %+v, want rotated refreshed tokens", saved)
		}
	})

	t.Run("revoked refresh token falls back to interactive authorization", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)

		store := &memoryOAuthStore{
			state: &OAuthState{
				AccessToken:             "expired-access",
				TokenType:               "Bearer",
				RefreshToken:            "revoked-refresh",
				Expiry:                  time.Now().Add(-time.Minute),
				ClientID:                "pre-client",
				ClientSecret:            "pre-secret",
				TokenURL:                env.asServer.URL + "/token",
				TokenEndpointAuthMethod: OAuthTokenAuthPost,
			},
		}
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Store:       store,
			Authorize:   env.authorizer(),
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "fallback",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("Connect = (%+v, %v), want connected", statuses, err)
		}
		env.mu.Lock()
		refreshCalls := env.refreshCalls
		authCalls := env.authCodeCalls
		env.mu.Unlock()
		if refreshCalls != 1 || authCalls != 1 {
			t.Fatalf("refreshCalls=%d authCodeCalls=%d, want 1 and 1", refreshCalls, authCalls)
		}
		saved := store.current()
		if saved == nil || !strings.HasPrefix(saved.AccessToken, "access-tok-") {
			t.Fatalf("saved state = %+v, want newly exchanged access token", saved)
		}
	})
}

func TestOAuthHTTPHardeningDowngradeRedirectSizeCapAndRedaction(t *testing.T) {
	t.Run("non-loopback http request rejected", func(t *testing.T) {
		c := oauthHTTPClient(nil)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://auth.example.com/.well-known/oauth-authorization-server", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := c.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, errOAuthUnsafeEndpoint) {
			t.Fatalf("err = %v, want errOAuthUnsafeEndpoint", err)
		}
	})

	t.Run("https to http downgrade refused", func(t *testing.T) {
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer plain.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/token", http.StatusFound)
		}))
		defer tlsSrv.Close()

		c := oauthHTTPClient(tlsSrv.Client())
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, tlsSrv.URL+"/start", http.NoBody)
		resp, err := c.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, errRedirectScheme) {
			t.Fatalf("err = %v, want errRedirectScheme", err)
		}
	})

	t.Run("cross-origin redirect strips credentials and blocks POST", func(t *testing.T) {
		var sawAuth string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/next", http.StatusTemporaryRedirect)
		}))
		defer source.Close()

		c := oauthHTTPClient(nil)

		// GET strips Authorization header across origins.
		getReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, source.URL+"/meta", http.NoBody)
		getReq.Header.Set("Authorization", "Bearer top-secret")
		resp, err := c.Do(getReq)
		if err != nil {
			t.Fatalf("GET redirect: %v", err)
		}
		_ = resp.Body.Close()
		if sawAuth != "" {
			t.Fatalf("cross-origin GET forwarded Authorization header: %q", sawAuth)
		}

		// POST is refused across origins.
		postReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, source.URL+"/token", strings.NewReader("code=abc"))
		postResp, err := c.Do(postReq)
		if postResp != nil {
			_ = postResp.Body.Close()
		}
		if !errors.Is(err, errRedirectOrigin) {
			t.Fatalf("POST cross-origin redirect err = %v, want errRedirectOrigin", err)
		}
	})

	t.Run("oversized metadata response rejected", func(t *testing.T) {
		big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(strings.Repeat("a", maxOAuthResponseBytes+1024)))
		}))
		defer big.Close()

		c := oauthHTTPClient(nil)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, big.URL+"/meta", http.NoBody)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, err = io.ReadAll(resp.Body)
		if !errors.Is(err, errOAuthResponseTooLarge) {
			t.Fatalf("ReadAll err = %v, want errOAuthResponseTooLarge", err)
		}
	})
}

func TestOAuthScopeFilterAndStateIssuerValidation(t *testing.T) {
	t.Run("scope filter narrows discovered scopes", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Authorize:   env.authorizer(),
			ScopeFilter: func(discovered []string) []string {
				out := make([]string, 0, len(discovered))
				for _, s := range discovered {
					if s != "mcp:drop" {
						out = append(out, s)
					}
				}
				return out
			},
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "scoped",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("Connect = (%+v, %v), want connected", statuses, err)
		}
		env.mu.Lock()
		gotScopes := strings.Fields(env.lastAuthParams.Get("scope"))
		env.mu.Unlock()
		if slices.Contains(gotScopes, "mcp:drop") || !slices.Contains(gotScopes, "mcp:read") {
			t.Fatalf("requested scopes = %v, want mcp:read without mcp:drop", gotScopes)
		}
	})

	t.Run("state mismatch fails closed", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		baseAuth := env.authorizer()
		hook, err := NewOAuthHook(OAuthConfig{
			Client:      &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL: "http://127.0.0.1:8080/cb",
			Authorize: func(ctx context.Context, req OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error) {
				res, err := baseAuth(ctx, req)
				res.State = "tampered-state"
				return res, err
			},
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		client := New()
		t.Cleanup(func() { _ = client.Close() })
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name: "badstate",
			URL:  env.mcpURL(),
			Auth: hook,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusAuthRequired {
			t.Fatalf("Connect = (%+v, %v), want StatusAuthRequired", statuses, err)
		}
	})

	t.Run("issuer mismatch fails closed and AcceptUnadvertisedIss allows matching unadvertised iss", func(t *testing.T) {
		env := newFakeOAuthEnv(t, false)
		env.advertiseIss = false
		env.overrideIss = "https://evil-issuer.example.com"

		hookBad, err := NewOAuthHook(OAuthConfig{
			Client:                &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL:           "http://127.0.0.1:8080/cb",
			Authorize:             env.authorizer(),
			AcceptUnadvertisedIss: true,
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		clientBad := New()
		t.Cleanup(func() { _ = clientBad.Close() })
		statuses, err := clientBad.Connect(context.Background(), []ServerConfig{{
			Name: "badiss",
			URL:  env.mcpURL(),
			Auth: hookBad,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusAuthRequired {
			t.Fatalf("Connect(bad iss) = (%+v, %v), want StatusAuthRequired", statuses, err)
		}

		// Matching unadvertised iss succeeds when AcceptUnadvertisedIss is true.
		env.mu.Lock()
		env.overrideIss = env.asServer.URL
		env.mu.Unlock()

		hookOK, err := NewOAuthHook(OAuthConfig{
			Client:                &OAuthClientCredentials{ClientID: "pre-client", ClientSecret: "pre-secret"},
			RedirectURL:           "http://127.0.0.1:8080/cb",
			Authorize:             env.authorizer(),
			AcceptUnadvertisedIss: true,
		})
		if err != nil {
			t.Fatalf("NewOAuthHook: %v", err)
		}

		clientOK := New()
		t.Cleanup(func() { _ = clientOK.Close() })
		statuses, err = clientOK.Connect(context.Background(), []ServerConfig{{
			Name: "okiss",
			URL:  env.mcpURL(),
			Auth: hookOK,
		}})
		if err != nil || len(statuses) != 1 || statuses[0].Status != StatusConnected {
			t.Fatalf("Connect(ok unadvertised iss) = (%+v, %v), want connected", statuses, err)
		}
	})
}
