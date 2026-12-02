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
			}
			if exit, ok := update["exitStatus"].(map[string]any); ok {
				sawExit = true
				if exit["exitCode"] != float64(7) {
					t.Fatalf("exitStatus = %v, want exitCode 7", exit)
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
