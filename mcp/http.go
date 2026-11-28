package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// AuthHook supplies credentials for a Streamable HTTP MCP server and handles
// its authentication challenges.
//
// Apply runs before every request to the configured endpoint, including the
// retry after a challenge. It may set headers on req. The adapter never logs
// request headers or includes them in errors.
//
// Challenge runs when the server answers 401 Unauthorized or 403 Forbidden.
// The request body has already been read and the response body is closed, so
// only the request headers and the response status and headers are usable. A
// nil return retries the original request once with freshly applied
// credentials. Any other return reports the server as auth-required.
//
// An SDK OAuth handler can sit behind a hook: Apply installs the current token
// and Challenge refreshes it.
type AuthHook interface {
	Apply(ctx context.Context, req *http.Request) error
	Challenge(ctx context.Context, req *http.Request, resp *http.Response) error
}

var (
	// ErrAuthRequired reports that a server rejected a request and no usable
	// credentials were available.
	ErrAuthRequired = errors.New("mcp: authentication required")

	// errRedirectScheme reports a redirect or request that changed the URL
	// scheme. Credentials are never applied across a scheme change, and an
	// HTTPS-to-HTTP downgrade is refused before the request is sent.
	errRedirectScheme = errors.New("refused a request with a different url scheme")

	// errInsecureTarget reports a plain-HTTP request to a host that is not
	// loopback. The body is never forwarded to an unconfigured remote host in
	// cleartext.
	errInsecureTarget = errors.New("refused a plain-http request to a non-loopback host")
)

// AuthRequiredError reports a server that requires authentication. Its text
// never includes request headers, credentials, response bodies, or the
// underlying hook error.
type AuthRequiredError struct {
	// Server is the configured server name.
	Server string
	// StatusCode is the HTTP challenge status, or 0 when credentials could not
	// be applied before a request was sent.
	StatusCode int
}

// Error implements error.
func (e *AuthRequiredError) Error() string {
	if e == nil {
		return ErrAuthRequired.Error()
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("mcp: server %q: authentication required (HTTP %d)", e.Server, e.StatusCode)
	}
	return fmt.Sprintf("mcp: server %q: authentication required", e.Server)
}

// Unwrap reports ErrAuthRequired.
func (e *AuthRequiredError) Unwrap() error { return ErrAuthRequired }

func dialHTTP(ctx context.Context, config ServerConfig, notify notifications) (session, error) {
	client := newSDKClient(notify)
	sess, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:   config.URL,
		HTTPClient: httpClient(config),
	}, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("mcp: connect %q: %w", config.Name, ctxErr)
		}
		return nil, fmt.Errorf("mcp: connect %q: %w", config.Name, err)
	}
	return sess, nil
}

// httpClient clones the configured client so its redirect policy, timeout, and
// cookie jar survive, then wraps only the transport. A nil transport uses the
// default. The app remains responsible for any custom transport's policy.
func httpClient(config ServerConfig) *http.Client {
	base := http.DefaultClient
	if config.HTTPClient != nil {
		base = config.HTTPClient
	}
	client := *base
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	originScheme, originHost := endpointOrigin(config.URL)
	client.Transport = &authTransport{
		server:       config.Name,
		next:         transport,
		headers:      cloneHeaders(config.Headers),
		hook:         config.Auth,
		originScheme: originScheme,
		originHost:   originHost,
	}
	return &client
}

func cloneHeaders(headers map[string]string) map[string]string {
	if headers == nil {
		return nil
	}
	clone := make(map[string]string, len(headers))
	for name, value := range headers {
		clone[name] = value
	}
	return clone
}

func endpointOrigin(raw string) (scheme, host string) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", ""
	}
	return strings.ToLower(parsed.Scheme), parsed.Host
}

// authTransport applies static headers and a hook to every request to the
// configured endpoint, and retries a 401 or 403 challenge at most once.
type authTransport struct {
	server       string
	next         http.RoundTripper
	headers      map[string]string
	hook         AuthHook
	originScheme string
	originHost   string
}

// RoundTrip implements http.RoundTripper.
func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("mcp: server %q: request has no url", t.server)
	}
	// Refuse a scheme change before applying or forwarding anything. This
	// blocks an HTTPS-to-HTTP redirect from sending credentials, or the
	// request body, in cleartext.
	if t.originScheme != "" && !strings.EqualFold(req.URL.Scheme, t.originScheme) {
		return nil, fmt.Errorf("mcp: server %q: %w", t.server, errRedirectScheme)
	}
	// A redirect may leave the configured host. Go's client strips sensitive
	// headers there; do not put them back, and do not hand a foreign host's
	// challenge to this server's hook.
	if !t.sameHost(req.URL) {
		// A cross-host redirect replays the method and body. Refuse to send
		// that body to an unconfigured plain-HTTP host; loopback targets stay
		// available for local redirects.
		if strings.EqualFold(req.URL.Scheme, "http") && !isLoopbackHost(req.URL.Hostname()) {
			return nil, fmt.Errorf("mcp: server %q: %w", t.server, errInsecureTarget)
		}
		return t.next.RoundTrip(req)
	}

	// Work on a copy so the caller's request headers and body are only
	// consumed, never rewritten.
	outgoing := req.Clone(req.Context())
	var body []byte
	if t.hook != nil && req.Body != nil && req.Body != http.NoBody {
		data, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("mcp: server %q: read request body: %w", t.server, err)
		}
		body = data
		outgoing.Body = io.NopCloser(bytes.NewReader(body))
		outgoing.ContentLength = int64(len(body))
	}

	if err := t.apply(outgoing); err != nil {
		return nil, t.authRequired(req.Context(), 0)
	}
	resp, err := t.next.RoundTrip(outgoing)
	if err != nil {
		return nil, err
	}
	if !isAuthChallenge(resp.StatusCode) {
		return resp, nil
	}

	drainAndClose(resp.Body)
	if t.hook == nil {
		return nil, t.authRequired(req.Context(), resp.StatusCode)
	}
	// The hook sees the request headers but a consumed body, and a response
	// with a closed body; it must not re-read either.
	if err := t.hook.Challenge(req.Context(), outgoing, resp); err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, t.authRequired(req.Context(), resp.StatusCode)
	}

	return t.retry(outgoing, body)
}

func (t *authTransport) retry(req *http.Request, body []byte) (*http.Response, error) {
	retry := req.Clone(req.Context())
	if body != nil {
		retry.Body = io.NopCloser(bytes.NewReader(body))
		retry.ContentLength = int64(len(body))
	} else {
		retry.Body = nil
	}
	if err := t.apply(retry); err != nil {
		return nil, t.authRequired(retry.Context(), 0)
	}
	resp, err := t.next.RoundTrip(retry)
	if err != nil {
		return nil, err
	}
	if isAuthChallenge(resp.StatusCode) {
		drainAndClose(resp.Body)
		return nil, t.authRequired(retry.Context(), resp.StatusCode)
	}
	return resp, nil
}

func (t *authTransport) apply(req *http.Request) error {
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	for name, value := range t.headers {
		req.Header.Set(name, value)
	}
	if t.hook == nil {
		return nil
	}
	return t.hook.Apply(req.Context(), req)
}

func (t *authTransport) sameHost(endpoint *url.URL) bool {
	if t.originHost == "" || endpoint == nil {
		return true
	}
	return strings.EqualFold(endpoint.Host, t.originHost)
}

func (t *authTransport) authRequired(ctx context.Context, statusCode int) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return &AuthRequiredError{Server: t.server, StatusCode: statusCode}
}

func isAuthChallenge(statusCode int) bool {
	return statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 1<<20))
	_ = body.Close()
}

func validateHTTPConfig(config *ServerConfig) error {
	parsed, err := url.Parse(config.URL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("mcp: server %q: invalid url", config.Name)
	}
	switch parsed.Scheme {
	case "http", "https":
	default:
		return fmt.Errorf("mcp: server %q: url scheme must be http or https", config.Name)
	}
	if parsed.User != nil {
		return fmt.Errorf("mcp: server %q: url must not contain credentials; use headers or an auth hook", config.Name)
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return fmt.Errorf("mcp: server %q: remote endpoints must use https", config.Name)
	}
	for name, value := range config.Headers {
		if !validHeaderName(name) {
			return fmt.Errorf("mcp: server %q: invalid http header name %q", config.Name, name)
		}
		if strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("mcp: server %q: http header %q value contains a newline", config.Name, name)
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validHeaderName accepts the HTTP token characters used by header field
// names. Invalid names are rejected instead of being sent or echoed.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, character := range name {
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9':
			continue
		}
		switch character {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}
