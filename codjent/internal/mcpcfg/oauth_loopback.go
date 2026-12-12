package mcpcfg

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ijaidev/gojent/mcp"
)

// DefaultOAuthTimeout bounds an interactive loopback OAuth 2.1 browser flow.
const DefaultOAuthTimeout = 2 * time.Minute

// StoreAdapter adapts a Store and canonical OAuth key to mcp.OAuthStateStore.
type StoreAdapter struct {
	store Store
	key   string
}

// NewStoreAdapter creates an mcp.OAuthStateStore backed by store.
func NewStoreAdapter(store Store, key string) mcp.OAuthStateStore {
	if store == nil || strings.TrimSpace(key) == "" {
		return nil
	}
	return &StoreAdapter{store: store, key: key}
}

// Load implements mcp.OAuthStateStore.
func (a *StoreAdapter) Load(ctx context.Context) (*mcp.OAuthState, error) {
	return a.store.LoadMCPOAuthState(ctx, a.key)
}

// Save implements mcp.OAuthStateStore.
func (a *StoreAdapter) Save(ctx context.Context, state mcp.OAuthState) error {
	return a.store.SaveMCPOAuthState(ctx, a.key, state)
}

// LoopbackServer manages an ephemeral 127.0.0.1 HTTP callback listener for
// interactive OAuth 2.1 authorization code flows.
type LoopbackServer struct {
	listener net.Listener
	server   *http.Server
	url      string

	resultCh chan loopbackResult
	once     sync.Once
	closeErr error
}

type loopbackResult struct {
	resp mcp.OAuthAuthorizationResponse
	err  error
}

// StartLoopbackServer binds an ephemeral loopback TCP listener on 127.0.0.1
// serving /callback and returns a running LoopbackServer. Callers must call
// Close when done.
func StartLoopbackServer() (*LoopbackServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("mcpcfg: bind oauth loopback listener: %w", err)
	}
	ls := &LoopbackServer{
		listener: ln,
		url:      "http://" + ln.Addr().String() + "/callback",
		resultCh: make(chan loopbackResult, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", ls.handleCallback)
	ls.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if serveErr := ls.server.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			ls.deliver(loopbackResult{err: serveErr})
		}
	}()
	return ls, nil
}

// RedirectURL returns the ephemeral loopback callback URL.
func (l *LoopbackServer) RedirectURL() string {
	if l == nil {
		return ""
	}
	return l.url
}

func (l *LoopbackServer) handleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Authorization failed. You may close this window."))
		l.deliver(loopbackResult{err: fmt.Errorf("mcpcfg: oauth authorization denied (%s)", errCode)})
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	state := strings.TrimSpace(q.Get("state"))
	iss := strings.TrimSpace(q.Get("iss"))
	if code == "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Missing authorization code. You may close this window."))
		l.deliver(loopbackResult{err: errors.New("mcpcfg: oauth callback missing code")})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Authorization complete. You may close this window and return to Codjent."))
	l.deliver(loopbackResult{
		resp: mcp.OAuthAuthorizationResponse{
			Code:  code,
			State: state,
			Iss:   iss,
		},
	})
}

func (l *LoopbackServer) deliver(res loopbackResult) {
	select {
	case l.resultCh <- res:
	default:
	}
}

// Wait blocks until the loopback callback receives a response, ctx is canceled,
// or timeout elapses.
func (l *LoopbackServer) Wait(ctx context.Context, timeout time.Duration) (mcp.OAuthAuthorizationResponse, error) {
	if timeout <= 0 {
		timeout = DefaultOAuthTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case res := <-l.resultCh:
		return res.resp, res.err
	case <-waitCtx.Done():
		return mcp.OAuthAuthorizationResponse{}, waitCtx.Err()
	}
}

// Close shuts down the HTTP server and closes the loopback listener.
func (l *LoopbackServer) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := l.server.Shutdown(shutdownCtx)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		l.closeErr = err
	})
	return l.closeErr
}

// BuildOAuthHook builds an SDK-free mcp.AuthHook for one HTTP MCP server using
// SQLite token persistence and an optional interactive present callback.
//
// When present is non-nil, calling Authorize starts a short-lived loopback
// callback listener, presents the authorization URL via present(ctx, authURL),
// waits for the callback within timeout, and always closes the listener on
// return. When present is nil, persisted/refreshable tokens are still reused
// silently, while interactive challenges fail closed with mcp.ErrAuthRequired.
func BuildOAuthHook(
	store Store,
	cfg ServerConfig,
	timeout time.Duration,
	httpClient *http.Client,
	present func(ctx context.Context, authURL string) error,
) (mcp.AuthHook, error) {
	if cfg.Type != TransportHTTP || strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("mcpcfg: oauth hook requires an http server with url")
	}

	// If an interactive flow is supported, start a lazy loopback listener only
	// when Authorize is invoked; use a deterministic loopback redirect URI when
	// non-interactive (only needed to satisfy config validation so cached tokens
	// and silent refresh still work without ever opening a socket!).
	if present == nil {
		return newHookForRedirect(store, cfg, "http://127.0.0.1:0/callback", httpClient,
			func(context.Context, mcp.OAuthAuthorizationRequest) (mcp.OAuthAuthorizationResponse, error) {
				return mcp.OAuthAuthorizationResponse{}, mcp.ErrAuthRequired
			})
	}

	return &lazyLoopbackAuthHook{
		store:      store,
		cfg:        cfg,
		timeout:    timeout,
		httpClient: httpClient,
		present:    present,
	}, nil
}

// lazyLoopbackAuthHook reuses cached/refreshable tokens with zero listening
// sockets until an interactive 401/403 challenge actually occurs, at which
// point it opens an ephemeral 127.0.0.1 loopback listener solely for the
// duration of that challenge and closes it immediately on return.
type lazyLoopbackAuthHook struct {
	store      Store
	cfg        ServerConfig
	timeout    time.Duration
	httpClient *http.Client
	present    func(ctx context.Context, authURL string) error

	mu          sync.Mutex
	passiveHook mcp.AuthHook
}

func (h *lazyLoopbackAuthHook) ensurePassive() (mcp.AuthHook, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.passiveHook != nil {
		return h.passiveHook, nil
	}
	hook, err := newHookForRedirect(h.store, h.cfg, "http://127.0.0.1:0/callback", h.httpClient,
		func(context.Context, mcp.OAuthAuthorizationRequest) (mcp.OAuthAuthorizationResponse, error) {
			return mcp.OAuthAuthorizationResponse{}, mcp.ErrAuthRequired
		})
	if err != nil {
		return nil, err
	}
	h.passiveHook = hook
	return hook, nil
}

func (h *lazyLoopbackAuthHook) Apply(ctx context.Context, req *http.Request) error {
	hook, err := h.ensurePassive()
	if err != nil {
		return err
	}
	return hook.Apply(ctx, req)
}

func (h *lazyLoopbackAuthHook) Challenge(ctx context.Context, req *http.Request, resp *http.Response) error {
	loopback, err := StartLoopbackServer()
	if err != nil {
		return err
	}
	defer func() { _ = loopback.Close() }()

	interactiveHook, err := newHookForRedirect(h.store, h.cfg, loopback.RedirectURL(), h.httpClient,
		func(authCtx context.Context, authReq mcp.OAuthAuthorizationRequest) (mcp.OAuthAuthorizationResponse, error) {
			presentErr := make(chan error, 1)
			go func() {
				presentErr <- h.present(authCtx, authReq.URL)
			}()

			timeout := h.timeout
			if timeout <= 0 {
				timeout = DefaultOAuthTimeout
			}
			waitCtx, cancel := context.WithTimeout(authCtx, timeout)
			defer cancel()

			for {
				select {
				case res := <-loopback.resultCh:
					return res.resp, res.err
				case err := <-presentErr:
					if err != nil {
						return mcp.OAuthAuthorizationResponse{}, err
					}
					// Presentation accepted (e.g. browser opened or ACP URL
					// elicitation accepted); continue waiting for loopback callback.
					presentErr = nil
				case <-waitCtx.Done():
					return mcp.OAuthAuthorizationResponse{}, waitCtx.Err()
				}
			}
		})
	if err != nil {
		return err
	}

	if err := interactiveHook.Challenge(ctx, req, resp); err != nil {
		return err
	}

	// Replace passiveHook with interactiveHook so the newly exchanged token
	// source is immediately used by the transport retry and subsequent calls.
	h.mu.Lock()
	h.passiveHook = interactiveHook
	h.mu.Unlock()
	return nil
}

func newHookForRedirect(
	store Store,
	cfg ServerConfig,
	redirectURL string,
	httpClient *http.Client,
	authorizer mcp.OAuthAuthorizer,
) (mcp.AuthHook, error) {
	oauthCfg := mcp.OAuthConfig{
		RedirectURL:         redirectURL,
		Authorize:           authorizer,
		Store:               NewStoreAdapter(store, OAuthKey(cfg.Name, cfg.URL)),
		RequestRefreshToken: true,
		HTTPClient:          httpClient,
		DynamicRegistration: &mcp.OAuthDynamicRegistration{
			ClientName:   "Codjent",
			RedirectURIs: []string{redirectURL},
			GrantTypes:   []string{"authorization_code", "refresh_token"},
		},
	}
	if cfg.OAuth != nil {
		oauthCfg.ClientIDMetadataURL = cfg.OAuth.ClientIDMetadataURL
		oauthCfg.AcceptUnadvertisedIss = cfg.OAuth.AcceptUnadvertisedIss
		if cfg.OAuth.ClientID != "" {
			oauthCfg.Client = &mcp.OAuthClientCredentials{
				ClientID:     cfg.OAuth.ClientID,
				ClientSecret: cfg.OAuth.ClientSecret,
			}
		}
		if len(cfg.OAuth.Scopes) > 0 {
			wanted := append([]string(nil), cfg.OAuth.Scopes...)
			oauthCfg.DynamicRegistration.Scope = strings.Join(wanted, " ")
			oauthCfg.ScopeFilter = func([]string) []string {
				return append([]string(nil), wanted...)
			}
		}
	}
	return mcp.NewOAuthHook(oauthCfg)
}

// LoginServer runs an interactive OAuth 2.1 login against one HTTP MCP server
// and persists the resulting tokens and client credentials in store.
func LoginServer(
	ctx context.Context,
	store Store,
	cfg ServerConfig,
	timeout time.Duration,
	httpClient *http.Client,
	present func(ctx context.Context, authURL string) error,
) error {
	if cfg.Type != TransportHTTP || strings.TrimSpace(cfg.URL) == "" {
		return errors.New("mcpcfg: oauth login requires an http MCP server")
	}
	hook, err := BuildOAuthHook(store, cfg, timeout, httpClient, present)
	if err != nil {
		return err
	}
	client := mcp.New(mcp.WithElicitationModes())
	defer func() { _ = client.Close() }()

	statuses, err := client.Connect(ctx, []mcp.ServerConfig{{
		Name:       cfg.Name,
		URL:        cfg.URL,
		Headers:    cfg.Headers,
		HTTPClient: httpClient,
		Auth:       hook,
	}})
	if err != nil {
		return fmt.Errorf("mcpcfg: connect %q for oauth login: %w", cfg.Name, err)
	}
	if len(statuses) == 0 {
		return fmt.Errorf("mcpcfg: oauth login for %q returned no status", cfg.Name)
	}
	switch statuses[0].Status {
	case mcp.StatusConnected:
		return nil
	case mcp.StatusAuthRequired:
		return mcp.ErrAuthRequired
	default:
		return fmt.Errorf("mcpcfg: oauth login for %q failed (%s)", cfg.Name, statuses[0].Status)
	}
}
