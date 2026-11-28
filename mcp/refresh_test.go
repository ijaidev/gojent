package mcp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolsListChangedRefreshesCatalogWithoutChangingAgentTools(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	changes := make(chan CatalogChange, 4)
	client := newClient(
		inMemoryDial(map[string]*sdk.Server{"test": server}),
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	connectServer(t, client, "test")

	before, err := client.Tools()
	if err != nil {
		t.Fatalf("tools before: %v", err)
	}
	if got := toolNames(before); !equalStrings(got, []string{"test_echo"}) {
		t.Fatalf("tools before = %v, want [test_echo]", got)
	}

	model := &sequenceModel{responses: []*llm.Response{textResponse("done")}}
	host, err := agent.New(agent.Config{Name: "host", Model: model, Tools: before})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	addTextTool(server, "fresh", "A newly added tool.", echoHandler)

	change := waitCatalogChange(t, changes, CatalogTools, "test")
	if change.Err != nil {
		t.Fatalf("refresh error: %v", change.Err)
	}

	after, err := client.Tools()
	if err != nil {
		t.Fatalf("tools after: %v", err)
	}
	if got := toolNames(after); !equalStrings(got, []string{"test_echo", "test_fresh"}) {
		t.Fatalf("tools after = %v, want both tools", got)
	}
	if len(before) != 1 {
		t.Fatalf("previously returned tools = %d, want the old single-tool catalog", len(before))
	}

	if _, err := host.Generate(context.Background(), "hello"); err != nil {
		t.Fatalf("generate: %v", err)
	}
	requests := model.Requests()
	if len(requests) != 1 {
		t.Fatalf("model calls = %d, want 1", len(requests))
	}
	if got := definitionNames(requests[0].Tools); !equalStrings(got, []string{"test_echo"}) {
		t.Fatalf("running agent tools = %v, want only the tool list it was built with", got)
	}
}

func TestResourcesListChangedRefreshesCatalog(t *testing.T) {
	server := newContextServer()
	changes := make(chan CatalogChange, 4)
	client := newClient(
		inMemoryDial(map[string]*sdk.Server{"ctx": server}),
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	connectServer(t, client, "ctx")

	before, err := client.Resources(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("resources before: %v", err)
	}
	if len(before) != 3 {
		t.Fatalf("resources before = %d, want 3", len(before))
	}

	server.AddResource(&sdk.Resource{
		URI:      "test://resources/added",
		Name:     "added",
		MIMEType: "text/plain",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:      request.Params.URI,
			MIMEType: "text/plain",
			Text:     "added resource",
		}}}, nil
	})

	change := waitCatalogChange(t, changes, CatalogResources, "ctx")
	if change.Err != nil {
		t.Fatalf("refresh error: %v", change.Err)
	}

	after, err := client.Resources(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("resources after: %v", err)
	}
	if len(after) != 4 {
		t.Fatalf("resources after = %d, want 4", len(after))
	}
	added := findResource(t, after, "test://resources/added")
	if added.Server != "ctx" || added.Name != "added" {
		t.Fatalf("added resource = %+v", added)
	}

	templates, err := client.ResourceTemplates(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("templates after: %v", err)
	}
	if len(templates) != 2 {
		t.Fatalf("templates after = %d, want 2", len(templates))
	}
}

func TestPromptsListChangedRefreshesCatalog(t *testing.T) {
	server := newContextServer()
	changes := make(chan CatalogChange, 4)
	client := newClient(
		inMemoryDial(map[string]*sdk.Server{"ctx": server}),
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	connectServer(t, client, "ctx")

	before, err := client.Prompts(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("prompts before: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("prompts before = %d, want 2", len(before))
	}

	server.AddPrompt(&sdk.Prompt{
		Name:        "added",
		Description: "A newly added prompt.",
	}, func(context.Context, *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{{
			Role:    "user",
			Content: &sdk.TextContent{Text: "added"},
		}}}, nil
	})

	change := waitCatalogChange(t, changes, CatalogPrompts, "ctx")
	if change.Err != nil {
		t.Fatalf("refresh error: %v", change.Err)
	}

	after, err := client.Prompts(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("prompts after: %v", err)
	}
	if len(after) != 3 {
		t.Fatalf("prompts after = %d, want 3", len(after))
	}
	if prompt := findPrompt(t, after, "added"); prompt.Server != "ctx" {
		t.Fatalf("added prompt = %+v", prompt)
	}
}

func TestFailedCatalogRefreshKeepsPreviousCatalog(t *testing.T) {
	listFailure := errors.New("list failed")
	var calls atomic.Int32
	sess := &fakeSession{}
	sess.list = func(context.Context) (*sdk.ListToolsResult, error) {
		if calls.Add(1) == 1 {
			return &sdk.ListToolsResult{Tools: []*sdk.Tool{{
				Name:        "old",
				Description: "The previous catalog.",
				InputSchema: map[string]any{"type": "object"},
			}}}, nil
		}
		return nil, listFailure
	}

	changes := make(chan CatalogChange, 1)
	client := newClient(
		func(context.Context, ServerConfig, notifications) (session, error) {
			return sess, nil
		},
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	t.Cleanup(func() { _ = client.Close() })
	connectServer(t, client, "test")

	srv, err := client.lookupServer("test")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	client.refreshCatalog(context.Background(), srv, CatalogTools)

	var change CatalogChange
	select {
	case change = <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog refresh did not notify the host")
	}
	if !errors.Is(change.Err, listFailure) {
		t.Fatalf("refresh error = %v, want %v", change.Err, listFailure)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"test_old"}) {
		t.Fatalf("tools after failed refresh = %v, want the previous catalog", got)
	}
}

func TestCloseStopsCatalogNotifications(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	changes := make(chan CatalogChange, 4)
	client := newClient(
		inMemoryDial(map[string]*sdk.Server{"test": server}),
		WithCatalogChangeHandler(func(change CatalogChange) { changes <- change }),
	)
	connectServer(t, client, "test")
	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	addTextTool(server, "after-close", "Added after close.", echoHandler)
	select {
	case change := <-changes:
		t.Fatalf("catalog notification after close: %+v", change)
	case <-time.After(100 * time.Millisecond):
	}
}

func connectServer(t *testing.T, client *Client, name string) {
	t.Helper()
	statuses, err := client.Connect(context.Background(), []ServerConfig{{Name: name, Command: "unused"}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusConnected {
		t.Fatalf("statuses = %+v", statuses)
	}
}

func waitCatalogChange(t *testing.T, changes <-chan CatalogChange, kind CatalogKind, server string) CatalogChange {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case change := <-changes:
			if change.Kind == kind && change.Server == server {
				return change
			}
		case <-timeout:
			t.Fatalf("timed out waiting for a %s catalog change from %q", kind, server)
		}
	}
}
