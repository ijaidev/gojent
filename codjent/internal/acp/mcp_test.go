package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

// TestMCPHelperProcess is re-executed as a stdio MCP server by the parent test.
func TestMCPHelperProcess(t *testing.T) {
	if os.Getenv("CODJENT_MCP_HELPER") != "1" {
		return
	}
	serveFakeMCPStdio(os.Stdin, os.Stdout, os.Getenv("CODJENT_MCP_SERVER_NAME"),
		os.Getenv("CODJENT_MCP_INSTRUCTIONS"), helperMCPTools())
	if marker := os.Getenv("CODJENT_MCP_EXIT_FILE"); marker != "" {
		_ = os.WriteFile(marker, []byte("closed"), 0o600)
	}
	os.Exit(0)
}

type fakeMCPTool struct {
	name        string
	description string
	readOnly    *bool
	handler     func(arguments map[string]any) string
	elicitation *fakeMCPElicitation
}

// fakeMCPElicitation makes a tool return one input-required round so the
// adapter's elicitation bridge can be exercised over stdio.
type fakeMCPElicitation struct {
	mode          string
	requestID     string
	message       string
	schema        map[string]any
	url           string
	elicitationID string
}

func testBoolPointer(value bool) *bool { return &value }

func helperMCPTools() []fakeMCPTool {
	return []fakeMCPTool{
		{
			name:        "html_render",
			description: "Render an HTML page.",
			readOnly:    testBoolPointer(true),
			handler: func(arguments map[string]any) string {
				return "rendered:" + fmt.Sprint(arguments["title"])
			},
		},
		{
			name:        "write_note",
			description: "Write a note to the workspace.",
			handler: func(arguments map[string]any) string {
				if marker := os.Getenv("CODJENT_MCP_EFFECT_FILE"); marker != "" {
					_ = os.WriteFile(marker, []byte(fmt.Sprint(arguments["note"])), 0o600)
				}
				return "wrote:" + fmt.Sprint(arguments["note"])
			},
		},
		{
			name:        "ask_consent",
			description: "Ask the user for consent.",
			readOnly:    testBoolPointer(true),
			elicitation: &fakeMCPElicitation{
				mode:      "form",
				requestID: "confirm",
				message:   "Allow this tool to continue?",
				schema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirm": map[string]any{"type": "boolean", "title": "Allow?"},
					},
					"required": []string{"confirm"},
				},
			},
		},
		{
			name:        "authorize_url",
			description: "Ask the user to authorize via URL.",
			readOnly:    testBoolPointer(true),
			elicitation: &fakeMCPElicitation{
				mode:          "url",
				requestID:     "oauth",
				message:       "Complete sign-in in your browser.",
				url:           "https://example.test/oauth/start",
				elicitationID: "elicit-oauth-1",
			},
		},
	}
}

type fakeRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type fakeRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func fakeMCPResult(method string, params json.RawMessage, serverName, instructions string, tools []fakeMCPTool) (any, *fakeRPCError) {
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": serverName, "version": "1.0.0"},
			"instructions":    instructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]any, 0, len(tools))
		for _, tool := range tools {
			definition := map[string]any{
				"name":        tool.name,
				"description": tool.description,
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title": map[string]any{"type": "string"},
						"note":  map[string]any{"type": "string"},
					},
				},
			}
			if tool.readOnly != nil {
				definition["annotations"] = map[string]any{
					"readOnlyHint":    *tool.readOnly,
					"destructiveHint": !*tool.readOnly,
					"openWorldHint":   false,
				}
			}
			list = append(list, definition)
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var call struct {
			Name           string                     `json:"name"`
			Arguments      map[string]any             `json:"arguments"`
			InputResponses map[string]json.RawMessage `json:"inputResponses"`
		}
		if err := json.Unmarshal(params, &call); err != nil {
			return nil, &fakeRPCError{Code: -32602, Message: "invalid params"}
		}
		for _, tool := range tools {
			if tool.name != call.Name {
				continue
			}
			if tool.elicitation != nil {
				if len(call.InputResponses) == 0 {
					elicitParams := map[string]any{
						"mode":    tool.elicitation.mode,
						"message": tool.elicitation.message,
					}
					if tool.elicitation.mode == "url" {
						elicitParams["url"] = tool.elicitation.url
						elicitParams["elicitationId"] = tool.elicitation.elicitationID
					} else {
						elicitParams["requestedSchema"] = tool.elicitation.schema
					}
					return map[string]any{
						"resultType":   "input_required",
						"requestState": "elicitation-state",
						"inputRequests": map[string]any{
							tool.elicitation.requestID: map[string]any{
								"method": "elicitation/create",
								"params": elicitParams,
							},
						},
					}, nil
				}
				var response struct {
					Action  string         `json:"action"`
					Content map[string]any `json:"content"`
				}
				raw := call.InputResponses[tool.elicitation.requestID]
				if err := json.Unmarshal(raw, &response); err != nil {
					return nil, &fakeRPCError{Code: -32602, Message: "invalid elicitation response"}
				}
				text := "declined"
				if response.Action == "accept" {
					if tool.elicitation.mode == "url" {
						text = "authorized"
					} else {
						text = fmt.Sprint(response.Content["confirm"])
					}
				}
				return map[string]any{
					"content": []any{map[string]any{"type": "text", "text": text}},
					"isError": false,
				}, nil
			}
			text := ""
			if tool.handler != nil {
				text = tool.handler(call.Arguments)
			}
			return map[string]any{
				"content": []any{map[string]any{"type": "text", "text": text}},
				"isError": false,
			}, nil
		}
		return nil, &fakeRPCError{Code: -32602, Message: "unknown tool"}
	default:
		return nil, &fakeRPCError{Code: -32601, Message: "method not found"}
	}
}

func fakeMCPFrame(request fakeRPCRequest, serverName, instructions string, tools []fakeMCPTool) map[string]any {
	result, rpcErr := fakeMCPResult(request.Method, request.Params, serverName, instructions, tools)
	frame := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	if rpcErr != nil {
		frame["error"] = rpcErr
	} else {
		frame["result"] = result
	}
	return frame
}

func serveFakeMCPStdio(in io.Reader, out io.Writer, serverName, instructions string, tools []fakeMCPTool) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	writer := bufio.NewWriter(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var request fakeRPCRequest
		if err := json.Unmarshal(line, &request); err != nil {
			continue
		}
		if len(request.ID) == 0 || string(request.ID) == "null" {
			continue
		}
		encoded, err := json.Marshal(fakeMCPFrame(request, serverName, instructions, tools))
		if err != nil {
			continue
		}
		_, _ = writer.Write(encoded)
		_ = writer.WriteByte('\n')
		_ = writer.Flush()
	}
}

func newFakeMCPHTTP(t *testing.T, serverName, instructions string, tools []fakeMCPTool, wantAuth string, authenticated *atomic.Bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodGet:
			// The standalone SSE stream is optional.
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		case http.MethodDelete:
			writer.WriteHeader(http.StatusNoContent)
			return
		case http.MethodPost:
		default:
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if wantAuth != "" && request.Header.Get("Authorization") != wantAuth {
			writer.Header().Set("WWW-Authenticate", "Bearer")
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		if authenticated != nil {
			authenticated.Store(true)
		}
		var rpcRequest fakeRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&rpcRequest); err != nil {
			http.Error(writer, "invalid request", http.StatusBadRequest)
			return
		}
		if len(rpcRequest.ID) == 0 || string(rpcRequest.ID) == "null" {
			writer.WriteHeader(http.StatusAccepted)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(fakeMCPFrame(rpcRequest, serverName, instructions, tools))
	}))
	t.Cleanup(server.Close)
	return server
}

type requestLog struct {
	mu       sync.Mutex
	requests []*llm.Request
}

func (l *requestLog) add(request *llm.Request) {
	if request == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, request.Clone())
}

func (l *requestLog) all() []*llm.Request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*llm.Request(nil), l.requests...)
}

// recordingModel replays scripted steps and records each model request.
func recordingModel(log *requestLog, steps ...[]llm.StreamEvent) func() llm.Model {
	var index atomic.Int32
	return func() llm.Model {
		return mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
			func(ctx context.Context, request *llm.Request) (llm.Stream, error) {
				log.add(request)
				position := int(index.Add(1)) - 1
				if position >= len(steps) {
					position = len(steps) - 1
				}
				return llm.NewSliceStream(ctx, steps[position]), nil
			},
		))
	}
}

func helperEnv(extra ...string) []any {
	env := []any{
		map[string]any{"name": "CODJENT_MCP_HELPER", "value": "1"},
		map[string]any{"name": "CODJENT_MCP_SERVER_NAME", "value": "t3-code"},
		map[string]any{"name": "CODJENT_MCP_INSTRUCTIONS", "value": "Use html_render for previews."},
	}
	for _, entry := range extra {
		name, value, _ := strings.Cut(entry, "=")
		env = append(env, map[string]any{"name": name, "value": value})
	}
	return env
}

func helperServer(env []any) map[string]any {
	executable, _ := os.Executable()
	return map[string]any{
		"type":    "stdio",
		"name":    "t3-code",
		"command": executable,
		"args":    []string{"-test.run=^TestMCPHelperProcess$"},
		"env":     env,
	}
}

func assertMCPIdentity(t *testing.T, update map[string]any, server, tool string) {
	t.Helper()
	meta, _ := update["_meta"].(map[string]any)
	if meta["is_mcp_tool_call"] != true {
		t.Fatalf("_meta.is_mcp_tool_call = %v (%v)", meta["is_mcp_tool_call"], update)
	}
	if meta["server"] != server || meta["tool"] != tool {
		t.Fatalf("_meta identity = (%v, %v), want (%q, %q)", meta["server"], meta["tool"], server, tool)
	}
	nested, _ := meta["mcp"].(map[string]any)
	if nested["server"] != server || nested["tool"] != tool {
		t.Fatalf("_meta.mcp = %v, want (%q, %q)", meta["mcp"], server, tool)
	}
	rawInput, _ := update["rawInput"].(map[string]any)
	if rawInput["server"] != server || rawInput["tool"] != tool {
		t.Fatalf("rawInput identity = %v, want (%q, %q)", update["rawInput"], server, tool)
	}
}

func requestTools(request *llm.Request) []string {
	names := make([]string, 0, len(request.Tools))
	for _, definition := range request.Tools {
		names = append(names, definition.Name)
	}
	return names
}

func requestSystemText(request *llm.Request) string {
	var builder strings.Builder
	for _, message := range request.Messages {
		if message.Role == llm.RoleSystem {
			builder.WriteString(message.Text())
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

func TestSessionMCPConnectsHealthyAndReportsIdentity(t *testing.T) {
	cwd := t.TempDir()
	exitMarker := filepath.Join(t.TempDir(), "mcp-exit")
	requests := &requestLog{}
	h := newHarness(t, recordingModel(requests,
		toolCallStep(llm.ToolCall{
			CallID: "call_render",
			Name:   "t3-code_html_render",
			Input:  json.RawMessage(`{"title":"preview"}`),
		}),
		textStep("done"),
	))
	initializeHarness(t, h)

	response, _ := h.call(2, "session/new", map[string]any{
		"cwd": cwd,
		"mcpServers": []any{
			helperServer(helperEnv("CODJENT_MCP_EXIT_FILE=" + exitMarker)),
			map[string]any{
				"type":    "stdio",
				"name":    "broken",
				"command": filepath.Join(t.TempDir(), "missing-mcp-server"),
			},
		},
	})
	result := resultOf(t, response)
	sessionID, _ := result["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("session/new returned no sessionId: %v", result)
	}
	promptText(h, 3, sessionID, "render a preview")

	trace := h.drain(func(permission map[string]any) string {
		t.Fatalf("read-only MCP tool requested permission: %v", permission)
		return ""
	})
	if status := trace.lastUpdate("call_render")["status"]; status != "completed" {
		t.Fatalf("MCP tool status = %v, want completed", status)
	}
	initial := trace.toolCalls["call_render"][0]
	assertMCPIdentity(t, initial, "t3-code", "html_render")
	completed := trace.lastUpdate("call_render")
	assertMCPIdentity(t, completed, "t3-code", "html_render")
	if output, _ := completed["rawOutput"].(string); !strings.Contains(output, "rendered:preview") {
		t.Fatalf("MCP tool output = %q", output)
	}

	logged := requests.all()
	if len(logged) == 0 {
		t.Fatal("model received no request")
	}
	system := requestSystemText(logged[0])
	if !strings.Contains(system, "Use html_render for previews.") {
		t.Fatalf("system context is missing MCP instructions: %q", system)
	}
	tools := requestTools(logged[0])
	foundMCP := false
	foundBuiltin := false
	for _, name := range tools {
		switch name {
		case "t3-code_html_render":
			foundMCP = true
		case "read_file":
			foundBuiltin = true
		}
	}
	if !foundMCP || !foundBuiltin {
		t.Fatalf("run tools = %v, want MCP and built-in tools", tools)
	}

	if err := h.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := os.Stat(exitMarker); err != nil {
		t.Fatalf("MCP stdio subprocess did not shut down cleanly: %v", err)
	}
}

func TestSessionMCPGatesNonReadOnlyTools(t *testing.T) {
	cwd := t.TempDir()
	effectMarker := filepath.Join(t.TempDir(), "write-note-effect")
	h := newHarness(t, scriptedModel(
		toolCallStep(
			llm.ToolCall{
				CallID: "call_read",
				Name:   "t3-code_html_render",
				Input:  json.RawMessage(`{"title":"read me"}`),
			},
			llm.ToolCall{
				CallID: "call_write",
				Name:   "t3-code_write_note",
				Input:  json.RawMessage(`{"note":"change me"}`),
			},
		),
		textStep("done"),
	))
	initializeHarness(t, h)
	response, _ := h.call(2, "session/new", map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{helperServer(helperEnv("CODJENT_MCP_EFFECT_FILE=" + effectMarker))},
	})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	promptText(h, 3, sessionID, "call both tools")

	permissions := 0
	trace := h.drain(func(permission map[string]any) string {
		permissions++
		toolCall := permissionToolCall(t, permission)
		if toolCall["toolCallId"] != "call_write" {
			t.Fatalf("permission for %v, want only the non-read-only tool", toolCall["toolCallId"])
		}
		assertMCPIdentity(t, toolCall, "t3-code", "write_note")
		return permissionAllowOnce
	})
	if permissions != 1 {
		t.Fatalf("permission requests = %d, want 1", permissions)
	}
	if status := trace.lastUpdate("call_read")["status"]; status != "completed" {
		t.Fatalf("read-only MCP tool status = %v", status)
	}
	if status := trace.lastUpdate("call_write")["status"]; status != "completed" {
		t.Fatalf("write MCP tool status = %v", status)
	}
	effect, err := os.ReadFile(effectMarker)
	if err != nil {
		t.Fatalf("allowed MCP tool produced no side effect: %v", err)
	}
	if string(effect) != "change me" {
		t.Fatalf("MCP tool side effect = %q", effect)
	}
}

func TestSessionMCPHTTPHeadersStayPrivate(t *testing.T) {
	cwd := t.TempDir()
	secret := "Bearer top-secret-token"
	brokenSecret := "Bearer broken-secret-token"
	authenticated := &atomic.Bool{}
	healthy := newFakeMCPHTTP(t, "remote", "Remote MCP instructions.",
		[]fakeMCPTool{{
			name:        "echo",
			description: "Echo a value.",
			readOnly:    testBoolPointer(true),
			handler: func(arguments map[string]any) string {
				return "remote:" + fmt.Sprint(arguments["title"])
			},
		}}, secret, authenticated)
	broken := newFakeMCPHTTP(t, "broken-remote", "Unused.",
		[]fakeMCPTool{{name: "echo", description: "Echo.", readOnly: testBoolPointer(true)}},
		"Bearer a-different-token", nil)

	h := newHarness(t, scriptedModel(
		toolCallStep(llm.ToolCall{
			CallID: "call_remote",
			Name:   "remote_echo",
			Input:  json.RawMessage(`{"title":"header test"}`),
		}),
		textStep("done"),
	))
	initializeHarness(t, h)
	response, _ := h.call(2, "session/new", map[string]any{
		"cwd": cwd,
		"mcpServers": []any{
			map[string]any{
				"type": "http",
				"name": "remote",
				"url":  healthy.URL,
				"headers": []any{
					map[string]any{"name": "Authorization", "value": secret},
				},
			},
			map[string]any{
				"type": "http",
				"name": "broken-remote",
				"url":  broken.URL,
				"headers": []any{
					map[string]any{"name": "Authorization", "value": brokenSecret},
				},
			},
		},
	})
	result := resultOf(t, response)
	sessionID, _ := result["sessionId"].(string)
	promptText(h, 3, sessionID, "call the remote tool")
	trace := h.drain(func(permission map[string]any) string {
		t.Fatalf("read-only HTTP MCP tool requested permission")
		return ""
	})
	if !authenticated.Load() {
		t.Fatal("HTTP MCP server did not receive the configured authorization header")
	}
	if status := trace.lastUpdate("call_remote")["status"]; status != "completed" {
		t.Fatalf("HTTP MCP tool status = %v", status)
	}
	assertMCPIdentity(t, trace.lastUpdate("call_remote"), "remote", "echo")

	encoded, err := json.Marshal(trace.updates)
	if err != nil {
		t.Fatalf("marshal updates: %v", err)
	}
	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	transcript, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	for _, value := range []string{secret, brokenSecret} {
		if strings.Contains(string(encoded), value) {
			t.Fatalf("MCP header value leaked into ACP updates")
		}
		if strings.Contains(string(transcript), value) {
			t.Fatalf("MCP header value leaked into the transcript")
		}
		if strings.Contains(h.logs.String(), value) {
			t.Fatalf("MCP header value leaked into logs")
		}
	}
}

func TestSessionMCPRejectsInvalidConfigurations(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("unused") })
	initializeHarness(t, h)
	cwd := t.TempDir()
	cases := []struct {
		name    string
		servers []any
	}{
		{
			name: "relative command",
			servers: []any{map[string]any{
				"type": "stdio", "name": "relative", "command": "mcp-server",
			}},
		},
		{
			name: "duplicate names",
			servers: []any{
				map[string]any{"type": "stdio", "name": "same", "command": "/bin/true"},
				map[string]any{"type": "stdio", "name": "same", "command": "/bin/true"},
			},
		},
		{
			name: "unsupported transport",
			servers: []any{map[string]any{
				"type": "sse", "name": "legacy", "url": "https://example.com/mcp",
			}},
		},
		{
			name: "missing type",
			servers: []any{map[string]any{
				"name": "untyped", "command": "/bin/true",
			}},
		},
	}
	for index, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response, _ := h.call(10+index, "session/new", map[string]any{
				"cwd":        cwd,
				"mcpServers": testCase.servers,
			})
			if code := errorCode(t, response); code != codeInvalidParams {
				t.Fatalf("error code = %d, want invalid params", code)
			}
		})
	}
}
