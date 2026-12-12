package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const (
	defaultOAuthHTTPTimeout = 30 * time.Second
	maxOAuthResponseBytes   = 1 << 20 // 1 MiB
	maxOAuthRedirects       = 10
)

var (
	errOAuthResponseTooLarge = errors.New("mcp: oauth response exceeds maximum size")
	errOAuthUnsafeEndpoint   = errors.New("mcp: oauth endpoint must use https for non-loopback hosts")
	errOAuthTooManyRedirects = errors.New("mcp: oauth request exceeded redirect limit")
)

// OAuthTokenAuthMethod selects how pre-registered or dynamically registered
// clients authenticate at the OAuth token endpoint.
type OAuthTokenAuthMethod string

// Supported OAuth token endpoint authentication methods.
const (
	OAuthTokenAuthAuto  OAuthTokenAuthMethod = ""
	OAuthTokenAuthBasic OAuthTokenAuthMethod = "client_secret_basic"
	OAuthTokenAuthPost  OAuthTokenAuthMethod = "client_secret_post"
	OAuthTokenAuthNone  OAuthTokenAuthMethod = "none"
)

// OAuthAuthorizationRequest describes an interactive OAuth 2.1 authorization
// URL that the host presents to the user.
type OAuthAuthorizationRequest struct {
	// URL is the complete authorization URL including PKCE S256 challenge,
	// state, scopes, and RFC 8707 resource parameter.
	URL string
}

// OAuthAuthorizationResponse is the callback payload extracted from the
// authorization server's redirect to RedirectURL.
type OAuthAuthorizationResponse struct {
	Code  string
	State string
	Iss   string
}

// OAuthAuthorizer performs host-side user interaction (for example, opening a
// browser or emitting an ACP URL elicitation) and returns the authorization
// response delivered to RedirectURL.
type OAuthAuthorizer func(ctx context.Context, req OAuthAuthorizationRequest) (OAuthAuthorizationResponse, error)

// OAuthClientCredentials configures a pre-registered OAuth 2.1 client.
type OAuthClientCredentials struct {
	ClientID     string
	ClientSecret string
	// Issuer optionally binds these credentials to a specific authorization
	// server issuer URL.
	Issuer string
}

// OAuthDynamicRegistration configures RFC 7591 Dynamic Client Registration.
type OAuthDynamicRegistration struct {
	ClientName              string
	ClientURI               string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	Scope                   string
	TokenEndpointAuthMethod OAuthTokenAuthMethod
}

// OAuthState is the serializable persisted OAuth 2.1 state for one server,
// carrying tokens and token-endpoint metadata required for silent reuse and
// refresh across process restarts. Implementations must treat all values as
// write-only secrets.
type OAuthState struct {
	AccessToken             string               `json:"access_token,omitempty"`
	TokenType               string               `json:"token_type,omitempty"`
	RefreshToken            string               `json:"refresh_token,omitempty"`
	Expiry                  time.Time            `json:"expiry,omitempty"`
	ClientID                string               `json:"client_id,omitempty"`
	ClientSecret            string               `json:"client_secret,omitempty"`
	TokenURL                string               `json:"token_url,omitempty"`
	AuthURL                 string               `json:"auth_url,omitempty"`
	TokenEndpointAuthMethod OAuthTokenAuthMethod `json:"token_endpoint_auth_method,omitempty"`
	Scopes                  []string             `json:"scopes,omitempty"`
	Issuer                  string               `json:"issuer,omitempty"`
}

// OAuthStateStore persists and loads OAuth 2.1 tokens and dynamic client
// credentials for one server. Implementations must treat stored values as
// write-only secrets.
type OAuthStateStore interface {
	Load(ctx context.Context) (*OAuthState, error)
	Save(ctx context.Context, state OAuthState) error
}

// OAuthConfig configures an SDK-free OAuth 2.1 AuthHook for a Streamable HTTP
// MCP server.
type OAuthConfig struct {
	// Client registration methods, attempted in MCP spec priority order:
	// 1. ClientIDMetadataURL (CIMD: non-root HTTPS URL)
	// 2. Client (pre-registered credentials)
	// 3. DynamicRegistration (RFC 7591 DCR)
	// At least one method must be configured.
	ClientIDMetadataURL string
	Client              *OAuthClientCredentials
	DynamicRegistration *OAuthDynamicRegistration

	// RedirectURL is the callback URL registered with the authorization server.
	// Required unless DynamicRegistration.RedirectURIs is non-empty, in which
	// case the first entry is used.
	RedirectURL string

	// Authorize performs interactive user authorization. Required.
	Authorize OAuthAuthorizer

	// Store optionally loads and saves OAuth tokens and client metadata for
	// silent reuse and refresh across connections.
	Store OAuthStateStore

	// ScopeFilter optionally narrows, extends, or reorders discovered scopes
	// before authorization.
	ScopeFilter func(discovered []string) []string

	// RequestRefreshToken requests offline_access when advertised by the
	// authorization server.
	RequestRefreshToken bool

	// AcceptUnadvertisedIss accepts a matching RFC 9207 iss parameter even when
	// the authorization server omits authorization_response_iss_parameter_supported.
	AcceptUnadvertisedIss bool

	// HTTPClient optionally overrides the base HTTP client used for OAuth
	// metadata discovery, registration, token exchange, and refresh. The
	// adapter wraps its transport and redirect policy to enforce HTTPS,
	// redirect safety, timeouts, and response-size caps.
	HTTPClient *http.Client
}

type oauthHook struct {
	cfg        OAuthConfig
	httpClient *http.Client
	store      OAuthStateStore

	mu       sync.Mutex
	loaded   bool
	cachedTS oauth2.TokenSource
	handler  *sdkauth.AuthorizationCodeHandler
}

// NewOAuthHook validates cfg and returns an AuthHook implementing MCP OAuth 2.1
// without exposing vendor SDK or third-party OAuth types.
func NewOAuthHook(cfg OAuthConfig) (AuthHook, error) {
	normalized, err := validateOAuthConfig(cfg)
	if err != nil {
		return nil, err
	}

	safeClient := oauthHTTPClient(normalized.HTTPClient)
	h := &oauthHook{
		cfg:        normalized,
		httpClient: safeClient,
		store:      normalized.Store,
	}

	handler, err := h.buildSDKHandler(nil)
	if err != nil {
		return nil, err
	}
	h.handler = handler
	return h, nil
}

func validateOAuthConfig(cfg OAuthConfig) (OAuthConfig, error) {
	cfg.ClientIDMetadataURL = strings.TrimSpace(cfg.ClientIDMetadataURL)
	cfg.RedirectURL = strings.TrimSpace(cfg.RedirectURL)

	if cfg.Authorize == nil {
		return OAuthConfig{}, errors.New("mcp: oauth Authorize callback is required")
	}
	if cfg.ClientIDMetadataURL == "" && cfg.Client == nil && cfg.DynamicRegistration == nil {
		return OAuthConfig{}, errors.New("mcp: oauth requires at least one client registration method")
	}

	if cfg.ClientIDMetadataURL != "" {
		if err := validateCIMDURL(cfg.ClientIDMetadataURL); err != nil {
			return OAuthConfig{}, err
		}
	}

	if cfg.Client != nil {
		creds := *cfg.Client
		creds.ClientID = strings.TrimSpace(creds.ClientID)
		creds.Issuer = strings.TrimSpace(creds.Issuer)
		if creds.ClientID == "" {
			return OAuthConfig{}, errors.New("mcp: oauth pre-registered ClientID is required")
		}
		if creds.Issuer != "" {
			if err := validateOAuthEndpointURL(creds.Issuer, "issuer"); err != nil {
				return OAuthConfig{}, err
			}
		}
		cfg.Client = &creds
	}

	if cfg.DynamicRegistration != nil {
		dcr := *cfg.DynamicRegistration
		dcr.ClientName = strings.TrimSpace(dcr.ClientName)
		dcr.ClientURI = strings.TrimSpace(dcr.ClientURI)
		dcr.Scope = strings.TrimSpace(dcr.Scope)
		dcr.RedirectURIs = slices.Clone(dcr.RedirectURIs)
		dcr.GrantTypes = slices.Clone(dcr.GrantTypes)
		dcr.ResponseTypes = slices.Clone(dcr.ResponseTypes)

		if len(dcr.RedirectURIs) == 0 && cfg.RedirectURL != "" {
			dcr.RedirectURIs = []string{cfg.RedirectURL}
		}
		if len(dcr.RedirectURIs) == 0 {
			return OAuthConfig{}, errors.New("mcp: oauth dynamic registration requires at least one redirect URI")
		}
		for i, raw := range dcr.RedirectURIs {
			raw = strings.TrimSpace(raw)
			if err := validateRedirectURL(raw); err != nil {
				return OAuthConfig{}, fmt.Errorf("mcp: oauth dynamic registration redirect URI %d: %w", i, err)
			}
			dcr.RedirectURIs[i] = raw
		}
		if dcr.ClientURI != "" {
			if err := validateOAuthEndpointURL(dcr.ClientURI, "client_uri"); err != nil {
				return OAuthConfig{}, err
			}
		}
		if err := validateTokenAuthMethod(dcr.TokenEndpointAuthMethod); err != nil {
			return OAuthConfig{}, err
		}
		if cfg.RedirectURL == "" {
			cfg.RedirectURL = dcr.RedirectURIs[0]
		} else if !slices.Contains(dcr.RedirectURIs, cfg.RedirectURL) {
			return OAuthConfig{}, errors.New("mcp: oauth RedirectURL must be included in DynamicRegistration.RedirectURIs")
		}
		if cfg.RequestRefreshToken && len(dcr.GrantTypes) == 0 {
			dcr.GrantTypes = []string{"authorization_code", "refresh_token"}
		}
		cfg.DynamicRegistration = &dcr
	}

	if cfg.RedirectURL == "" {
		return OAuthConfig{}, errors.New("mcp: oauth RedirectURL is required")
	}
	if err := validateRedirectURL(cfg.RedirectURL); err != nil {
		return OAuthConfig{}, fmt.Errorf("mcp: oauth RedirectURL: %w", err)
	}
	return cfg, nil
}

func validateCIMDURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return errors.New("mcp: oauth ClientIDMetadataURL must be a valid URL")
	}
	if parsed.Scheme != "https" || parsed.Path == "" || parsed.Path == "/" {
		return errors.New("mcp: oauth ClientIDMetadataURL must be a non-root https URL")
	}
	if parsed.User != nil {
		return errors.New("mcp: oauth ClientIDMetadataURL must not contain credentials")
	}
	return nil
}

func validateOAuthEndpointURL(raw, field string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("mcp: oauth %s must be a valid absolute URL", field)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return fmt.Errorf("mcp: oauth %s must use https for non-loopback hosts", field)
		}
	default:
		return fmt.Errorf("mcp: oauth %s must use http or https", field)
	}
	if parsed.User != nil {
		return fmt.Errorf("mcp: oauth %s must not contain credentials", field)
	}
	return nil
}

func validateRedirectURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		return errors.New("must be a valid absolute URL")
	}
	if parsed.User != nil {
		return errors.New("must not contain credentials")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		if parsed.Host == "" {
			return errors.New("https redirect URL must include a host")
		}
	case "http":
		if parsed.Host == "" || !isLoopbackHost(parsed.Hostname()) {
			return errors.New("http redirect URL is allowed only for loopback hosts")
		}
	case "javascript", "data", "file", "vbscript":
		return fmt.Errorf("unsupported redirect URL scheme %q", parsed.Scheme)
	}
	return nil
}

func validateTokenAuthMethod(method OAuthTokenAuthMethod) error {
	switch method {
	case OAuthTokenAuthAuto, OAuthTokenAuthBasic, OAuthTokenAuthPost, OAuthTokenAuthNone:
		return nil
	default:
		return fmt.Errorf("mcp: unsupported oauth token auth method %q", method)
	}
}

func (h *oauthHook) buildSDKHandler(initialTS oauth2.TokenSource) (*sdkauth.AuthorizationCodeHandler, error) {
	sdkCfg := &sdkauth.AuthorizationCodeHandlerConfig{
		RedirectURL:           h.cfg.RedirectURL,
		ScopeFilter:           h.cfg.ScopeFilter,
		RequestRefreshToken:   h.cfg.RequestRefreshToken,
		AcceptUnadvertisedIss: h.cfg.AcceptUnadvertisedIss,
		Client:                h.httpClient,
		InitialTokenSource:    initialTS,
		AuthorizationCodeFetcher: func(ctx context.Context, args *sdkauth.AuthorizationArgs) (*sdkauth.AuthorizationResult, error) {
			if args == nil || strings.TrimSpace(args.URL) == "" {
				return nil, errors.New("mcp: oauth authorization URL is empty")
			}
			res, err := h.cfg.Authorize(ctx, OAuthAuthorizationRequest{URL: args.URL})
			if err != nil {
				return nil, err
			}
			return &sdkauth.AuthorizationResult{
				Code:  res.Code,
				State: res.State,
				Iss:   res.Iss,
			}, nil
		},
		NewTokenSource: func(refreshCtx context.Context, cfg *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
			return h.newPersistingTokenSource(refreshCtx, cfg, tok)
		},
	}

	if h.cfg.ClientIDMetadataURL != "" {
		sdkCfg.ClientIDMetadataDocumentConfig = &sdkauth.ClientIDMetadataDocumentConfig{
			URL: h.cfg.ClientIDMetadataURL,
		}
	}
	if h.cfg.Client != nil {
		creds := &oauthex.ClientCredentials{
			ClientID: h.cfg.Client.ClientID,
			Issuer:   h.cfg.Client.Issuer,
		}
		if h.cfg.Client.ClientSecret != "" {
			creds.ClientSecretAuth = &oauthex.ClientSecretAuth{
				ClientSecret: h.cfg.Client.ClientSecret,
			}
		}
		sdkCfg.PreregisteredClient = creds
	}
	if h.cfg.DynamicRegistration != nil {
		dcr := h.cfg.DynamicRegistration
		sdkCfg.DynamicClientRegistrationConfig = &sdkauth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				RedirectURIs:            slices.Clone(dcr.RedirectURIs),
				TokenEndpointAuthMethod: string(dcr.TokenEndpointAuthMethod),
				GrantTypes:              slices.Clone(dcr.GrantTypes),
				ResponseTypes:           slices.Clone(dcr.ResponseTypes),
				ClientName:              dcr.ClientName,
				ClientURI:               dcr.ClientURI,
				Scope:                   dcr.Scope,
			},
		}
	}

	handler, err := sdkauth.NewAuthorizationCodeHandler(sdkCfg)
	if err != nil {
		return nil, fmt.Errorf("mcp: oauth configuration: %s", sanitizeOAuthErrorText(err))
	}
	return handler, nil
}

// Apply attaches a valid OAuth bearer token if available. If a persisted
// refresh token fails (for example, after revocation), Apply clears the stale
// token source and leaves the request unauthenticated so the server's 401
// challenge triggers interactive re-authorization.
func (h *oauthHook) Apply(ctx context.Context, req *http.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	ts, err := h.currentTokenSource(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	if ts == nil {
		return nil
	}

	tok, err := ts.Token()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Refresh failed (e.g. revoked or expired refresh token): drop the
		// cached token source so the unauthenticated request elicits a 401 and
		// Challenge runs interactive OAuth.
		h.clearCachedTokenSource(ts)
		return nil
	}
	if tok == nil || tok.AccessToken == "" {
		return nil
	}
	tok.SetAuthHeader(req)
	return nil
}

// Challenge runs the MCP OAuth 2.1 authorization code flow in response to an
// HTTP 401 or 403 challenge.
func (h *oauthHook) Challenge(ctx context.Context, req *http.Request, resp *http.Response) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	h.mu.Lock()
	handler := h.handler
	h.mu.Unlock()

	if err := handler.Authorize(ctx, req, resp); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrAuthRequired
	}

	// Sync cached token source with the handler's newly exchanged token source.
	if ts, err := handler.TokenSource(ctx); err == nil && ts != nil {
		h.mu.Lock()
		h.cachedTS = ts
		h.loaded = true
		h.mu.Unlock()
	}
	return nil
}

func (h *oauthHook) currentTokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	h.mu.Lock()
	if h.cachedTS != nil {
		ts := h.cachedTS
		h.mu.Unlock()
		return ts, nil
	}
	alreadyLoaded := h.loaded
	store := h.store
	handler := h.handler
	h.mu.Unlock()

	if !alreadyLoaded && store != nil {
		state, err := store.Load(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Treat storage load errors as cache miss so interactive auth can recover.
			h.mu.Lock()
			h.loaded = true
			h.mu.Unlock()
		} else {
			ts := h.tokenSourceFromState(state)
			h.mu.Lock()
			h.loaded = true
			if h.cachedTS == nil && ts != nil {
				h.cachedTS = ts
			}
			out := h.cachedTS
			h.mu.Unlock()
			if out != nil {
				return out, nil
			}
		}
	}

	ts, err := handler.TokenSource(ctx)
	if err != nil || ts == nil {
		return nil, err
	}
	h.mu.Lock()
	if h.cachedTS == nil {
		h.cachedTS = ts
	}
	out := h.cachedTS
	h.mu.Unlock()
	return out, nil
}

func (h *oauthHook) clearCachedTokenSource(stale oauth2.TokenSource) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cachedTS == stale {
		h.cachedTS = nil
	}
	if rebuilt, err := h.buildSDKHandler(nil); err == nil {
		h.handler = rebuilt
	}
}

func (h *oauthHook) tokenSourceFromState(state *OAuthState) oauth2.TokenSource {
	if state == nil {
		return nil
	}
	if state.AccessToken == "" && state.RefreshToken == "" {
		return nil
	}
	tok := &oauth2.Token{
		AccessToken:  state.AccessToken,
		TokenType:    state.TokenType,
		RefreshToken: state.RefreshToken,
		Expiry:       state.Expiry,
	}
	if tok.TokenType == "" {
		tok.TokenType = "Bearer"
	}

	// If the token is still valid and no refresh metadata is present, reuse it
	// directly until expiry.
	if state.TokenURL == "" || state.ClientID == "" {
		if tok.Valid() {
			return oauth2.StaticTokenSource(tok)
		}
		return nil
	}
	if err := validateOAuthEndpointURL(state.TokenURL, "token_url"); err != nil {
		if tok.Valid() {
			return oauth2.StaticTokenSource(tok)
		}
		return nil
	}

	o2cfg := &oauth2.Config{
		ClientID:     state.ClientID,
		ClientSecret: state.ClientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:   state.AuthURL,
			TokenURL:  state.TokenURL,
			AuthStyle: tokenAuthMethodToStyle(state.TokenEndpointAuthMethod),
		},
		RedirectURL: h.cfg.RedirectURL,
		Scopes:      slices.Clone(state.Scopes),
	}
	refreshCtx := context.WithValue(context.Background(), oauth2.HTTPClient, h.httpClient)
	base := o2cfg.TokenSource(refreshCtx, tok)
	return &persistingTokenSource{
		base:   base,
		store:  h.store,
		cfg:    o2cfg,
		issuer: state.Issuer,
		last:   *tok,
	}
}

func (h *oauthHook) newPersistingTokenSource(refreshCtx context.Context, cfg *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
	if tok == nil {
		return nil, errors.New("mcp: oauth token exchange returned nil token")
	}
	base := cfg.TokenSource(refreshCtx, tok)
	pts := &persistingTokenSource{
		base:  base,
		store: h.store,
		cfg:   cfg,
		last:  *tok,
	}
	if h.store != nil {
		if err := h.store.Save(context.Background(), oauthStateFromConfig(cfg, tok, "")); err != nil {
			return nil, fmt.Errorf("mcp: save oauth state: %w", err)
		}
	}
	return pts, nil
}

type persistingTokenSource struct {
	mu     sync.Mutex
	base   oauth2.TokenSource
	store  OAuthStateStore
	cfg    *oauth2.Config
	issuer string
	last   oauth2.Token
}

func (p *persistingTokenSource) Token() (*oauth2.Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	tok, err := p.base.Token()
	if err != nil {
		return nil, err
	}
	if tok != nil && p.store != nil && tokenChanged(p.last, *tok) {
		p.last = *tok
		if saveErr := p.store.Save(context.Background(), oauthStateFromConfig(p.cfg, tok, p.issuer)); saveErr != nil {
			return nil, saveErr
		}
	}
	return tok, nil
}

func tokenChanged(prev, next oauth2.Token) bool {
	return prev.AccessToken != next.AccessToken ||
		prev.RefreshToken != next.RefreshToken ||
		prev.TokenType != next.TokenType ||
		!prev.Expiry.Equal(next.Expiry)
}

func oauthStateFromConfig(cfg *oauth2.Config, tok *oauth2.Token, issuer string) OAuthState {
	state := OAuthState{
		Issuer: issuer,
	}
	if tok != nil {
		state.AccessToken = tok.AccessToken
		state.TokenType = tok.TokenType
		state.RefreshToken = tok.RefreshToken
		state.Expiry = tok.Expiry
	}
	if cfg != nil {
		state.ClientID = cfg.ClientID
		state.ClientSecret = cfg.ClientSecret
		state.TokenURL = cfg.Endpoint.TokenURL
		state.AuthURL = cfg.Endpoint.AuthURL
		state.TokenEndpointAuthMethod = styleToTokenAuthMethod(cfg.Endpoint.AuthStyle)
		state.Scopes = slices.Clone(cfg.Scopes)
	}
	return state
}

func tokenAuthMethodToStyle(method OAuthTokenAuthMethod) oauth2.AuthStyle {
	switch method {
	case OAuthTokenAuthBasic:
		return oauth2.AuthStyleInHeader
	case OAuthTokenAuthPost, OAuthTokenAuthNone:
		return oauth2.AuthStyleInParams
	default:
		return oauth2.AuthStyleAutoDetect
	}
}

func styleToTokenAuthMethod(style oauth2.AuthStyle) OAuthTokenAuthMethod {
	switch style {
	case oauth2.AuthStyleInHeader:
		return OAuthTokenAuthBasic
	case oauth2.AuthStyleInParams:
		return OAuthTokenAuthPost
	default:
		return OAuthTokenAuthAuto
	}
}

// oauthHTTPClient wraps base (or http.DefaultClient) to enforce HTTPS on
// non-loopback hosts, prevent HTTPS-to-HTTP downgrades and cross-origin
// credential forwarding on redirects, cap response sizes, and ensure bounded
// request timeouts.
func oauthHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	client := *base
	if client.Timeout <= 0 {
		client.Timeout = defaultOAuthHTTPTimeout
	}
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = &oauthHTTPTransport{next: transport}

	prevCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxOAuthRedirects {
			return errOAuthTooManyRedirects
		}
		if len(via) > 0 {
			origin := via[0].URL
			if err := validateOAuthRedirect(origin, req); err != nil {
				return err
			}
		}
		if prevCheckRedirect != nil {
			return prevCheckRedirect(req, via)
		}
		return nil
	}
	return &client
}

func validateOAuthRedirect(origin *url.URL, next *http.Request) error {
	if next == nil || next.URL == nil {
		return errOAuthUnsafeEndpoint
	}
	if err := validateOAuthRequestURL(next.URL); err != nil {
		return err
	}
	if origin != nil && strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(next.URL.Scheme, "https") {
		return errRedirectScheme
	}
	if origin != nil && (!strings.EqualFold(origin.Scheme, next.URL.Scheme) || !strings.EqualFold(origin.Host, next.URL.Host)) {
		// Strip credential headers before forwarding across origins, and refuse
		// non-GET/HEAD redirects that would forward token-exchange bodies or
		// secrets to another origin.
		stripCredentials(next, nil)
		if next.Method != http.MethodGet && next.Method != http.MethodHead {
			return errRedirectOrigin
		}
	}
	return nil
}

func validateOAuthRequestURL(u *url.URL) error {
	if u == nil || u.Scheme == "" || u.Host == "" {
		return errOAuthUnsafeEndpoint
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return errOAuthUnsafeEndpoint
	default:
		return errOAuthUnsafeEndpoint
	}
}

type oauthHTTPTransport struct {
	next http.RoundTripper
}

func (t *oauthHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errOAuthUnsafeEndpoint
	}
	if err := validateOAuthRequestURL(req.URL); err != nil {
		return nil, err
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, redactURLError(err, req.URL.String())
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &boundedReadCloser{
			rc:    resp.Body,
			limit: maxOAuthResponseBytes,
		}
	}
	return resp, nil
}

type boundedReadCloser struct {
	rc    io.ReadCloser
	read  int64
	limit int64
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if b.read > b.limit {
		return 0, errOAuthResponseTooLarge
	}
	remaining := b.limit - b.read + 1
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		return 0, errOAuthResponseTooLarge
	}
	return n, err
}

func (b *boundedReadCloser) Close() error {
	return b.rc.Close()
}

// sanitizeOAuthErrorText removes any URL credentials/query parameters from
// validation error messages before returning them to callers.
func sanitizeOAuthErrorText(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	for _, field := range strings.Fields(text) {
		trimmed := strings.Trim(field, `"'(),;`)
		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			if redacted, changed := redactURLText(text, trimmed); changed {
				text = redacted
			}
		}
	}
	return text
}
