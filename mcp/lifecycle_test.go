package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeSession struct {
	mu           sync.Mutex
	closed       bool
	closeCalls   int
	closeErr     error
	closeStarted chan struct{}
	closeRelease chan struct{}
	startOnce    sync.Once
	list         func(context.Context) (*sdk.ListToolsResult, error)
	call         func(context.Context, *sdk.CallToolParams) (*sdk.CallToolResult, error)
	tools        []*sdk.Tool
	initialize   *sdk.InitializeResult
}

func (f *fakeSession) ListTools(ctx context.Context, _ *sdk.ListToolsParams) (*sdk.ListToolsResult, error) {
	if f.list != nil {
		return f.list(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &sdk.ListToolsResult{Tools: append([]*sdk.Tool(nil), f.tools...)}, nil
}

func (f *fakeSession) CallTool(ctx context.Context, params *sdk.CallToolParams) (*sdk.CallToolResult, error) {
	if f.call != nil {
		return f.call(ctx, params)
	}
	return &sdk.CallToolResult{}, nil
}

func (f *fakeSession) ListResources(context.Context, *sdk.ListResourcesParams) (*sdk.ListResourcesResult, error) {
	return &sdk.ListResourcesResult{}, nil
}

func (f *fakeSession) ListResourceTemplates(context.Context, *sdk.ListResourceTemplatesParams) (*sdk.ListResourceTemplatesResult, error) {
	return &sdk.ListResourceTemplatesResult{}, nil
}

func (f *fakeSession) ReadResource(context.Context, *sdk.ReadResourceParams) (*sdk.ReadResourceResult, error) {
	return &sdk.ReadResourceResult{}, nil
}

func (f *fakeSession) ListPrompts(context.Context, *sdk.ListPromptsParams) (*sdk.ListPromptsResult, error) {
	return &sdk.ListPromptsResult{}, nil
}

func (f *fakeSession) GetPrompt(context.Context, *sdk.GetPromptParams) (*sdk.GetPromptResult, error) {
	return &sdk.GetPromptResult{}, nil
}

func (f *fakeSession) InitializeResult() *sdk.InitializeResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.initialize != nil {
		return f.initialize
	}
	return &sdk.InitializeResult{ProtocolVersion: "2026-07-28"}
}

func (f *fakeSession) Close() error {
	f.mu.Lock()
	f.closeCalls++
	started := f.closeStarted
	release := f.closeRelease
	err := f.closeErr
	f.mu.Unlock()

	if started != nil {
		f.startOnce.Do(func() { close(started) })
	}
	if release != nil {
		<-release
	}

	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return err
}

func (f *fakeSession) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeSession) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closeCalls
}

func TestCloseWaitsForInFlightConnect(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	sess := &fakeSession{}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		close(started)
		<-release
		return sess, nil
	})
	client.closeStarted = make(chan struct{}, 1)

	type connectResult struct {
		statuses []ServerStatus
		err      error
	}
	connectDone := make(chan connectResult, 1)
	go func() {
		statuses, err := client.Connect(context.Background(), []ServerConfig{{
			Name:    "slow",
			Command: "unused",
		}})
		connectDone <- connectResult{statuses: statuses, err: err}
	}()
	<-started

	closeDone := make(chan error, 1)
	go func() { closeDone <- client.Close() }()
	<-client.closeStarted
	// Release the dial only after Close has set the closed state and canceled
	// setup. Otherwise the dial can resume before shutdown is visible.
	<-client.setupCtx.Done()

	close(release)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after setup finished")
	}

	var connected connectResult
	select {
	case connected = <-connectDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not return after setup finished")
	}
	if connected.err != nil {
		t.Fatalf("connect: %v", connected.err)
	}
	if len(connected.statuses) != 1 {
		t.Fatalf("statuses = %d, want 1", len(connected.statuses))
	}
	if connected.statuses[0].Status != StatusFailed {
		t.Fatalf("status = %q, want failed", connected.statuses[0].Status)
	}
	if !errors.Is(connected.statuses[0].Err, ErrClientClosed) {
		t.Fatalf("status error = %v, want ErrClientClosed", connected.statuses[0].Err)
	}
	if !sess.isClosed() {
		t.Fatal("session created during shutdown was still open when Close returned")
	}
}

// closeProbeSession records whether Connect holds the server's lifecycle lock
// when it closes a session that failed setup.
type closeProbeSession struct {
	fakeSession
	client    *Client
	closeLock bool
}

func (s *closeProbeSession) Close() error {
	s.client.mu.RLock()
	srv := s.client.byName["test"]
	s.client.mu.RUnlock()
	if srv != nil {
		srv.lifecycle.init()
		s.closeLock = len(srv.lifecycle.ch) != 0
	}
	return s.fakeSession.Close()
}

func TestConnectClosesFailedSessionOutsideLifecycle(t *testing.T) {
	sess := &closeProbeSession{}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	sess.client = client
	sess.list = func(context.Context) (*sdk.ListToolsResult, error) {
		return nil, errors.New("list failed")
	}
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "test",
		Command: "unused",
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusFailed {
		t.Fatalf("statuses = %+v, want one failed status", statuses)
	}
	if sess.closeLock {
		t.Fatal("Connect closed the failed session while holding lifecycle")
	}
	if !sess.isClosed() {
		t.Fatal("failed session was not closed")
	}
}

func TestReconnectWaitsForInitialSetup(t *testing.T) {
	initial := &fakeSession{tools: []*sdk.Tool{{
		Name:        "initial",
		InputSchema: map[string]any{"type": "object"},
	}}}
	replacement := &fakeSession{tools: []*sdk.Tool{{
		Name:        "replacement",
		InputSchema: map[string]any{"type": "object"},
	}}}
	firstDial := make(chan struct{})
	secondDial := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		select {
		case <-firstDial:
			close(secondDial)
			return replacement, nil
		default:
			close(firstDial)
			<-releaseFirst
			return initial, nil
		}
	})
	client.reconnectWaiting = make(chan struct{}, 1)
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(release)

	connectDone := make(chan error, 1)
	go func() {
		_, err := client.Connect(context.Background(), []ServerConfig{{
			Name:    "test",
			Command: "unused",
		}})
		connectDone <- err
	}()
	<-firstDial

	reconnectDone := make(chan error, 1)
	go func() { reconnectDone <- client.Reconnect(context.Background(), "test") }()

	select {
	case <-client.reconnectWaiting:
	case <-time.After(5 * time.Second):
		t.Fatal("Reconnect did not reach the setup wait")
	}

	// Observe while setup is still blocked. A missing setup wait reaches the
	// replacement dial immediately, so a bounded wait catches it instead of
	// racing a single nonblocking probe.
	select {
	case <-secondDial:
		t.Fatal("Reconnect dialed before the initial setup finished")
	case <-time.After(200 * time.Millisecond):
	}

	release()
	if err := <-connectDone; err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := <-reconnectDone; err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	if !initial.isClosed() {
		t.Fatal("initial session was not closed by Reconnect")
	}
	if replacement.isClosed() {
		t.Fatal("replacement session was closed")
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"test_replacement"}) {
		t.Fatalf("tools = %v, want [test_replacement]", got)
	}
}

func TestReconnectWaitHonorsContext(t *testing.T) {
	initial := &fakeSession{tools: []*sdk.Tool{{
		Name:        "initial",
		InputSchema: map[string]any{"type": "object"},
	}}}
	replacement := &fakeSession{tools: []*sdk.Tool{{
		Name:        "replacement",
		InputSchema: map[string]any{"type": "object"},
	}}}
	releaseDial := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDial) }) }
	dialStarted := make(chan struct{}, 1)
	var mu sync.Mutex
	dials := 0
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		mu.Lock()
		dials++
		n := dials
		mu.Unlock()
		if n == 1 {
			return initial, nil
		}
		select {
		case dialStarted <- struct{}{}:
		default:
		}
		<-releaseDial
		return replacement, nil
	})
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(release)

	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "test",
		Command: "unused",
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	firstDone := make(chan error, 1)
	go func() { firstDone <- client.Reconnect(context.Background(), "test") }()
	<-dialStarted

	// The first reconnect holds the serialization lock while dialing. A second
	// caller must return on its own deadline instead of blocking on a mutex.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	secondDone := make(chan error, 1)
	go func() { secondDone <- client.Reconnect(ctx, "test") }()
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second reconnect error = %v, want context deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second Reconnect blocked on the serialization lock")
	}

	release()
	if err := <-firstDone; err != nil {
		t.Fatalf("first reconnect: %v", err)
	}
}

func TestConcurrentCloseWaitsForShutdown(t *testing.T) {
	closeFailure := errors.New("close failed")
	sess := &fakeSession{
		closeErr:     closeFailure,
		closeStarted: make(chan struct{}),
		closeRelease: make(chan struct{}),
	}
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		return sess, nil
	})
	client.closeStarted = make(chan struct{}, 2)
	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "test",
		Command: "unused",
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	first := make(chan error, 1)
	go func() { first <- client.Close() }()
	<-sess.closeStarted
	<-client.closeStarted

	second := make(chan error, 1)
	go func() { second <- client.Close() }()
	<-client.closeStarted

	close(sess.closeRelease)
	for name, done := range map[string]chan error{"first": first, "second": second} {
		select {
		case err := <-done:
			if !errors.Is(err, closeFailure) {
				t.Fatalf("%s close error = %v, want %v", name, err, closeFailure)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s Close did not return", name)
		}
	}
	if got := sess.calls(); got != 1 {
		t.Fatalf("session Close calls = %d, want 1", got)
	}
}

func TestReconnectReplacesSession(t *testing.T) {
	oldSession := &fakeSession{tools: []*sdk.Tool{{
		Name:        "old",
		InputSchema: map[string]any{"type": "object"},
	}}}
	newSession := &fakeSession{tools: []*sdk.Tool{{
		Name:        "new",
		InputSchema: map[string]any{"type": "object"},
	}}}

	var mu sync.Mutex
	dials := 0
	oldClosedBeforeDial := false
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		mu.Lock()
		defer mu.Unlock()
		dials++
		if dials == 1 {
			return oldSession, nil
		}
		oldClosedBeforeDial = oldSession.isClosed()
		return newSession, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := client.Reconnect(context.Background(), "test"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}

	if !oldClosedBeforeDial {
		t.Fatal("reconnect dialed the replacement before closing the old session")
	}
	if !oldSession.isClosed() || oldSession.calls() != 1 {
		t.Fatalf("old session closed = %t, close calls = %d; want closed once", oldSession.isClosed(), oldSession.calls())
	}
	if newSession.isClosed() {
		t.Fatal("new session is closed after reconnect")
	}

	servers, err := client.snapshotServers()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(servers) != 1 {
		t.Fatalf("servers = %d, want exactly one", len(servers))
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"test_new"}) {
		t.Fatalf("tools = %v, want [test_new]", got)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if !newSession.isClosed() || newSession.calls() != 1 {
		t.Fatalf("new session closed = %t, close calls = %d; want closed once", newSession.isClosed(), newSession.calls())
	}
}

func TestReconnectRefreshesToolCatalog(t *testing.T) {
	server := sdk.NewServer(
		&sdk.Implementation{Name: "test", Version: "1"},
		&sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{
			Tools: &sdk.ToolCapabilities{ListChanged: false},
		}},
	)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	other := sdk.NewServer(&sdk.Implementation{Name: "other", Version: "1"}, nil)
	addTextTool(other, "echo", "Echo text.", echoHandler)

	baseDial := inMemoryDial(map[string]*sdk.Server{"test": server, "other": other})
	var mu sync.Mutex
	var testSessions []session
	dial := func(ctx context.Context, config ServerConfig, notify notifications) (session, error) {
		sess, err := baseDial(ctx, config, notify)
		if err == nil && config.Name == "test" {
			mu.Lock()
			testSessions = append(testSessions, sess)
			mu.Unlock()
		}
		return sess, err
	}
	client := newClient(dial)
	t.Cleanup(func() { _ = client.Close() })
	statuses, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "test", Command: "unused"},
		{Name: "other", Command: "unused"},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	for _, status := range statuses {
		if status.Status != StatusConnected {
			t.Fatalf("server %q status = %q: %v", status.Name, status.Status, status.Err)
		}
	}

	server.RemoveTools("echo")
	addTextTool(server, "fresh", "The refreshed tool.", echoHandler)
	if err := client.Reconnect(context.Background(), "test"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	mu.Lock()
	oldSession := testSessions[0]
	mu.Unlock()
	if _, err := oldSession.ListTools(context.Background(), &sdk.ListToolsParams{}); err == nil {
		t.Fatal("old session is still usable after reconnect")
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"test_fresh", "other_echo"}) {
		t.Fatalf("tools = %v, want [test_fresh other_echo]", got)
	}
	result, err := findTool(t, tools, "test_fresh").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "test_fresh",
		Arguments: json.RawMessage(`{"text":"reconnected"}`),
	})
	if err != nil {
		t.Fatalf("execute refreshed tool: %v", err)
	}
	if result.Text() != "reconnected" {
		t.Fatalf("result = %q, want reconnected", result.Text())
	}

	// The untouched server must remain usable across the reconnect.
	result, err = findTool(t, tools, "other_echo").Execute(context.Background(), tool.Call{
		ID:        "call-2",
		Name:      "other_echo",
		Arguments: json.RawMessage(`{"text":"still here"}`),
	})
	if err != nil {
		t.Fatalf("execute other server tool: %v", err)
	}
	if result.Text() != "still here" {
		t.Fatalf("result = %q, want still here", result.Text())
	}
}

func TestCloseCancelsInFlightCall(t *testing.T) {
	started := make(chan struct{})
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "wait",
		Description: "Waits for cancellation.",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}

	waitTool := findTool(t, tools, "test_wait")
	callDone := make(chan error, 1)
	go func() {
		_, err := waitTool.Execute(context.Background(), tool.Call{
			ID:        "call-1",
			Name:      "test_wait",
			Arguments: json.RawMessage(`{}`),
		})
		callDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tool handler did not start")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- client.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return while a call was in flight")
	}
	select {
	case err := <-callDone:
		if err == nil {
			t.Fatal("in-flight call succeeded after close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call did not return after close")
	}
}

func TestClosedServerLeavesOtherServersUsable(t *testing.T) {
	first := sdk.NewServer(&sdk.Implementation{Name: "first", Version: "1"}, nil)
	addTextTool(first, "echo", "Echo text.", echoHandler)
	second := sdk.NewServer(&sdk.Implementation{Name: "second", Version: "1"}, nil)
	addTextTool(second, "echo", "Echo text.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"first": first, "second": second}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "first", Command: "unused"},
		{Name: "second", Command: "unused"},
	}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	firstServer, err := client.lookupServer("first")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	firstServer.mu.RLock()
	firstSession := firstServer.session
	firstServer.mu.RUnlock()
	if err := firstSession.Close(); err != nil {
		t.Fatalf("close first session: %v", err)
	}

	if _, err := findTool(t, tools, "first_echo").Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "first_echo",
		Arguments: json.RawMessage(`{"text":"gone"}`),
	}); err == nil {
		t.Fatal("call to the closed server succeeded")
	}

	result, err := findTool(t, tools, "second_echo").Execute(context.Background(), tool.Call{
		ID:        "call-2",
		Name:      "second_echo",
		Arguments: json.RawMessage(`{"text":"isolated"}`),
	})
	if err != nil {
		t.Fatalf("call to the healthy server: %v", err)
	}
	if result.Text() != "isolated" {
		t.Fatalf("result = %q, want isolated", result.Text())
	}
}
