package mcp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolOriginReturnsExactServerAndToolNames(t *testing.T) {
	tests := []struct {
		name       string
		server     string
		tool       string
		normalized string
	}{
		{
			name:       "underscores",
			server:     "my_server",
			tool:       "run_check",
			normalized: "my_server_run_check",
		},
		{
			name:       "case and punctuation",
			server:     "Ops.Team",
			tool:       "check-status.v2",
			normalized: "ops_team_check-status_v2",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := sdk.NewServer(&sdk.Implementation{Name: test.server, Version: "1"}, nil)
			addTextTool(server, test.tool, "Test tool.", echoHandler)

			client := newClient(inMemoryDial(map[string]*sdk.Server{test.server: server}))
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Errorf("client.Close: %v", err)
				}
			})
			connectServer(t, client, test.server)

			tools, err := client.Tools()
			if err != nil {
				t.Fatalf("tools: %v", err)
			}
			if got := toolNames(tools); !equalStrings(got, []string{test.normalized}) {
				t.Fatalf("tool names = %v, want [%s]", got, test.normalized)
			}

			serverName, toolName, ok := client.ToolOrigin(test.normalized)
			if !ok {
				t.Fatalf("origin for %q not found", test.normalized)
			}
			if serverName != test.server || toolName != test.tool {
				t.Fatalf("origin = (%q, %q), want (%q, %q)", serverName, toolName, test.server, test.tool)
			}
		})
	}
}

func TestToolOriginReportsNotFound(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "visible", "A visible tool.", echoHandler)
	addTextTool(server, "hidden", "A filtered tool.", echoHandler)
	addTextTool(server, "denied", "A denied tool.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:         "test",
		Command:      "unused",
		AllowedTools: []string{"visible", "denied"},
		DeniedTools:  []string{"denied"},
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	for _, name := range []string{
		"test_missing",   // no tool produces this name
		"test_hidden",    // outside the allow list
		"test_denied",    // denied even though allowed
		"visible",        // raw names are not normalized names
		"test_visible_x", // suffix of an exposed name
	} {
		if serverName, toolName, ok := client.ToolOrigin(name); ok {
			t.Fatalf("origin for %q = (%q, %q), want not found", name, serverName, toolName)
		}
	}

	if serverName, toolName, ok := client.ToolOrigin("test_visible"); !ok {
		t.Fatal("origin for the exposed tool not found")
	} else if serverName != "test" || toolName != "visible" {
		t.Fatalf("origin = (%q, %q), want (test, visible)", serverName, toolName)
	}
}

func TestToolOriginReportsAmbiguousName(t *testing.T) {
	first := sdk.NewServer(&sdk.Implementation{Name: "a", Version: "1"}, nil)
	addTextTool(first, "b_c", "First tool.", echoHandler)
	second := sdk.NewServer(&sdk.Implementation{Name: "a_b", Version: "1"}, nil)
	addTextTool(second, "c", "Second tool.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"a": first, "a_b": second}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "a", Command: "unused"},
		{Name: "a_b", Command: "unused"},
	}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := client.Tools(); !errors.Is(err, ErrToolNameCollision) {
		t.Fatalf("tools error = %v, want ErrToolNameCollision", err)
	}
	if serverName, toolName, ok := client.ToolOrigin("a_b_c"); ok {
		t.Fatalf("origin for ambiguous name = (%q, %q), want not found", serverName, toolName)
	}
}

func TestToolOriginTracksListChangedRefresh(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "old", "The previous tool.", echoHandler)

	changes := make(chan CatalogChange, 4)
	client := newClient(
		inMemoryDial(map[string]*sdk.Server{"test": server}),
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	t.Cleanup(func() { _ = client.Close() })
	connectServer(t, client, "test")

	assertToolOrigin(t, client, "test_old", "test", "old", true)

	server.RemoveTools("old")
	change := waitCatalogChange(t, changes, CatalogTools, "test")
	if change.Err != nil {
		t.Fatalf("refresh error: %v", change.Err)
	}
	assertToolOrigin(t, client, "test_old", "", "", false)

	addTextTool(server, "fresh", "A newly added tool.", echoHandler)
	change = waitCatalogChange(t, changes, CatalogTools, "test")
	if change.Err != nil {
		t.Fatalf("refresh error: %v", change.Err)
	}
	assertToolOrigin(t, client, "test_old", "", "", false)
	assertToolOrigin(t, client, "test_fresh", "test", "fresh", true)
}

func TestToolOriginTracksReconnect(t *testing.T) {
	oldSession := &fakeSession{tools: []*sdk.Tool{{
		Name:        "old",
		InputSchema: map[string]any{"type": "object"},
	}}}
	newSession := &fakeSession{tools: []*sdk.Tool{{
		Name:        "fresh",
		InputSchema: map[string]any{"type": "object"},
	}}}

	var dials atomic.Int32
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		if dials.Add(1) == 1 {
			return oldSession, nil
		}
		return newSession, nil
	})
	t.Cleanup(func() { _ = client.Close() })
	connectServer(t, client, "test")

	assertToolOrigin(t, client, "test_old", "test", "old", true)

	if err := client.Reconnect(context.Background(), "test"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	assertToolOrigin(t, client, "test_old", "", "", false)
	assertToolOrigin(t, client, "test_fresh", "test", "fresh", true)
}

func TestToolOriginReportsDisconnectedServerAsNotFound(t *testing.T) {
	oldSession := &fakeSession{tools: []*sdk.Tool{{
		Name:        "old",
		InputSchema: map[string]any{"type": "object"},
	}}}
	reconnectFailure := errors.New("reconnect failed")

	var dials atomic.Int32
	client := newClient(func(context.Context, ServerConfig, notifications) (session, error) {
		if dials.Add(1) == 1 {
			return oldSession, nil
		}
		return nil, reconnectFailure
	})
	t.Cleanup(func() { _ = client.Close() })
	connectServer(t, client, "test")

	assertToolOrigin(t, client, "test_old", "test", "old", true)

	if err := client.Reconnect(context.Background(), "test"); !errors.Is(err, reconnectFailure) {
		t.Fatalf("reconnect error = %v, want %v", err, reconnectFailure)
	}
	assertToolOrigin(t, client, "test_old", "", "", false)
}

func TestToolOriginReportsClosedClientAsNotFound(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	connectServer(t, client, "test")
	assertToolOrigin(t, client, "test_echo", "test", "echo", true)

	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertToolOrigin(t, client, "test_echo", "", "", false)

	var nilClient *Client
	if serverName, toolName, ok := nilClient.ToolOrigin("test_echo"); ok {
		t.Fatalf("origin on a nil client = (%q, %q), want not found", serverName, toolName)
	}
}

func TestToolOriginSafeDuringCatalogRefresh(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	changes := make(chan CatalogChange, 4)
	client := newClient(
		inMemoryDial(map[string]*sdk.Server{"test": server}),
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("client.Close: %v", err)
		}
	})
	connectServer(t, client, "test")

	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for range 100 {
				client.ToolOrigin("test_echo")
				if _, err := client.Tools(); err != nil {
					t.Errorf("client.Tools: %v", err)
				}
			}
		}()
	}
	close(start)

	addTextTool(server, "fresh", "A newly added tool.", echoHandler)
	change := waitCatalogChange(t, changes, CatalogTools, "test")
	if change.Err != nil {
		t.Fatalf("refresh error: %v", change.Err)
	}
	readers.Wait()

	assertToolOrigin(t, client, "test_echo", "test", "echo", true)
	assertToolOrigin(t, client, "test_fresh", "test", "fresh", true)
}

func assertToolOrigin(t *testing.T, client *Client, name, wantServer, wantTool string, wantOK bool) {
	t.Helper()
	serverName, toolName, ok := client.ToolOrigin(name)
	if ok != wantOK {
		t.Fatalf("origin for %q ok = %v, want %v (got (%q, %q))", name, ok, wantOK, serverName, toolName)
	}
	if !wantOK {
		return
	}
	if serverName != wantServer || toolName != wantTool {
		t.Fatalf("origin for %q = (%q, %q), want (%q, %q)", name, serverName, toolName, wantServer, wantTool)
	}
}
