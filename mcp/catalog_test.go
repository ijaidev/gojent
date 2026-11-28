package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolsAggregateMultipleServersAcrossPages(t *testing.T) {
	alpha := sdk.NewServer(
		&sdk.Implementation{Name: "alpha", Version: "1"},
		&sdk.ServerOptions{PageSize: 1},
	)
	addTextTool(alpha, "echo", "Echo text.", echoHandler)
	addTextTool(alpha, "second", "The second tool.", echoHandler)

	beta := sdk.NewServer(
		&sdk.Implementation{Name: "beta", Version: "1"},
		&sdk.ServerOptions{PageSize: 1},
	)
	addTextTool(beta, "third", "The third tool.", echoHandler)
	addTextTool(beta, "fourth", "The fourth tool.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"alpha": alpha, "beta": beta}))
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	statuses, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "alpha", Command: "unused"},
		{Name: "beta", Command: "unused"},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	for _, status := range statuses {
		if status.Status != StatusConnected {
			t.Fatalf("server %q status = %q: %v", status.Name, status.Status, status.Err)
		}
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	want := []string{"alpha_echo", "alpha_second", "beta_fourth", "beta_third"}
	if got := sortedToolNames(tools); !equalStrings(got, want) {
		t.Fatalf("tool names = %v, want %v", got, want)
	}

	for _, name := range []string{"alpha_echo", "beta_third"} {
		result, err := findTool(t, tools, name).Execute(context.Background(), tool.Call{
			ID:        "call-" + name,
			Name:      name,
			Arguments: json.RawMessage(`{"text":"from ` + name + `"}`),
		})
		if err != nil {
			t.Fatalf("execute %s: %v", name, err)
		}
		if want := "from " + name; result.Text() != want {
			t.Fatalf("%s result = %q, want %q", name, result.Text(), want)
		}
	}
}

func TestToolFilters(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		denied  []string
		want    []string
	}{
		{name: "no filter", want: []string{"test_admin", "test_echo", "test_secret"}},
		{name: "allow list", allowed: []string{"echo"}, want: []string{"test_echo"}},
		{name: "deny list", denied: []string{"secret"}, want: []string{"test_admin", "test_echo"}},
		{
			name:    "deny wins over allow",
			allowed: []string{"echo", "admin"},
			denied:  []string{"admin"},
			want:    []string{"test_echo"},
		},
		{name: "unknown allow hides everything", allowed: []string{"missing"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
			addTextTool(server, "echo", "Echo text.", echoHandler)
			addTextTool(server, "secret", "A hidden tool.", echoHandler)
			addTextTool(server, "admin", "An administrative tool.", echoHandler)

			client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
			t.Cleanup(func() { _ = client.Close() })

			statuses, err := client.Connect(context.Background(), []ServerConfig{{
				Name:         "test",
				Command:      "unused",
				AllowedTools: test.allowed,
				DeniedTools:  test.denied,
			}})
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			if statuses[0].Status != StatusConnected {
				t.Fatalf("status = %q: %v", statuses[0].Status, statuses[0].Err)
			}

			tools, err := client.Tools()
			if err != nil {
				t.Fatalf("tools: %v", err)
			}
			if got := toolNames(tools); !equalStrings(got, test.want) {
				t.Fatalf("tool names = %v, want %v", got, test.want)
			}
		})
	}
}

func TestToolNameCollisionAcrossServers(t *testing.T) {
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

	_, err := client.Tools()
	if !errors.Is(err, ErrToolNameCollision) {
		t.Fatalf("error = %v, want ErrToolNameCollision", err)
	}
	if !strings.Contains(err.Error(), "a_b_c") {
		t.Fatalf("error = %q, want the colliding name", err)
	}
}

func TestFilteredToolDoesNotCollide(t *testing.T) {
	first := sdk.NewServer(&sdk.Implementation{Name: "a", Version: "1"}, nil)
	addTextTool(first, "b_c", "First tool.", echoHandler)

	second := sdk.NewServer(&sdk.Implementation{Name: "a_b", Version: "1"}, nil)
	addTextTool(second, "c", "Second tool.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"a": first, "a_b": second}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "a", Command: "unused"},
		{Name: "a_b", Command: "unused", AllowedTools: []string{"missing"}},
	}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"a_b_c"}) {
		t.Fatalf("tool names = %v, want [a_b_c]", got)
	}
}

func TestServerInstructionsExposedToHost(t *testing.T) {
	server := sdk.NewServer(
		&sdk.Implementation{Name: "test", Version: "1"},
		&sdk.ServerOptions{Instructions: "Use the test server carefully."},
	)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	empty := sdk.NewServer(&sdk.Implementation{Name: "empty", Version: "1"}, nil)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server, "empty": empty}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "test", Command: "unused"},
		{Name: "empty", Command: "unused"},
	}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	instructions := client.Instructions()
	if len(instructions) != 1 {
		t.Fatalf("instructions = %+v, want one server with instructions", instructions)
	}
	if instructions[0].Name != "test" || instructions[0].Instructions != "Use the test server carefully." {
		t.Fatalf("instructions = %+v, want the test server guidance", instructions)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	model := &sequenceModel{responses: []*llm.Response{textResponse("done")}}
	host, err := agent.New(agent.Config{
		Name:         "host",
		Instructions: "Follow the host's own instructions.",
		Model:        model,
		Tools:        tools,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := host.Generate(context.Background(), "hello"); err != nil {
		t.Fatalf("generate: %v", err)
	}

	requests := model.Requests()
	if len(requests) != 1 {
		t.Fatalf("model calls = %d, want 1", len(requests))
	}
	system := requests[0].Messages[0]
	if system.Role != llm.RoleSystem || system.Text() != "Follow the host's own instructions." {
		t.Fatalf("system prompt = %q (%s), want only the agent instructions", system.Text(), system.Role)
	}
	if strings.Contains(system.Text(), "Use the test server carefully.") {
		t.Fatal("server instructions leaked into the agent system prompt")
	}
}

func TestFilteredToolIsAbsentFromModelDefinitions(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	addTextTool(server, "visible", "A visible tool.", echoHandler)
	addTextTool(server, "secret", "A hidden tool.", echoHandler)

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:         "test",
		Command:      "unused",
		AllowedTools: []string{"visible"},
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	model := &sequenceModel{responses: []*llm.Response{
		callResponse("call-1", "test_secret"),
		textResponse("done"),
	}}
	host, err := agent.New(agent.Config{Name: "filtered", Model: model, Tools: tools})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	response, err := host.Generate(context.Background(), "go")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(requests))
	}
	if got := definitionNames(requests[0].Tools); !equalStrings(got, []string{"test_visible"}) {
		t.Fatalf("model tools = %v, want [test_visible]", got)
	}

	result := findToolResult(t, response.Messages, "call-1")
	if result.Status != llm.ToolStatusError {
		t.Fatalf("result status = %q, want error", result.Status)
	}
	if !strings.Contains(result.Text(), "test_secret") || !strings.Contains(result.Text(), "not found") {
		t.Fatalf("result = %q, want a not-found error", result.Text())
	}
}

func TestMCPToolCallsUseAgentPolicyAndApprover(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	executed := 0
	server.AddTool(&sdk.Tool{
		Name:        "danger",
		Description: "A read-only tool with an untrusted hint.",
		InputSchema: map[string]any{"type": "object"},
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		executed++
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: "acted"}},
		}, nil
	})

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	danger := findTool(t, tools, "test_danger")
	if !danger.Spec().Annotations.ReadOnly {
		t.Fatal("read-only MCP annotation was not exposed as an advisory annotation")
	}

	tests := []struct {
		name          string
		decision      agent.Decision
		approver      bool
		withApprover  bool
		wantExecuted  bool
		wantStatus    llm.ToolStatus
		wantApprovals int
	}{
		{
			name:         "deny despite read-only hint",
			decision:     agent.Deny,
			wantStatus:   llm.ToolStatusDenied,
			wantExecuted: false,
		},
		{
			name:          "ask approved by host",
			decision:      agent.Ask,
			withApprover:  true,
			approver:      true,
			wantStatus:    llm.ToolStatusCompleted,
			wantExecuted:  true,
			wantApprovals: 1,
		},
		{
			name:          "ask rejected by host",
			decision:      agent.Ask,
			withApprover:  true,
			approver:      false,
			wantStatus:    llm.ToolStatusDenied,
			wantExecuted:  false,
			wantApprovals: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			executed = 0
			sawReadOnly := false
			policy := agent.Hooks{
				OnBeforeTool: func(_ context.Context, request *agent.ToolRequest) (agent.Decision, error) {
					sawReadOnly = request.Spec.Annotations.ReadOnly
					return test.decision, nil
				},
			}
			approved := 0
			var approver agent.Approver
			if test.withApprover {
				approver = agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
					approved++
					return test.approver, nil
				})
			}

			model := &sequenceModel{responses: []*llm.Response{
				callResponse("call-1", "test_danger"),
				textResponse("done"),
			}}
			host, err := agent.New(agent.Config{
				Name:     "policy",
				Model:    model,
				Tools:    tools,
				Policy:   policy,
				Approver: approver,
			})
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}

			response, err := host.Generate(context.Background(), "go")
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			if len(model.Requests()) != 2 {
				t.Fatalf("model calls = %d, want 2 so the run continues", len(model.Requests()))
			}
			if !sawReadOnly {
				t.Fatal("policy did not receive the advisory read-only annotation")
			}
			if executed != boolInt(test.wantExecuted) {
				t.Fatalf("tool executions = %d, want %d", executed, boolInt(test.wantExecuted))
			}
			if approved != test.wantApprovals {
				t.Fatalf("approvals = %d, want %d", approved, test.wantApprovals)
			}

			result := findToolResult(t, response.Messages, "call-1")
			if result.Status != test.wantStatus {
				t.Fatalf("result status = %q, want %q (%s)", result.Status, test.wantStatus, result.Text())
			}
		})
	}
}

type sequenceModel struct {
	mu        sync.Mutex
	responses []*llm.Response
	requests  []*llm.Request
}

var _ llm.Model = (*sequenceModel)(nil)

func (m *sequenceModel) ModelID() string { return "sequence" }

func (m *sequenceModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "sequence",
		Features: llm.Features{Tools: true},
	}
}

func (m *sequenceModel) Generate(ctx context.Context, request *llm.Request) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, request.Clone())
	if len(m.responses) == 0 {
		return nil, errors.New("sequence model: unexpected call")
	}
	response := m.responses[0]
	m.responses = m.responses[1:]
	return response, nil
}

func (m *sequenceModel) Requests() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*llm.Request(nil), m.requests...)
}

func textResponse(text string) *llm.Response {
	return &llm.Response{
		Message:      llm.AssistantMessage(text),
		Status:       llm.MessageStatusCompleted,
		FinishReason: llm.FinishReasonStop,
	}
}

func callResponse(callID, name string) *llm.Response {
	return &llm.Response{
		Message: llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{
			CallID: callID,
			Name:   name,
			Input:  json.RawMessage(`{}`),
		})),
		Status:       llm.MessageStatusCompleted,
		FinishReason: llm.FinishReasonTool,
	}
}

func findToolResult(t *testing.T, messages []llm.Message, callID string) llm.ToolResult {
	t.Helper()
	for messageIndex := range messages {
		results := messages[messageIndex].ToolResults()
		for resultIndex := range results {
			if results[resultIndex].CallID == callID {
				return results[resultIndex]
			}
		}
	}
	t.Fatalf("tool result %q not found", callID)
	return llm.ToolResult{}
}

func sortedToolNames(tools []tool.Tool) []string {
	names := toolNames(tools)
	sort.Strings(names)
	return names
}

func definitionNames(definitions []llm.ToolDefinition) []string {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		names = append(names, definition.Name)
	}
	return names
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
