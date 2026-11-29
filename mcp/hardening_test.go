package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestEmptyConnectRejected(t *testing.T) {
	client := New()
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), nil); !errors.Is(err, ErrNoServers) {
		t.Fatalf("error = %v, want ErrNoServers", err)
	}
}

func TestToolAnnotationsConservativeDefaults(t *testing.T) {
	unannotated := toolAnnotations(&sdk.Tool{Name: "unannotated"})
	if !unannotated.Destructive || !unannotated.OpenWorld {
		t.Fatalf("unannotated annotations = %+v, want destructive and open-world", unannotated)
	}
	if unannotated.ReadOnly || unannotated.Idempotent {
		t.Fatalf("unannotated annotations = %+v, want read-only and idempotent false", unannotated)
	}

	readOnly := toolAnnotations(&sdk.Tool{
		Name:        "read-only",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	})
	if readOnly.Destructive || !readOnly.OpenWorld || !readOnly.ReadOnly {
		t.Fatalf("read-only annotations = %+v, want non-destructive, open-world, read-only", readOnly)
	}
}

func TestNullToolEntryReturnsError(t *testing.T) {
	sess := &fakeSession{tools: []*sdk.Tool{nil}}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := client.Tools(); err == nil || !strings.Contains(err.Error(), "nil tool") {
		t.Fatalf("Tools error = %v, want nil tool error", err)
	}
}

func TestFailedServerCanReconnect(t *testing.T) {
	sess := &fakeSession{tools: []*sdk.Tool{{
		Name:        "ok",
		InputSchema: map[string]any{"type": "object"},
	}}}
	dials := 0
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		dials++
		if dials == 1 {
			return nil, errors.New("server down")
		}
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusFailed {
		t.Fatalf("statuses = %+v, want one failed server", statuses)
	}
	if err := client.Reconnect(context.Background(), "test"); err != nil {
		t.Fatalf("reconnect failed server: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"test_ok"}) {
		t.Fatalf("tools = %v, want [test_ok]", got)
	}
}

func TestReconnectClosesLateSession(t *testing.T) {
	old := &fakeSession{tools: []*sdk.Tool{{
		Name:        "old",
		InputSchema: map[string]any{"type": "object"},
	}}}
	late := &fakeSession{}
	dials := 0
	client := newClient(func(ctx context.Context, _ ServerConfig, _ notifications) (session, error) {
		dials++
		if dials == 1 {
			return old, nil
		}
		<-ctx.Done()
		return late, ctx.Err()
	})
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:     "test",
		Command:  "unused",
		Timeouts: Timeouts{Connect: 20 * time.Millisecond},
	}})
	if err != nil || len(statuses) != 1 || statuses[0].Status != StatusConnected {
		t.Fatalf("connect = %+v, %v", statuses, err)
	}
	if err := client.Reconnect(context.Background(), "test"); err == nil {
		t.Fatal("reconnect succeeded after the connect deadline")
	}
	if !late.isClosed() {
		t.Fatal("late reconnect session was not closed")
	}
}

func TestToolErrorRespectsMaxResultBytes(t *testing.T) {
	const maxBytes int64 = 256
	result := &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: strings.Repeat("x", 4096)}},
	}
	_, err := mapResult(result, maxBytes)
	if err == nil || !errors.Is(err, ErrToolError) {
		t.Fatalf("error = %v, want ErrToolError", err)
	}
	if int64(len(err.Error())) > maxBytes {
		t.Fatalf("error length = %d, want <= %d", len(err.Error()), maxBytes)
	}
	if !strings.Contains(err.Error(), TruncationMarker) {
		t.Fatalf("error = %q, want a truncation marker", err)
	}
}

type blockingResourceSession struct {
	*fakeSession
}

func (s *blockingResourceSession) ListResources(ctx context.Context, _ *sdk.ListResourcesParams) (*sdk.ListResourcesResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCatalogDeadline(t *testing.T) {
	sess := &blockingResourceSession{fakeSession: &fakeSession{tools: []*sdk.Tool{{
		Name:        "ok",
		InputSchema: map[string]any{"type": "object"},
	}}}}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:     "test",
		Command:  "unused",
		Timeouts: Timeouts{Catalog: 20 * time.Millisecond},
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := client.Resources(context.Background(), "test"); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Resources error = %v, want ErrTimeout", err)
	}
}

func TestReconnectReplaysCatalogNotification(t *testing.T) {
	old := &fakeSession{tools: []*sdk.Tool{{
		Name:        "old",
		InputSchema: map[string]any{"type": "object"},
	}}}
	newSession := &fakeSession{}
	var listMu sync.Mutex
	listCalls := 0
	newSession.list = func(context.Context) (*sdk.ListToolsResult, error) {
		listMu.Lock()
		defer listMu.Unlock()
		listCalls++
		name := "new"
		if listCalls > 1 {
			name = "fresh"
		}
		return &sdk.ListToolsResult{Tools: []*sdk.Tool{{
			Name:        name,
			InputSchema: map[string]any{"type": "object"},
		}}}, nil
	}

	changes := make(chan CatalogChange, 4)
	dials := 0
	client := newClient(func(_ context.Context, _ ServerConfig, notify notifications) (session, error) {
		dials++
		if dials == 1 {
			return old, nil
		}
		// A list-changed notification can arrive before the replacement is
		// installed. It must be replayed after installation.
		notify.tools(context.Background())
		return newSession, nil
	}, WithCatalogChangeHandler(func(change CatalogChange) {
		changes <- change
	}))
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := client.Reconnect(context.Background(), "test"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}

	select {
	case change := <-changes:
		if change.Server != "test" || change.Kind != CatalogTools || change.Err != nil {
			t.Fatalf("change = %+v, want a successful tools refresh", change)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not replay the pending catalog notification")
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"test_fresh"}) {
		t.Fatalf("tools = %v, want [test_fresh]", got)
	}
}

func TestCatalogLockWaitHonorsContext(t *testing.T) {
	sess := &fakeSession{tools: []*sdk.Tool{{
		Name:        "ok",
		InputSchema: map[string]any{"type": "object"},
	}}}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	srv, err := client.lookupServer("test")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	srv.lifecycle.Lock()
	defer srv.lifecycle.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := client.Resources(ctx, "test"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Resources error = %v, want context deadline", err)
	}
}

func TestPlainHTTPTrailingDotLoopbackRejected(t *testing.T) {
	if err := validateHTTPConfig(&ServerConfig{Name: "ok", URL: "http://localhost:9000/mcp"}); err != nil {
		t.Fatalf("localhost rejected: %v", err)
	}
	if err := validateHTTPConfig(&ServerConfig{Name: "dot", URL: "http://localhost.:9000/mcp"}); err == nil {
		t.Fatal("localhost. was accepted as a plain-http loopback endpoint")
	}
}

func TestRedactURLError(t *testing.T) {
	raw := "https://mcp.test/mcp?token=secret"
	err := fmt.Errorf("Post %q: boom", raw)
	safe := redactURLError(err, raw)
	if strings.Contains(safe.Error(), "secret") {
		t.Fatalf("error still contains the credential: %v", safe)
	}
	if !strings.Contains(safe.Error(), "mcp.test/mcp") {
		t.Fatalf("error lost the host: %v", safe)
	}
	if got := redactURL("https://user:pass@mcp.test/mcp?token=secret#fragment"); got != "https://mcp.test/mcp" {
		t.Fatalf("redactURL = %q, want https://mcp.test/mcp", got)
	}

	// net/http reports the serialized URL, which escapes a path that the
	// configured spelling leaves unescaped.
	serialized := fmt.Errorf("Post %q: boom", "https://mcp.test/a%20b?token=secret")
	safe = redactURLError(serialized, "https://mcp.test/a b?token=secret")
	if strings.Contains(safe.Error(), "secret") {
		t.Fatalf("serialized URL still contains the credential: %v", safe)
	}

	// net/http also strips a password from the URL in its error text.
	passwordRaw := "https://user:pass@mcp.test/a b?token=secret"
	passwordErr := fmt.Errorf("Post %q: boom", "https://user:***@mcp.test/a%20b?token=secret")
	safe = redactURLError(passwordErr, passwordRaw)
	if strings.Contains(safe.Error(), "secret") || strings.Contains(safe.Error(), "user:***@") {
		t.Fatalf("redacted user info or credential remains: %v", safe)
	}
	if !strings.Contains(safe.Error(), "mcp.test/a%20b") {
		t.Fatalf("error lost the host or path: %v", safe)
	}

	// Wrapping the error must not flatten its identity.
	base := errors.New("boom")
	redacted := redactURLError(fmt.Errorf("Post %q: %w", raw, base), raw)
	if !errors.Is(redacted, base) {
		t.Fatalf("redacted error lost the original chain: %v", redacted)
	}

	auth := fmt.Errorf("Post %q: %w", raw, &AuthRequiredError{Server: "s", StatusCode: http.StatusUnauthorized})
	safe = redactURLError(auth, raw)
	if strings.Contains(safe.Error(), "secret") {
		t.Fatalf("auth error still contains the credential: %v", safe)
	}
	if !errors.Is(safe, ErrAuthRequired) {
		t.Fatalf("error = %v, want ErrAuthRequired", safe)
	}
	var authErr *AuthRequiredError
	if !errors.As(safe, &authErr) {
		t.Fatalf("error = %T, want *AuthRequiredError", safe)
	}

	// A typed lookup must not recover the original URL-bearing error.
	urlErr := &url.Error{Op: "Post", URL: raw, Err: errors.New("boom")}
	safe = redactURLError(urlErr, raw)
	var sanitized *url.Error
	if !errors.As(safe, &sanitized) {
		t.Fatal("redacted error lost the URL error type")
	}
	if sanitized == urlErr {
		t.Fatal("redacted error exposed the original URL error")
	}
	if strings.Contains(sanitized.URL, "secret") {
		t.Fatalf("sanitized URL still contains the credential: %q", sanitized.URL)
	}

	// An error with no credential-bearing text is returned unchanged.
	plain := fmt.Errorf("connect: %w", &AuthRequiredError{Server: "s", StatusCode: http.StatusUnauthorized})
	if got := redactURLError(plain, raw); got != plain { //nolint:errorlint // identity is the assertion
		t.Fatalf("redactURLError replaced an error with no credential text: %v", got)
	}
}

func TestRedactingSessionRedactsCatalogErrors(t *testing.T) {
	raw := "https://mcp.test/mcp?token=secret"
	sess := &fakeSession{list: func(context.Context) (*sdk.ListToolsResult, error) {
		return nil, &url.Error{Op: "Post", URL: raw, Err: errors.New("boom")}
	}}
	wrapped := &redactingSession{session: sess, url: raw}

	_, err := wrapped.ListTools(context.Background(), nil)
	if err == nil {
		t.Fatal("expected a list error")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("list error still contains the credential: %v", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatal("redacted list error lost the URL error type")
	}
	if strings.Contains(urlErr.URL, "secret") {
		t.Fatalf("sanitized URL still contains the credential: %q", urlErr.URL)
	}
}

func TestConnectRedactsCatalogTransportErrors(t *testing.T) {
	raw := "https://mcp.test/mcp?token=secret"
	sess := &fakeSession{list: func(context.Context) (*sdk.ListToolsResult, error) {
		return nil, &url.Error{Op: "Post", URL: raw, Err: errors.New("boom")}
	}}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name: "test",
		URL:  raw,
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusFailed {
		t.Fatalf("statuses = %+v, want one failed status", statuses)
	}
	if strings.Contains(statuses[0].Err.Error(), "secret") {
		t.Fatalf("status error still contains the credential: %v", statuses[0].Err)
	}
	var urlErr *url.Error
	if !errors.As(statuses[0].Err, &urlErr) {
		t.Fatal("status error lost the URL error type")
	}
	if strings.Contains(urlErr.URL, "secret") {
		t.Fatalf("sanitized URL still contains the credential: %q", urlErr.URL)
	}
}

func TestConnectReportsRejectedSessionCloseError(t *testing.T) {
	listErr := errors.New("list failed")
	closeErr := &AuthRequiredError{Server: "test", StatusCode: http.StatusUnauthorized}
	sess := &fakeSession{
		closeErr: closeErr,
		list: func(context.Context) (*sdk.ListToolsResult, error) {
			return nil, listErr
		},
	}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "test",
		Command: "unused",
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d, want 1", len(statuses))
	}
	// The cleanup error is reported but must not change the status derived
	// from the setup failure.
	if statuses[0].Status != StatusFailed {
		t.Fatalf("status = %q, want failed", statuses[0].Status)
	}
	if !errors.Is(statuses[0].Err, listErr) {
		t.Fatalf("status error = %v, want the list error", statuses[0].Err)
	}
	if !errors.Is(statuses[0].Err, closeErr) {
		t.Fatalf("status error = %v, want the close error", statuses[0].Err)
	}
}

func TestConnectRegistersCanceledConfigurations(t *testing.T) {
	sess := &fakeSession{tools: []*sdk.Tool{{
		Name:        "ok",
		InputSchema: map[string]any{"type": "object"},
	}}}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	statuses, err := client.Connect(ctx, []ServerConfig{
		{Name: "a", Command: "unused"},
		{Name: "b", Command: "unused"},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %d, want 2", len(statuses))
	}
	for _, status := range statuses {
		if status.Status != StatusFailed {
			t.Fatalf("status = %q, want failed", status.Status)
		}
		if !errors.Is(status.Err, context.Canceled) {
			t.Fatalf("status error = %v, want context.Canceled", status.Err)
		}
	}

	// A canceled configuration stays registered, so a later Reconnect can
	// set it up without another Connect.
	if err := client.Reconnect(context.Background(), "b"); err != nil {
		t.Fatalf("reconnect canceled configuration: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"b_ok"}) {
		t.Fatalf("tools = %v, want [b_ok]", got)
	}
}
