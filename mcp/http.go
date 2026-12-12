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
	"sync/atomic"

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

	// errRedirectOrigin reports a redirect to a different origin. Credentials
	// and request bodies are never forwarded to an origin the operator did not
	// configure; loopback-to-loopback redirects remain available for local
	// servers and have their credentials stripped.
	errRedirectOrigin = errors.New("refused a redirect to a different origin")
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
	hc, transport := httpClientWithAuth(config)
	transport.dialing.Store(true)
	sess, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:   config.URL,
		HTTPClient: hc,
	}, nil)
	transport.dialing.Store(false)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("mcp: connect %q: %w", config.Name, ctxErr)
		}
		return nil, fmt.Errorf("mcp: connect %q: %w", config.Name, redactURLError(err, config.URL))
	}
	return sess, nil
}

// redactURLError removes a URL's user info, query, and fragment from an error
// text. The SDK and net/http errors can include the endpoint, and an endpoint
// query may carry a credential. It matches the configured spelling, the
// serialized spelling, and the redacted user-info spellings net/http uses, then
// falls back to the credential components. The returned error keeps
// errors.Is and errors.As working through a sanitized cause, so a typed lookup
// cannot recover the original URL-bearing error object.
func redactURLError(err error, raw string) error {
	if err == nil || raw == "" {
		return err
	}
	redacted, changed := redactURLText(err.Error(), raw)
	if !changed {
		return err
	}
	return &redactedError{
		text:  redacted,
		cause: &sanitizedCause{text: redacted, err: err},
	}
}

// redactURLText replaces every credential-bearing spelling of raw in text.
func redactURLText(text, raw string) (string, bool) {
	safe := redactURL(raw)
	if safe == raw {
		return text, false
	}
	redacted := strings.ReplaceAll(text, raw, safe)
	if parsed, parseErr := url.Parse(raw); parseErr == nil {
		serialized := parsed.String()
		redacted = strings.ReplaceAll(redacted, serialized, safe)
		redacted = strings.ReplaceAll(redacted, parsed.Redacted(), safe)
		if userInfo := parsed.User.String(); userInfo != "" {
			// net/http strips a password from the URL in its error text.
			stripped := strings.Replace(serialized, userInfo+"@", parsed.User.Username()+":***@", 1)
			redacted = strings.ReplaceAll(redacted, stripped, safe)
			redacted = strings.ReplaceAll(redacted, userInfo+"@", "")
		}
		if parsed.RawQuery != "" {
			redacted = strings.ReplaceAll(redacted, "?"+parsed.RawQuery, "")
		}
		if parsed.Fragment != "" {
			redacted = strings.ReplaceAll(redacted, "#"+parsed.Fragment, "")
		}
	}
	return redacted, redacted != text
}

// redactedError exposes sanitized text and a sanitized cause.
type redactedError struct {
	text  string
	cause error
}

// Error implements error.
func (e *redactedError) Error() string { return e.text }

// Unwrap returns the sanitized cause, never the original URL-bearing error.
func (e *redactedError) Unwrap() error { return e.cause }

// sanitizedCause forwards error identity queries to the original error without
// exposing it through unwrapping. As returns a copy of any *url.Error with the
// URL redacted.
type sanitizedCause struct {
	text string
	err  error
}

// Error implements error.
func (e *sanitizedCause) Error() string { return e.text }

// Is reports whether the original error matches target.
func (e *sanitizedCause) Is(target error) bool { return errors.Is(e.err, target) }

// As resolves target against the original error, substituting a sanitized
// *url.Error so its URL field cannot expose a query credential.
func (e *sanitizedCause) As(target any) bool {
	if pointer, ok := target.(**url.Error); ok {
		var urlErr *url.Error
		if !errors.As(e.err, &urlErr) {
			return false
		}
		sanitized := *urlErr
		sanitized.URL = redactURL(sanitized.URL)
		*pointer = &sanitized
		return true
	}
	return errors.As(e.err, target)
}

// redactURL returns a URL safe to put in an error or log line. It keeps the
// scheme, host, and path so the failure is still actionable.
func redactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<redacted>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

// httpClient clones the configured client so its redirect policy, timeout, and
// cookie jar survive, then wraps only the transport. A nil transport uses the
// default. The app remains responsible for any custom transport's policy.
func httpClient(config ServerConfig) *http.Client {
	client, _ := httpClientWithAuth(config)
	return client
}

func httpClientWithAuth(config ServerConfig) (*http.Client, *authTransport) {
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
	authRT := &authTransport{
		server:       config.Name,
		next:         transport,
		headers:      cloneHeaders(config.Headers),
		hook:         config.Auth,
		originScheme: originScheme,
		originHost:   originHost,
	}
	client.Transport = authRT
	return &client, authRT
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
	server              string
	next                http.RoundTripper
	headers             map[string]string
	hook                AuthHook
	originScheme        string
	originHost          string
	dialing             atomic.Bool
	dialChallengeFailed atomic.Bool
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
	// A redirect may leave the configured origin. Reject that before
	// forwarding: Go replays 307/308 bodies and may carry custom headers to
	// the new host. Loopback-to-loopback redirects remain available for local
	// servers, but credentials are stripped.
	if !t.sameHost(req.URL) {
		if !t.loopbackRedirect(req.URL) {
			return nil, fmt.Errorf("mcp: server %q: %w", t.server, errRedirectOrigin)
		}
		outgoing := req.Clone(req.Context())
		stripCredentials(outgoing, t.headers)
		return t.next.RoundTrip(outgoing)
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
	resp.Body = http.NoBody
	if t.hook == nil {
		return nil, t.authRequired(req.Context(), resp.StatusCode)
	}
	if t.dialing.Load() && t.dialChallengeFailed.Load() {
		return nil, t.authRequired(req.Context(), resp.StatusCode)
	}
	// The hook sees the request headers but a consumed body, and a response
	// with a drained empty body; it must not re-read either.
	if err := t.hook.Challenge(req.Context(), outgoing, resp); err != nil {
		if t.dialing.Load() {
			t.dialChallengeFailed.Store(true)
		}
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

// loopbackRedirect permits a redirect between loopback names, such as
// 127.0.0.1 and localhost, while keeping every credential off the redirected
// request. Any non-loopback origin change is refused.
func (t *authTransport) loopbackRedirect(endpoint *url.URL) bool {
	if endpoint == nil {
		return false
	}
	return isLoopbackHost(t.originHostname()) && isLoopbackHost(endpoint.Hostname())
}

func (t *authTransport) originHostname() string {
	if host, _, err := net.SplitHostPort(t.originHost); err == nil {
		return host
	}
	return t.originHost
}

// stripCredentials removes configured headers and standard credential headers
// before a loopback redirect is forwarded.
func stripCredentials(req *http.Request, configured map[string]string) {
	for name := range configured {
		req.Header.Del(name)
	}
	for _, name := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Cookie2"} {
		req.Header.Del(name)
	}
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
