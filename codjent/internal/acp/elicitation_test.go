package acp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func formElicitationCapabilities() map[string]any {
	return map[string]any{
		"elicitation": map[string]any{
			"form": map[string]any{},
		},
	}
}

func askUserCall(callID string, questions ...map[string]any) llm.ToolCall {
	input, _ := json.Marshal(map[string]any{
		"message":   "A few questions before I continue.",
		"questions": questions,
	})
	return llm.ToolCall{CallID: callID, Name: "ask_user", Input: input}
}

func elicitationParams(t *testing.T, message map[string]any) map[string]any {
	t.Helper()
	params, ok := message["params"].(map[string]any)
	if !ok {
		t.Fatalf("elicitation params = %T (%v)", message["params"], message)
	}
	return params
}

func schemaProperties(t *testing.T, params map[string]any) map[string]any {
	t.Helper()
	schema, ok := params["requestedSchema"].(map[string]any)
	if !ok {
		t.Fatalf("requestedSchema = %T (%v)", params["requestedSchema"], params)
	}
	if schema["type"] != "object" {
		t.Fatalf("requestedSchema type = %v, want object", schema["type"])
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("requestedSchema properties = %T (%v)", schema["properties"], schema)
	}
	return properties
}

func TestFormElicitationCapabilityShapes(t *testing.T) {
	cases := map[string]struct {
		raw  string
		want bool
	}{
		"object":   {raw: `{}`, want: true},
		"true":     {raw: `true`, want: true},
		"false":    {raw: `false`, want: false},
		"null":     {raw: `null`, want: false},
		"missing":  {raw: ``, want: false},
		"string":   {raw: `"yes"`, want: false},
		"array":    {raw: `[]`, want: false},
		"number":   {raw: `1`, want: false},
		"bad-json": {raw: `{`, want: false},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			if got := capabilityObjectEnabled(json.RawMessage(testCase.raw)); got != testCase.want {
				t.Fatalf("capabilityObjectEnabled(%q) = %v, want %v", testCase.raw, got, testCase.want)
			}
		})
	}
}

func TestAskUserFormElicitationRoundTripAndSchema(t *testing.T) {
	requests := &requestLog{}
	h := newHarness(t, recordingModel(requests,
		toolCallStep(askUserCall("call_ask",
			map[string]any{"id": "name", "question": "Your name?", "type": "text", "required": true},
			map[string]any{
				"id": "style", "question": "Pick a style", "type": "select",
				"options": []string{"concise", "detailed"},
			},
			map[string]any{
				"id": "tags", "question": "Pick tags", "type": "multi_select",
				"options": []string{"docs", "tests"},
			},
			map[string]any{"id": "proceed", "question": "Proceed?", "type": "boolean"},
			map[string]any{"id": "count", "question": "How many?", "type": "number"},
		)),
		textStep("thanks"),
	))
	initializeHarnessWith(t, h, formElicitationCapabilities())
	sessionID := createSession(t, h, 2, t.TempDir(), nil)
	promptText(h, 3, sessionID, "ask me")

	trace := h.drainInteractive(func(permission map[string]any) string {
		t.Fatalf("ask_user requested permission: %v", permission)
		return ""
	}, func(message map[string]any) map[string]any {
		params := elicitationParams(t, message)
		if params["sessionId"] != sessionID {
			t.Fatalf("elicitation sessionId = %v, want %q", params["sessionId"], sessionID)
		}
		if params["toolCallId"] != "call_ask" {
			t.Fatalf("elicitation toolCallId = %v, want call_ask", params["toolCallId"])
		}
		if params["mode"] != "form" {
			t.Fatalf("elicitation mode = %v, want form", params["mode"])
		}
		if message, _ := params["message"].(string); !strings.Contains(message, "questions") {
			t.Fatalf("elicitation message = %q", params["message"])
		}
		properties := schemaProperties(t, params)
		if len(properties) != 5 {
			t.Fatalf("schema properties = %v", properties)
		}
		name, _ := properties["name"].(map[string]any)
		if name["type"] != "string" || name["title"] != "Your name?" {
			t.Fatalf("text property = %v", name)
		}
		style, _ := properties["style"].(map[string]any)
		styleEnum, _ := style["enum"].([]any)
		if style["type"] != "string" || len(styleEnum) != 2 || styleEnum[0] != "concise" {
			t.Fatalf("select property = %v", style)
		}
		tags, _ := properties["tags"].(map[string]any)
		items, _ := tags["items"].(map[string]any)
		tagEnum, _ := items["enum"].([]any)
		if tags["type"] != "array" || items["type"] != "string" || len(tagEnum) != 2 {
			t.Fatalf("multi-select property = %v", tags)
		}
		if proceed, _ := properties["proceed"].(map[string]any); proceed["type"] != "boolean" {
			t.Fatalf("boolean property = %v", properties["proceed"])
		}
		if count, _ := properties["count"].(map[string]any); count["type"] != "number" {
			t.Fatalf("number property = %v", properties["count"])
		}
		schema, _ := params["requestedSchema"].(map[string]any)
		if required, _ := schema["required"].([]any); len(required) != 1 || required[0] != "name" {
			t.Fatalf("schema required = %v", schema["required"])
		}
		return map[string]any{
			"action": "accept",
			"content": map[string]any{
				"name":    "Ada",
				"style":   "concise",
				"tags":    []string{"docs"},
				"proceed": true,
				"count":   3,
			},
		}
	})
	if len(trace.elicitations) != 1 {
		t.Fatalf("elicitation requests = %d, want 1", len(trace.elicitations))
	}
	assertStateSequence(t, trace.states(), []string{"running", "requires_action", "running", "idle"})
	completed := trace.lastUpdate("call_ask")
	if completed == nil || completed["status"] != "completed" {
		t.Fatalf("ask_user completion = %v", completed)
	}
	output, _ := completed["rawOutput"].(string)
	for _, want := range []string{`"action":"accept"`, "Ada", "concise", "docs"} {
		if !strings.Contains(output, want) {
			t.Fatalf("ask_user output = %q, want %q", output, want)
		}
	}

	logged := requests.all()
	if len(logged) == 0 || !containsTool(requestTools(logged[0]), "ask_user") {
		t.Fatalf("run tools = %v, want ask_user", requestTools(logged[0]))
	}
}

func TestAskUserDeclineAndCancelStayNonFatal(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			h := newHarness(t, scriptedModel(
				toolCallStep(askUserCall("call_ask",
					map[string]any{"id": "name", "question": "Your name?", "type": "text"},
				)),
				textStep("moving on"),
			))
			initializeHarnessWith(t, h, formElicitationCapabilities())
			sessionID := createSession(t, h, 2, t.TempDir(), nil)
			promptText(h, 3, sessionID, "ask me")

			trace := h.drainInteractive(func(permission map[string]any) string {
				t.Fatalf("ask_user requested permission: %v", permission)
				return ""
			}, func(map[string]any) map[string]any {
				return map[string]any{"action": action}
			})
			if len(trace.elicitations) != 1 {
				t.Fatalf("elicitation requests = %d, want 1", len(trace.elicitations))
			}
			completed := trace.lastUpdate("call_ask")
			if completed == nil || completed["status"] != "completed" {
				t.Fatalf("ask_user completion = %v", completed)
			}
			output, _ := completed["rawOutput"].(string)
			if !strings.Contains(output, `"action":"`+action+`"`) {
				t.Fatalf("ask_user output = %q, want action %q", output, action)
			}
			if len(trace.updates) == 0 {
				t.Fatal("run emitted no updates")
			}
			last := trace.updates[len(trace.updates)-1]
			if last["sessionUpdate"] != "state_update" || last["state"] != "idle" || last["stopReason"] != "end_turn" {
				t.Fatalf("terminal update = %v", last)
			}
		})
	}
}

func TestAskUserIsNotRegisteredWithoutFormCapability(t *testing.T) {
	cases := map[string]map[string]any{
		"missing": {},
		"form-false": {
			"elicitation": map[string]any{"form": false},
		},
		"form-null": {
			"elicitation": map[string]any{"form": nil},
		},
		"elicitation-empty": {
			"elicitation": map[string]any{},
		},
	}
	for name, capabilities := range cases {
		t.Run(name, func(t *testing.T) {
			requests := &requestLog{}
			h := newHarness(t, recordingModel(requests,
				toolCallStep(askUserCall("call_ask",
					map[string]any{"id": "name", "question": "Your name?", "type": "text"},
				)),
				textStep("done"),
			))
			initializeHarnessWith(t, h, capabilities)
			sessionID := createSession(t, h, 2, t.TempDir(), nil)
			promptText(h, 3, sessionID, "ask me")

			trace := h.drainInteractive(func(permission map[string]any) string {
				t.Fatalf("ask_user requested permission: %v", permission)
				return ""
			}, func(map[string]any) map[string]any {
				t.Fatal("elicitation/create was sent without form capability")
				return nil
			})
			if len(trace.elicitations) != 0 {
				t.Fatalf("elicitation requests = %d, want 0", len(trace.elicitations))
			}
			if status := trace.lastUpdate("call_ask")["status"]; status != "failed" {
				t.Fatalf("unregistered ask_user status = %v, want failed", status)
			}
			logged := requests.all()
			if len(logged) == 0 || containsTool(requestTools(logged[0]), "ask_user") {
				t.Fatalf("run tools = %v, want no ask_user", requestTools(logged[0]))
			}
		})
	}
}

func TestMCPElicitationBridgedToACPForm(t *testing.T) {
	h := newHarness(t, scriptedModel(
		toolCallStep(llm.ToolCall{
			CallID: "call_consent",
			Name:   "t3-code_ask_consent",
			Input:  json.RawMessage(`{}`),
		}),
		textStep("done"),
	))
	initializeHarnessWith(t, h, formElicitationCapabilities())
	response, _ := h.call(2, "session/new", map[string]any{
		"cwd":        t.TempDir(),
		"mcpServers": []any{helperServer(helperEnv())},
	})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	promptText(h, 3, sessionID, "ask the server's question")

	trace := h.drainInteractive(func(permission map[string]any) string {
		t.Fatalf("read-only MCP elicitation requested permission: %v", permission)
		return ""
	}, func(message map[string]any) map[string]any {
		params := elicitationParams(t, message)
		if params["sessionId"] != sessionID || params["mode"] != "form" {
			t.Fatalf("elicitation params = %v", params)
		}
		if params["toolCallId"] != "call_consent" {
			t.Fatalf("MCP elicitation toolCallId = %v, want call_consent", params["toolCallId"])
		}
		if message, _ := params["message"].(string); !strings.Contains(message, "Allow this tool") {
			t.Fatalf("elicitation message = %q", params["message"])
		}
		properties := schemaProperties(t, params)
		confirm, _ := properties["confirm"].(map[string]any)
		if confirm["type"] != "boolean" {
			t.Fatalf("confirm property = %v", confirm)
		}
		return map[string]any{
			"action":  "accept",
			"content": map[string]any{"confirm": true},
		}
	})
	if len(trace.elicitations) != 1 {
		t.Fatalf("elicitation requests = %d, want 1", len(trace.elicitations))
	}
	assertStateSequence(t, trace.states(), []string{"running", "requires_action", "running", "idle"})
	completed := trace.lastUpdate("call_consent")
	if completed == nil || completed["status"] != "completed" {
		t.Fatalf("MCP elicitation completion = %v", completed)
	}
	if output, _ := completed["rawOutput"].(string); !strings.Contains(output, "true") {
		t.Fatalf("MCP elicitation output = %q", output)
	}
}

func TestMCPElicitationDeclinesCleanly(t *testing.T) {
	for _, capabilities := range []map[string]any{formElicitationCapabilities(), {}} {
		name := "form"
		if len(capabilities) == 0 {
			name = "no-form"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, scriptedModel(
				toolCallStep(llm.ToolCall{
					CallID: "call_consent",
					Name:   "t3-code_ask_consent",
					Input:  json.RawMessage(`{}`),
				}),
				textStep("continued"),
			))
			initializeHarnessWith(t, h, capabilities)
			response, _ := h.call(2, "session/new", map[string]any{
				"cwd":        t.TempDir(),
				"mcpServers": []any{helperServer(helperEnv())},
			})
			sessionID, _ := resultOf(t, response)["sessionId"].(string)
			promptText(h, 3, sessionID, "ask the server's question")

			trace := h.drainInteractive(func(permission map[string]any) string {
				t.Fatalf("read-only MCP elicitation requested permission: %v", permission)
				return ""
			}, func(map[string]any) map[string]any {
				return map[string]any{"action": "decline"}
			})
			completed := trace.lastUpdate("call_consent")
			if completed == nil || completed["status"] != "failed" {
				t.Fatalf("declined MCP elicitation completion = %v", completed)
			}
			if output, _ := completed["rawOutput"].(string); !strings.Contains(output, "elicitation declined") {
				t.Fatalf("declined MCP elicitation output = %q", output)
			}
			if name == "no-form" && len(trace.elicitations) != 0 {
				t.Fatalf("elicitation requested without form capability: %v", trace.elicitations)
			}
			last := trace.updates[len(trace.updates)-1]
			if last["sessionUpdate"] != "state_update" || last["state"] != "idle" || last["stopReason"] != "end_turn" {
				t.Fatalf("terminal update = %v", last)
			}
		})
	}
}

func containsTool(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

func urlElicitationCapabilities() map[string]any {
	return map[string]any{
		"elicitation": map[string]any{
			"url": map[string]any{},
		},
	}
}

func TestMCPElicitationBridgedToACPURL(t *testing.T) {
	h := newHarness(t, scriptedModel(
		toolCallStep(llm.ToolCall{
			CallID: "call_oauth",
			Name:   "t3-code_authorize_url",
			Input:  json.RawMessage(`{}`),
		}),
		textStep("done"),
	))
	initializeHarnessWith(t, h, urlElicitationCapabilities())
	response, _ := h.call(2, "session/new", map[string]any{
		"cwd":        t.TempDir(),
		"mcpServers": []any{helperServer(helperEnv())},
	})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	promptText(h, 3, sessionID, "sign in")

	trace := h.drainInteractive(func(permission map[string]any) string {
		t.Fatalf("read-only MCP URL elicitation requested permission: %v", permission)
		return ""
	}, func(message map[string]any) map[string]any {
		params := elicitationParams(t, message)
		if params["sessionId"] != sessionID || params["mode"] != "url" {
			t.Fatalf("elicitation params = %v", params)
		}
		if params["toolCallId"] != "call_oauth" {
			t.Fatalf("URL elicitation toolCallId = %v, want call_oauth", params["toolCallId"])
		}
		if params["url"] != "https://example.test/oauth/start" {
			t.Fatalf("URL elicitation url = %v", params["url"])
		}
		if params["elicitationId"] != "elicit-oauth-1" {
			t.Fatalf("URL elicitation elicitationId = %v", params["elicitationId"])
		}
		if msg, _ := params["message"].(string); !strings.Contains(msg, "sign-in") {
			t.Fatalf("URL elicitation message = %q", params["message"])
		}
		return map[string]any{"action": "accept"}
	})
	if len(trace.elicitations) != 1 {
		t.Fatalf("elicitation requests = %d, want 1", len(trace.elicitations))
	}
	assertStateSequence(t, trace.states(), []string{"running", "requires_action", "running", "idle"})
	completed := trace.lastUpdate("call_oauth")
	if completed == nil || completed["status"] != "completed" {
		t.Fatalf("MCP URL elicitation completion = %v", completed)
	}
	if output, _ := completed["rawOutput"].(string); !strings.Contains(output, "authorized") {
		t.Fatalf("MCP URL elicitation output = %q", output)
	}
}

func TestMCPElicitationURLDeclinesWithoutCapability(t *testing.T) {
	h := newHarness(t, scriptedModel(
		toolCallStep(llm.ToolCall{
			CallID: "call_oauth",
			Name:   "t3-code_authorize_url",
			Input:  json.RawMessage(`{}`),
		}),
		textStep("continued"),
	))
	// Only advertise form capability, not url.
	initializeHarnessWith(t, h, formElicitationCapabilities())
	response, _ := h.call(2, "session/new", map[string]any{
		"cwd":        t.TempDir(),
		"mcpServers": []any{helperServer(helperEnv())},
	})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	promptText(h, 3, sessionID, "sign in")

	trace := h.drainInteractive(func(permission map[string]any) string {
		t.Fatalf("read-only MCP URL elicitation requested permission: %v", permission)
		return ""
	}, func(map[string]any) map[string]any {
		t.Fatal("elicitation/create was sent without url capability")
		return nil
	})
	if len(trace.elicitations) != 0 {
		t.Fatalf("elicitation requests = %d, want 0", len(trace.elicitations))
	}
	completed := trace.lastUpdate("call_oauth")
	if completed == nil || completed["status"] != "failed" {
		t.Fatalf("declined MCP URL elicitation completion = %v", completed)
	}
	if output, _ := completed["rawOutput"].(string); !strings.Contains(output, "elicitation declined") {
		t.Fatalf("declined MCP URL elicitation output = %q", output)
	}
}
