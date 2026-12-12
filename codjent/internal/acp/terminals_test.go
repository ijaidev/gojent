package acp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func TestPromptStreamsTerminalLifecycleAndOutput(t *testing.T) {
	cwd := t.TempDir()
	command := `printf 'first line\n'; printf 'caf\303\251\n'; printf 'bin\377\376\n' >&2; exit 7`

	h := newHarness(t, scriptedModel(
		toolCallStep(executeCommandCall("call_term", command)),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)

	response, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "run a command"}},
	})
	resultOf(t, response)

	trace := h.drain(func(map[string]any) string { return permissionAllowOnce })

	var (
		terminalID    string
		chunks        []byte
		chunkCount    int
		sawStart      bool
		sawExit       bool
		sawLink       bool
		sawFinalLink  bool
		chunkTooLarge bool
		terminalCwd   string
		terminalCmd   string
	)
	for _, update := range trace.updates {
		switch update["sessionUpdate"] {
		case "terminal_update":
			id, _ := update["terminalId"].(string)
			if id == "" {
				t.Fatalf("terminal_update has no terminalId: %v", update)
			}
			if !sawStart {
				terminalID = id
				sawStart = true
				terminalCmd, _ = update["command"].(string)
				terminalCwd, _ = update["cwd"].(string)
				caps, ok := update["capabilities"].(map[string]any)
				if !ok {
					t.Fatalf("start terminal_update missing capabilities: %v", update)
				}
				if _, hasCancel := caps["cancel"].(map[string]any); !hasCancel {
					t.Fatalf("start terminal_update capabilities = %v, want cancel", caps)
				}
			}
			if exit, ok := update["exitStatus"].(map[string]any); ok {
				sawExit = true
				if exit["exitCode"] != float64(7) {
					t.Fatalf("exitStatus = %v, want exitCode 7", exit)
				}
				caps, ok := update["capabilities"].(map[string]any)
				if !ok || len(caps) != 0 {
					t.Fatalf("exit terminal_update capabilities = %v, want empty object", update["capabilities"])
				}
			}
		case "terminal_output_chunk":
			if id, _ := update["terminalId"].(string); id != terminalID {
				t.Fatalf("output chunk terminalId = %q, want %q", id, terminalID)
			}
			encoded, _ := update["data"].(string)
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatalf("chunk data is not independently encoded base64: %v", err)
			}
			if len(decoded) > terminalChunkBytes {
				chunkTooLarge = true
			}
			chunks = append(chunks, decoded...)
			chunkCount++
		case "tool_call_update":
			id, _ := update["toolCallId"].(string)
			if id != "call_term" {
				continue
			}
			linked := hasTerminalContent(update["content"], terminalID)
			if update["status"] == "completed" {
				sawFinalLink = linked
			} else if linked {
				sawLink = true
			}
		}
	}

	if !sawStart || !sawExit {
		t.Fatalf("terminal lifecycle: start=%t exit=%t", sawStart, sawExit)
	}
	if terminalCmd != command {
		t.Fatalf("terminal command = %q, want %q", terminalCmd, command)
	}
	if terminalCwd != cwd {
		t.Fatalf("terminal cwd = %q, want %q", terminalCwd, cwd)
	}
	if !sawLink || !sawFinalLink {
		t.Fatalf("terminal anchor linked from tool call: start=%t completed=%t", sawLink, sawFinalLink)
	}
	if chunkCount == 0 {
		t.Fatal("no terminal_output_chunk updates")
	}
	if chunkTooLarge {
		t.Fatalf("terminal chunk exceeded %d bytes", terminalChunkBytes)
	}
	for _, want := range [][]byte{[]byte("first line\n"), []byte("café\n"), []byte("bin\xff\xfe\n")} {
		if !bytes.Contains(chunks, want) {
			t.Fatalf("streamed bytes %q do not contain %q", chunks, want)
		}
	}
}

func hasTerminalContent(content any, terminalID string) bool {
	blocks, _ := content.([]any)
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		if block["type"] == "terminal" && block["terminalId"] == terminalID {
			return true
		}
	}
	return false
}

func executeBackgroundCall(callID, command string) llm.ToolCall {
	input, _ := json.Marshal(map[string]any{"command": command, "background": true})
	return llm.ToolCall{CallID: callID, Name: "execute_command", Input: input}
}

func TestPromptStreamsBackgroundTerminalAfterRun(t *testing.T) {
	cwd := t.TempDir()
	command := `sleep 0.5; printf 'late-bg\n'; exit 5`

	h := newHarness(t, scriptedModel(
		toolCallStep(executeBackgroundCall("call_bg", command)),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)

	response, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "start a background command"}},
	})
	resultOf(t, response)

	var (
		terminalID string
		chunks     []byte
		sawStart   bool
		sawIdle    bool
		exit       map[string]any
	)
	for exit == nil {
		message := h.next()
		if message["method"] == "session/request_permission" {
			h.respondPermission(message, permissionAllowOnce)
			continue
		}
		params, _ := message["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		switch update["sessionUpdate"] {
		case "terminal_update":
			id, _ := update["terminalId"].(string)
			if id == "" {
				t.Fatalf("terminal_update has no terminalId: %v", update)
			}
			if !sawStart {
				terminalID = id
				sawStart = true
			}
			if status, ok := update["exitStatus"].(map[string]any); ok {
				if !sawIdle {
					t.Fatal("terminal exit arrived before the run went idle")
				}
				exit = status
			}
		case "terminal_output_chunk":
			if id, _ := update["terminalId"].(string); id != terminalID {
				t.Fatalf("output chunk terminalId = %q, want %q", id, terminalID)
			}
			encoded, _ := update["data"].(string)
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatalf("chunk data is not independently encoded base64: %v", err)
			}
			chunks = append(chunks, decoded...)
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
			}
		}
	}
	if !sawStart || !sawIdle {
		t.Fatalf("background lifecycle: start=%t idle=%t", sawStart, sawIdle)
	}
	if !bytes.Contains(chunks, []byte("late-bg\n")) {
		t.Fatalf("post-run output = %q, want late-bg", chunks)
	}
	if exit["exitCode"] != float64(5) {
		t.Fatalf("exitStatus = %v, want exitCode 5", exit)
	}
}

func TestPromptBoundsTerminalChunks(t *testing.T) {
	cwd := t.TempDir()
	command := `head -c 70000 /dev/zero | tr '\0' 'a'`

	h := newHarness(t, scriptedModel(
		toolCallStep(executeCommandCall("call_big", command)),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)

	response, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "run a big command"}},
	})
	resultOf(t, response)

	trace := h.drain(func(map[string]any) string { return permissionAllowOnce })
	var total int
	var chunks int
	for _, update := range trace.updates {
		if update["sessionUpdate"] != "terminal_output_chunk" {
			continue
		}
		encoded, _ := update["data"].(string)
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("chunk data is not independently encoded base64: %v", err)
		}
		if len(decoded) > terminalChunkBytes {
			t.Fatalf("chunk decoded length = %d, want <= %d", len(decoded), terminalChunkBytes)
		}
		total += len(decoded)
		chunks++
	}
	if chunks < 2 {
		t.Fatalf("big output arrived in %d chunk(s), want bounded frames", chunks)
	}
	if total != 70000 {
		t.Fatalf("streamed bytes = %d, want 70000", total)
	}
}

func TestTerminalCancelStopsBackgroundTerminalAndRejectsInvalidCalls(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, scriptedModel(
		toolCallStep(executeBackgroundCall("call_sleep", "sleep 30")),
		textStep("started"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)
	otherSessionID := createSession(t, h, 3, cwd, nil)

	response, _ := h.call(4, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "sleep in background"}},
	})
	resultOf(t, response)

	var terminalID string
	sawIdle := false
	for !sawIdle || terminalID == "" {
		msg := h.next()
		if msg["method"] == "session/request_permission" {
			h.respondPermission(msg, permissionAllowOnce)
			continue
		}
		params, _ := msg["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		switch update["sessionUpdate"] {
		case "terminal_update":
			if id, _ := update["terminalId"].(string); id != "" && terminalID == "" {
				terminalID = id
			}
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
			}
		}
	}

	// Another session in the same workspace must not be able to cancel this terminal.
	wrongOwnerResp, _ := h.call(5, "terminal/cancel", map[string]any{
		"sessionId":  otherSessionID,
		"terminalId": terminalID,
	})
	if errObj, _ := wrongOwnerResp["error"].(map[string]any); errObj == nil || errObj["code"] != float64(codeInvalidParams) {
		t.Fatalf("cross-session terminal/cancel = %v, want -32602", wrongOwnerResp)
	}

	// Unknown session must return -32002.
	unknownSessResp, _ := h.call(6, "terminal/cancel", map[string]any{
		"sessionId":  "missing-session",
		"terminalId": terminalID,
	})
	if errObj, _ := unknownSessResp["error"].(map[string]any); errObj == nil || errObj["code"] != float64(codeUnknownSession) {
		t.Fatalf("unknown session terminal/cancel = %v, want -32002", unknownSessResp)
	}

	// Valid cancel from owning session succeeds and triggers an exit terminal_update.
	cancelResp, buffered := h.call(7, "terminal/cancel", map[string]any{
		"sessionId":  sessionID,
		"terminalId": terminalID,
	})
	resultOf(t, cancelResp)

	sawExit := false
	checkExit := func(msg map[string]any) {
		if msg["method"] != "session/update" {
			return
		}
		params, _ := msg["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		if update["sessionUpdate"] == "terminal_update" && update["terminalId"] == terminalID {
			if _, ok := update["exitStatus"].(map[string]any); ok {
				sawExit = true
			}
		}
	}
	for _, msg := range buffered {
		checkExit(msg)
	}
	for !sawExit {
		checkExit(h.next())
	}

	// Cancelling an already-exited terminal must return -32602.
	afterExitResp, _ := h.call(8, "terminal/cancel", map[string]any{
		"sessionId":  sessionID,
		"terminalId": terminalID,
	})
	if errObj, _ := afterExitResp["error"].(map[string]any); errObj == nil || errObj["code"] != float64(codeInvalidParams) {
		t.Fatalf("post-exit terminal/cancel = %v, want -32602", afterExitResp)
	}
}
