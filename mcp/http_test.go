package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHTTPConnectCallAndProtocol(t *testing.T) {
	endpoint, server := newHTTPTestServer(t, nil, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "remote",
		URL:  endpoint.URL,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d, want 1", len(statuses))
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}
	if statuses[0].ProtocolVersion != "2026-07-28" {
		t.Fatalf("protocol = %q, want 2026-07-28", statuses[0].ProtocolVersion)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"remote_echo"}) {
		t.Fatalf("tool names = %v, want [remote_echo]", got)
	}
	result, err := findTool(t, tools, "remote_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "remote_echo",
		Arguments: json.RawMessage(`{"text":"hello over http"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "hello over http" {
		t.Fatalf("result = %q, want hello over http", result.Text())
	}
}

func TestHTTPLegacyProtocolFallback(t *testing.T) {
	endpoint, server := newHTTPTestServer(t, &sdk.ServerOptions{
		SupportedProtocolVersions: []string{"2025-11-25"},
	}, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "legacy",
		URL:  endpoint.URL,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}
	if statuses[0].ProtocolVersion != "2025-11-25" {
		t.Fatalf("protocol = %q, want 2025-11-25", statuses[0].ProtocolVersion)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	result, err := findTool(t, tools, "legacy_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "legacy_echo",
		Arguments: json.RawMessage(`{"text":"still works"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "still works" {
		t.Fatalf("result = %q, want still works", result.Text())
	}
}

func TestHTTPStaticHeadersOnEveryRequest(t *testing.T) {
	var requests, missing atomic.Int64
	endpoint, server := newHTTPTestServer(t, nil, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Header.Get("X-API-Key") != "secret-key" {
				missing.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})
	addTextTool(server, "echo", "Echo text.", echoHandler)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "remote",
		URL:     endpoint.URL,
		Headers: map[string]string{"X-API-Key": "secret-key"},
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if _, err := findTool(t, tools, "remote_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "remote_echo",
		Arguments: json.RawMessage(`{"text":"headers"}`),
	}); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if requests.Load() == 0 {
		t.Fatal("test server saw no requests")
	}
	if missing.Load() != 0 {
		t.Fatalf("%d requests were missing the static header", missing.Load())
	}
}

func TestHTTPAuthRequiredWithoutHook(t *testing.T) {
	gate := &bearerGate{token: "server-token"}
	endpoint, _ := newHTTPTestServer(t, nil, gate.middleware)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "guarded",
		URL:     endpoint.URL,
		Headers: map[string]string{"Authorization": "Bearer wrong-secret-token"},
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d, want 1", len(statuses))
	}
	if statuses[0].Status != StatusAuthRequired {
		t.Fatalf("status = %q, want auth-required: %v", statuses[0].Status, statuses[0].Err)
	}
	if !errors.Is(statuses[0].Err, ErrAuthRequired) {
		t.Fatalf("error = %v, want ErrAuthRequired", statuses[0].Err)
	}
	var authErr *AuthRequiredError
	if !errors.As(statuses[0].Err, &authErr) {
		t.Fatalf("error = %T, want *AuthRequiredError", statuses[0].Err)
	}
	if authErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status code = %d, want 401", authErr.StatusCode)
	}
	message := statuses[0].Err.Error()
	for _, secret := range []string{"wrong-secret-token", "server-token", "Authorization"} {
		if strings.Contains(message, secret) {
			t.Fatalf("error %q contains %q", message, secret)
		}
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if len(tools) != 0 {
		t.Fatalf("tools = %d, want 0", len(tools))
	}
}

func TestHTTPForbiddenIsAuthRequired(t *testing.T) {
	endpoint, _ := newHTTPTestServer(t, nil, func(_ http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "forbidden", http.StatusForbidden)
		})
	})

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "guarded",
		URL:  endpoint.URL,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusAuthRequired {
		t.Fatalf("status = %q, want auth-required: %v", statuses[0].Status, statuses[0].Err)
	}
	var authErr *AuthRequiredError
	if !errors.As(statuses[0].Err, &authErr) {
		t.Fatalf("error = %T, want *AuthRequiredError", statuses[0].Err)
	}
	if authErr.StatusCode != http.StatusForbidden {
		t.Fatalf("status code = %d, want 403", authErr.StatusCode)
	}
}

func TestHTTPAuthHookRefreshesOnConnect(t *testing.T) {
	gate := &bearerGate{token: "fresh"}
	endpoint, server := newHTTPTestServer(t, nil, gate.middleware)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	hook := &rotatingAuth{token: "stale", next: "fresh"}
	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "guarded",
		URL:  endpoint.URL,
		Auth: hook,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}
	_, challenges := hook.state()
	if challenges != 1 {
		t.Fatalf("challenges = %d, want 1", challenges)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	result, err := findTool(t, tools, "guarded_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "guarded_echo",
		Arguments: json.RawMessage(`{"text":"after refresh"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "after refresh" {
		t.Fatalf("result = %q, want after refresh", result.Text())
	}
}

func TestHTTPAuthHookReplaysToolCall(t *testing.T) {
	gate := &bearerGate{token: "first"}
	endpoint, server := newHTTPTestServer(t, nil, gate.middleware)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	hook := &rotatingAuth{token: "first", next: "second"}
	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "guarded",
		URL:  endpoint.URL,
		Auth: hook,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}
	if _, challenges := hook.state(); challenges != 0 {
		t.Fatalf("connect challenges = %d, want 0", challenges)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	gate.set("second")
	requestsBefore := gate.requests.Load()
	_, challengesBefore := hook.state()

	result, err := findTool(t, tools, "guarded_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "guarded_echo",
		Arguments: json.RawMessage(`{"text":"body survives retry"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "body survives retry" {
		t.Fatalf("result = %q, want body survives retry", result.Text())
	}
	if got := gate.requests.Load() - requestsBefore; got != 2 {
		t.Fatalf("tool call requests = %d, want 2 (one retry)", got)
	}
	if _, challenges := hook.state(); challenges-challengesBefore != 1 {
		t.Fatalf("challenges = %d, want 1", challenges-challengesBefore)
	}
}

func TestHTTPAuthRequiredDoesNotAffectOtherServer(t *testing.T) {
	gate := &bearerGate{token: "server-token"}
	guarded, _ := newHTTPTestServer(t, nil, gate.middleware)
	open, openServer := newHTTPTestServer(t, nil, nil)
	addTextTool(openServer, "echo", "Echo text.", echoHandler)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "guarded", URL: guarded.URL},
		{Name: "open", URL: open.URL},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %d, want 2", len(statuses))
	}
	if statuses[0].Status != StatusAuthRequired {
		t.Fatalf("guarded status = %q, want auth-required: %v", statuses[0].Status, statuses[0].Err)
	}
	if statuses[1].Status != StatusConnected {
		t.Fatalf("open status = %q, want connected: %v", statuses[1].Status, statuses[1].Err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"open_echo"}) {
		t.Fatalf("tool names = %v, want [open_echo]", got)
	}
	result, err := findTool(t, tools, "open_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "open_echo",
		Arguments: json.RawMessage(`{"text":"still open"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "still open" {
		t.Fatalf("result = %q, want still open", result.Text())
	}
}

func TestHTTPFailedServerDoesNotAffectOtherServer(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	endpoint, server := newHTTPTestServer(t, nil, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "dead", URL: deadURL},
		{Name: "open", URL: endpoint.URL},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusFailed {
		t.Fatalf("dead status = %q, want failed", statuses[0].Status)
	}
	if statuses[0].Err == nil {
		t.Fatal("dead status error is nil")
	}
	if statuses[1].Status != StatusConnected {
		t.Fatalf("open status = %q, want connected: %v", statuses[1].Status, statuses[1].Err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if _, err := findTool(t, tools, "open_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "open_echo",
		Arguments: json.RawMessage(`{"text":"isolated"}`),
	}); err != nil {
		t.Fatalf("execute: %v", err)
	}
}

func TestHTTPInjectedClient(t *testing.T) {
	gate := &bearerGate{token: "client-token"}
	endpoint, server := newHTTPTestServer(t, nil, gate.middleware)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	httpClient := &http.Client{
		Transport: bearerTransport{token: "client-token", base: http.DefaultTransport},
	}
	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:       "injected",
		URL:        endpoint.URL,
		HTTPClient: httpClient,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if _, err := findTool(t, tools, "injected_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "injected_echo",
		Arguments: json.RawMessage(`{"text":"custom client"}`),
	}); err != nil {
		t.Fatalf("execute: %v", err)
	}
}

func TestHTTPAuthHookApplyFailure(t *testing.T) {
	var requests atomic.Int64
	endpoint, _ := newHTTPTestServer(t, nil, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			next.ServeHTTP(w, r)
		})
	})

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "guarded",
		URL:  endpoint.URL,
		Auth: failingAuth{secret: "hook-secret-token"},
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusAuthRequired {
		t.Fatalf("status = %q, want auth-required: %v", statuses[0].Status, statuses[0].Err)
	}
	if !errors.Is(statuses[0].Err, ErrAuthRequired) {
		t.Fatalf("error = %v, want ErrAuthRequired", statuses[0].Err)
	}
	if strings.Contains(statuses[0].Err.Error(), "hook-secret-token") {
		t.Fatalf("error leaked the hook failure: %v", statuses[0].Err)
	}
	if requests.Load() != 0 {
		t.Fatalf("requests = %d, want 0 when credentials cannot be applied", requests.Load())
	}
}

func TestHTTPConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		config  ServerConfig
		wantErr bool
	}{
		{name: "stdio", config: ServerConfig{Name: "a", Command: "server"}},
		{name: "loopback http", config: ServerConfig{Name: "a", URL: "http://127.0.0.1:8080/mcp"}},
		{name: "localhost http", config: ServerConfig{Name: "a", URL: "http://localhost:8080/mcp"}},
		{name: "localhost trailing dot", config: ServerConfig{Name: "a", URL: "http://localhost.:8080/mcp"}, wantErr: true},
		{name: "ipv6 loopback", config: ServerConfig{Name: "a", URL: "http://[::1]:8080/mcp"}},
		{name: "remote https", config: ServerConfig{Name: "a", URL: "https://example.com/mcp"}},
		{name: "missing transport", config: ServerConfig{Name: "a"}, wantErr: true},
		{name: "whitespace url with command", config: ServerConfig{Name: "a", Command: "server", URL: " "}},
		{name: "whitespace url only", config: ServerConfig{Name: "a", URL: " "}, wantErr: true},
		{name: "both transports", config: ServerConfig{Name: "a", Command: "server", URL: "https://example.com/mcp"}, wantErr: true},
		{name: "remote plain http", config: ServerConfig{Name: "a", URL: "http://example.com/mcp"}, wantErr: true},
		{name: "bad scheme", config: ServerConfig{Name: "a", URL: "ftp://example.com/mcp"}, wantErr: true},
		{name: "userinfo", config: ServerConfig{Name: "a", URL: "https://user:pass@example.com/mcp"}, wantErr: true},
		{name: "stdio http headers", config: ServerConfig{Name: "a", Command: "server", Headers: map[string]string{"X-Key": "value"}}, wantErr: true},
		{name: "http stdio args", config: ServerConfig{Name: "a", URL: "https://example.com/mcp", Args: []string{"--stdio"}}, wantErr: true},
		{name: "http stdio env", config: ServerConfig{Name: "a", URL: "https://example.com/mcp", Env: []string{"A=B"}}, wantErr: true},
		{name: "stdio auth", config: ServerConfig{Name: "a", Command: "server", Auth: decliningAuth{}}, wantErr: true},
		{name: "bad header name", config: ServerConfig{Name: "a", URL: "https://example.com/mcp", Headers: map[string]string{"Bad Header": "value"}}, wantErr: true},
		{name: "header newline", config: ServerConfig{Name: "a", URL: "https://example.com/mcp", Headers: map[string]string{"X-Key": "a\nb"}}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateConfigs([]ServerConfig{test.config})
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestHTTPStatefulLegacyServer(t *testing.T) {
	endpoint, server := newHTTPTestServerOptions(t, nil, nil, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "stateful",
		URL:  endpoint.URL,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}
	if statuses[0].ProtocolVersion != "2025-11-25" {
		t.Fatalf("protocol = %q, want the legacy handshake", statuses[0].ProtocolVersion)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	result, err := findTool(t, tools, "stateful_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "stateful_echo",
		Arguments: json.RawMessage(`{"text":"stateful session"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "stateful session" {
		t.Fatalf("result = %q, want stateful session", result.Text())
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestHTTPRefusesSchemeDowngradeRedirect(t *testing.T) {
	recorder := &redirectRecorder{}
	hook := &rotatingAuth{token: "secret-token", next: "secret-token"}
	client := httpClient(ServerConfig{
		Name:       "guarded",
		URL:        "https://mcp.test/mcp",
		Headers:    map[string]string{"X-API-Key": "static-key"},
		HTTPClient: &http.Client{Transport: recorder},
		Auth:       hook,
	})

	_, err := client.Get("https://mcp.test/mcp")
	if !errors.Is(err, errRedirectScheme) {
		t.Fatalf("error = %v, want errRedirectScheme", err)
	}
	if got := recorder.schemes; !equalStrings(got, []string{"https"}) {
		t.Fatalf("schemes = %v, want [https]", got)
	}
	if recorder.httpsAuthorization != "Bearer secret-token" {
		t.Fatalf("https Authorization = %q, want the hook credential", recorder.httpsAuthorization)
	}
	if recorder.httpsKey != "static-key" {
		t.Fatalf("https X-API-Key = %q, want the static header", recorder.httpsKey)
	}
	if len(recorder.plainAuthorization) != 0 || len(recorder.plainKey) != 0 {
		t.Fatalf("plaintext redirect received credentials: authorization=%v key=%v",
			recorder.plainAuthorization, recorder.plainKey)
	}
	if _, challenges := hook.state(); challenges != 0 {
		t.Fatalf("challenges = %d, want 0", challenges)
	}
}

func TestHTTPRefusesRemotePlainHTTPRedirect(t *testing.T) {
	const payload = `{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"secret":"caller data"}}}`
	for _, test := range []struct {
		name   string
		status int
	}{
		{name: "307", status: http.StatusTemporaryRedirect},
		{name: "308", status: http.StatusPermanentRedirect},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := &bodyRedirectRecorder{
				status:   test.status,
				redirect: "http://remote.example/mcp",
			}
			client := httpClient(ServerConfig{
				Name:       "loopback",
				URL:        "http://127.0.0.1:9000/mcp",
				Headers:    map[string]string{"X-API-Key": "static-key"},
				HTTPClient: &http.Client{Transport: recorder},
				Auth:       &rotatingAuth{token: "secret-token", next: "secret-token"},
			})

			_, err := client.Post("http://127.0.0.1:9000/mcp", "application/json", strings.NewReader(payload))
			if !errors.Is(err, errRedirectOrigin) {
				t.Fatalf("error = %v, want errRedirectOrigin", err)
			}
			if len(recorder.requests) != 1 {
				t.Fatalf("requests = %d, want only the loopback request", len(recorder.requests))
			}
			request := recorder.requests[0]
			if request.host != "127.0.0.1:9000" {
				t.Fatalf("initial host = %q, want 127.0.0.1:9000", request.host)
			}
			if request.body != payload {
				t.Fatalf("initial body = %q, want the tool-call payload", request.body)
			}
		})
	}
}

func TestHTTPAllowsLoopbackPlainHTTPRedirect(t *testing.T) {
	const payload = `{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"secret":"caller data"}}}`
	recorder := &bodyRedirectRecorder{
		status:   http.StatusTemporaryRedirect,
		redirect: "http://localhost:9001/mcp",
	}
	client := httpClient(ServerConfig{
		Name:       "loopback",
		URL:        "http://127.0.0.1:9000/mcp",
		Headers:    map[string]string{"X-API-Key": "static-key"},
		HTTPClient: &http.Client{Transport: recorder},
		Auth:       &rotatingAuth{token: "secret-token", next: "secret-token"},
	})

	response, err := client.Post("http://127.0.0.1:9000/mcp", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_ = response.Body.Close()

	if len(recorder.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(recorder.requests))
	}
	first, second := recorder.requests[0], recorder.requests[1]
	if first.body != payload || second.body != payload {
		t.Fatalf("bodies = %q, %q, want the payload on both", first.body, second.body)
	}
	if second.host != "localhost:9001" {
		t.Fatalf("redirect host = %q, want localhost:9001", second.host)
	}
	if first.authorization != "Bearer secret-token" || first.apiKey != "static-key" {
		t.Fatalf("origin credentials = %q, %q, want the configured values", first.authorization, first.apiKey)
	}
	if second.authorization != "" || second.apiKey != "" {
		t.Fatalf("redirect credentials = %q, %q, want none", second.authorization, second.apiKey)
	}
}

func TestHTTPRefusesCrossOriginHTTPSRedirect(t *testing.T) {
	const payload = `{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"secret":"caller data"}}}`
	recorder := &bodyRedirectRecorder{
		status:   http.StatusTemporaryRedirect,
		redirect: "https://other.example/mcp",
	}
	client := httpClient(ServerConfig{
		Name:       "remote",
		URL:        "https://mcp.test/mcp",
		Headers:    map[string]string{"X-API-Key": "static-key"},
		HTTPClient: &http.Client{Transport: recorder},
		Auth:       &rotatingAuth{token: "secret-token", next: "secret-token"},
	})

	_, err := client.Post("https://mcp.test/mcp", "application/json", strings.NewReader(payload))
	if !errors.Is(err, errRedirectOrigin) {
		t.Fatalf("error = %v, want errRedirectOrigin", err)
	}
	if len(recorder.requests) != 1 {
		t.Fatalf("requests = %d, want only the configured origin", len(recorder.requests))
	}
	if got := recorder.requests[0].host; got != "mcp.test" {
		t.Fatalf("host = %q, want mcp.test", got)
	}
}

func TestWhitespaceURLSelectsStdio(t *testing.T) {
	client := New()
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "helper",
		Command: os.Args[0],
		Env:     []string{"GOJENT_MCP_TEST_HELPER=1"},
		URL:     " ",
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d, want 1", len(statuses))
	}
	if statuses[0].Status != StatusConnected {
		t.Fatalf("status = %q, want connected: %v", statuses[0].Status, statuses[0].Err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	result, err := findTool(t, tools, "helper_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "helper_echo",
		Arguments: json.RawMessage(`{"text":"stdio selected"}`),
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "stdio selected" {
		t.Fatalf("result = %q, want stdio selected", result.Text())
	}
}

func newHTTPTestServer(t *testing.T, opts *sdk.ServerOptions, wrap func(http.Handler) http.Handler) (endpoint *httptest.Server, server *sdk.Server) {
	return newHTTPTestServerOptions(t, opts, &sdk.StreamableHTTPOptions{Stateless: true}, wrap)
}

func newHTTPTestServerOptions(t *testing.T, opts *sdk.ServerOptions, httpOpts *sdk.StreamableHTTPOptions, wrap func(http.Handler) http.Handler) (endpoint *httptest.Server, server *sdk.Server) {
	t.Helper()
	server = sdk.NewServer(&sdk.Implementation{Name: "gojent-mcp-http-test", Version: "1"}, opts)
	handler := sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return server },
		httpOpts,
	)
	var h http.Handler = handler
	if wrap != nil {
		h = wrap(h)
	}
	endpoint = httptest.NewServer(h)
	t.Cleanup(endpoint.Close)
	return endpoint, server
}

type bearerGate struct {
	mu       sync.Mutex
	token    string
	requests atomic.Int64
}

func (g *bearerGate) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		g.mu.Lock()
		token := g.token
		g.mu.Unlock()
		if token == "" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *bearerGate) set(token string) {
	g.mu.Lock()
	g.token = token
	g.mu.Unlock()
}

type rotatingAuth struct {
	mu         sync.Mutex
	token      string
	next       string
	applies    int
	challenges int
}

func (a *rotatingAuth) Apply(_ context.Context, req *http.Request) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applies++
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	return nil
}

func (a *rotatingAuth) Challenge(_ context.Context, _ *http.Request, _ *http.Response) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.challenges++
	a.token = a.next
	return nil
}

func (a *rotatingAuth) state() (applies, challenges int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.applies, a.challenges
}

type decliningAuth struct{}

func (decliningAuth) Apply(context.Context, *http.Request) error {
	return nil
}

func (decliningAuth) Challenge(context.Context, *http.Request, *http.Response) error {
	return errors.New("declined")
}

type failingAuth struct {
	secret string
}

func (a failingAuth) Apply(context.Context, *http.Request) error {
	return errors.New("missing " + a.secret)
}

func (failingAuth) Challenge(context.Context, *http.Request, *http.Response) error {
	return errors.New("unreachable")
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}

type redirectRecorder struct {
	schemes            []string
	httpsAuthorization string
	httpsKey           string
	plainAuthorization []string
	plainKey           []string
}

func (r *redirectRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.schemes = append(r.schemes, req.URL.Scheme)
	if req.URL.Scheme == "https" {
		r.httpsAuthorization = req.Header.Get("Authorization")
		r.httpsKey = req.Header.Get("X-API-Key")
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"http://mcp.test/mcp"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}
	r.plainAuthorization = append(r.plainAuthorization, req.Header.Get("Authorization"))
	r.plainKey = append(r.plainKey, req.Header.Get("X-API-Key"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

type bodyRedirectRecorder struct {
	status   int
	redirect string
	requests []recordedRequest
}

type recordedRequest struct {
	host          string
	body          string
	authorization string
	apiKey        string
}

func (r *bodyRedirectRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	r.requests = append(r.requests, recordedRequest{
		host:          req.URL.Host,
		body:          string(body),
		authorization: req.Header.Get("Authorization"),
		apiKey:        req.Header.Get("X-API-Key"),
	})

	status := http.StatusOK
	header := make(http.Header)
	if len(r.requests) == 1 {
		status = r.status
		header.Set("Location", r.redirect)
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}
