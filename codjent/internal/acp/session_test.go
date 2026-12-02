package acp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func reasoningTextStep(thinking, text string) []llm.StreamEvent {
	return []llm.StreamEvent{
		llm.MessageStart{ID: "answer", Model: "mock-1"},
		llm.PartStart{Index: 0, Part: llm.NewReasoningPart(thinking)},
		llm.PartStart{Index: 1, Part: llm.NewTextPart(text)},
		llm.MessageEnd{
			FinishReason: llm.FinishReasonStop,
			Usage:        llm.Usage{PromptTokens: 9, CompletionTokens: 1, TotalTokens: 10},
		},
	}
}

func promptWithMessageID(t *testing.T, h *harness, id int, sessionID, text string) string {
	t.Helper()
	response, _ := h.call(id, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	result := resultOf(t, response)
	messageID, _ := result["messageId"].(string)
	if messageID == "" {
		t.Fatalf("prompt returned no messageId: %v", result)
	}
	return messageID
}

func sessionUpdates(notifications []map[string]any) []map[string]any {
	updates := make([]map[string]any, 0, len(notifications))
	for _, message := range notifications {
		if message["method"] != "session/update" {
			continue
		}
		params, _ := message["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		if update != nil {
			updates = append(updates, update)
		}
	}
	return updates
}

func sessionIDs(t *testing.T, response map[string]any) []string {
	t.Helper()
	result := resultOf(t, response)
	raw, ok := result["sessions"].([]any)
	if !ok {
		t.Fatalf("session/list sessions = %T", result["sessions"])
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		info, _ := item.(map[string]any)
		id, _ := info["sessionId"].(string)
		if id == "" {
			t.Fatalf("session/list entry has no sessionId: %v", item)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestSessionListFiltersAndPaginates(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	initializeHarness(t, h)

	cwdA := t.TempDir()
	cwdB := t.TempDir()
	for range 51 {
		if _, err := h.service.CreateThread(context.Background(), app.CreateThreadInput{Cwd: cwdA}); err != nil {
			t.Fatalf("CreateThread A: %v", err)
		}
	}
	var lastB string
	for range 2 {
		thread, err := h.service.CreateThread(context.Background(), app.CreateThreadInput{Cwd: cwdB})
		if err != nil {
			t.Fatalf("CreateThread B: %v", err)
		}
		lastB = thread.ID
	}

	response, _ := h.call(2, "session/list", map[string]any{})
	first := sessionIDs(t, response)
	result := resultOf(t, response)
	nextCursor, _ := result["nextCursor"].(string)
	if len(first) != app.DefaultThreadPageLimit {
		t.Fatalf("first page size = %d, want %d", len(first), app.DefaultThreadPageLimit)
	}
	if nextCursor == "" {
		t.Fatal("first page has no nextCursor")
	}
	if first[0] != lastB {
		t.Fatalf("first session = %q, want newest %q", first[0], lastB)
	}

	seen := make(map[string]bool, len(first))
	for _, id := range first {
		if seen[id] {
			t.Fatalf("duplicate session %q on first page", id)
		}
		seen[id] = true
	}

	response, _ = h.call(3, "session/list", map[string]any{"cursor": nextCursor})
	second := sessionIDs(t, response)
	if len(second) != 3 {
		t.Fatalf("second page size = %d, want 3", len(second))
	}
	if _, ok := resultOf(t, response)["nextCursor"]; ok {
		t.Fatalf("last page has nextCursor: %v", resultOf(t, response))
	}
	for _, id := range second {
		if seen[id] {
			t.Fatalf("duplicate session %q across pages", id)
		}
		seen[id] = true
	}
	if len(seen) != 53 {
		t.Fatalf("paged sessions = %d, want 53", len(seen))
	}

	response, _ = h.call(4, "session/list", map[string]any{"cwd": cwdA})
	filtered := sessionIDs(t, response)
	if len(filtered) != app.DefaultThreadPageLimit {
		t.Fatalf("filtered first page = %d, want %d", len(filtered), app.DefaultThreadPageLimit)
	}
	for _, id := range filtered {
		detail, err := h.service.GetThread(context.Background(), id)
		if err != nil {
			t.Fatalf("GetThread %q: %v", id, err)
		}
		if detail.Thread.Cwd != cwdA {
			t.Fatalf("filtered session cwd = %q, want %q", detail.Thread.Cwd, cwdA)
		}
	}
	response, _ = h.call(5, "session/list", map[string]any{"cwd": "relative/path"})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("relative cwd error code = %d", code)
	}
	response, _ = h.call(6, "session/list", map[string]any{"cursor": "not-a-cursor"})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("invalid cursor error code = %d", code)
	}
	response, _ = h.call(7, "session/list", nil)
	if ids := sessionIDs(t, response); len(ids) != app.DefaultThreadPageLimit {
		t.Fatalf("session/list without params = %d sessions", len(ids))
	}
}

func TestSessionResumeReplaysHistoryAndReconnectsMCP(t *testing.T) {
	cwd := t.TempDir()
	exitMarker := filepath.Join(t.TempDir(), "mcp-exit")
	h := newHarness(t, scriptedModel(
		reasoningTextStep("planned the answer", "first answer"),
		toolCallStep(llm.ToolCall{
			CallID: "call_render",
			Name:   "t3-code_html_render",
			Input:  []byte(`{"title":"preview"}`),
		}),
		textStep("done"),
	))
	initializeHarness(t, h)

	response, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	messageID := promptWithMessageID(t, h, 3, sessionID, "remember this")
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })

	response, _ = h.call(4, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)
	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread after close: %v", err)
	}
	if len(detail.Messages) != 2 {
		t.Fatalf("persisted messages after close = %d", len(detail.Messages))
	}
	response, _ = h.call(5, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)

	response, notifications := h.call(6, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
		"mcpServers": []any{helperServer(helperEnv("CODJENT_MCP_EXIT_FILE=" + exitMarker))},
	})
	result := resultOf(t, response)
	if _, ok := result["configOptions"]; !ok {
		t.Fatalf("session/resume has no configOptions: %v", result)
	}

	updates := sessionUpdates(notifications)
	if len(updates) == 0 {
		t.Fatal("session/resume replayed no updates")
	}
	sawUser, sawThought, sawText, sawComplete, sawIdle := false, false, false, false, false
	completeIndex, idleIndex := -1, -1
	for index, update := range updates {
		switch update["sessionUpdate"] {
		case "user_message":
			if update["messageId"] != messageID {
				t.Fatalf("replayed user messageId = %v, want %q", update["messageId"], messageID)
			}
			content, _ := update["content"].([]any)
			if len(content) == 0 {
				t.Fatalf("replayed user message has no content: %v", update)
			}
			first, _ := content[0].(map[string]any)
			if first["type"] != "text" || first["text"] != "remember this" {
				t.Fatalf("replayed user content = %v", content)
			}
			sawUser = true
		case "agent_thought", "agent_thought_chunk":
			sawThought = true
		case "agent_message", "agent_message_chunk":
			sawText = true
		case "replay_complete":
			sawComplete = true
			completeIndex = index
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
				idleIndex = index
			}
		}
	}
	if !sawUser || !sawThought || !sawText || !sawComplete || !sawIdle {
		t.Fatalf("replay coverage: user=%t thought=%t text=%t complete=%t idle=%t",
			sawUser, sawThought, sawText, sawComplete, sawIdle)
	}
	if completeIndex < 0 || idleIndex < completeIndex {
		t.Fatalf("replay order: complete=%d idle=%d", completeIndex, idleIndex)
	}
	// Clear the replay backlog queued by call before reading live run updates.
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })

	// The resumed session is active with freshly connected MCP tools.
	response, _ = h.call(7, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "render again"}},
	})
	resultOf(t, response)
	trace := h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	initial := trace.toolCalls["call_render"][0]
	assertMCPIdentity(t, initial, "t3-code", "html_render")
	if status := trace.lastUpdate("call_render")["status"]; status != "completed" {
		t.Fatalf("resumed MCP tool status = %v", status)
	}

	response, _ = h.call(8, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)
	if _, err := os.Stat(exitMarker); err != nil {
		t.Fatalf("session/close did not release the MCP subprocess: %v", err)
	}
}

func TestSessionForkClonesMessagesAndDiverges(t *testing.T) {
	cwd := t.TempDir()
	exitMarker := filepath.Join(t.TempDir(), "fork-mcp-exit")
	h := newHarness(t, scriptedModel(
		textStep("parent answer"),
		toolCallStep(llm.ToolCall{
			CallID: "call_render",
			Name:   "t3-code_html_render",
			Input:  []byte(`{"title":"fork preview"}`),
		}),
		textStep("fork done"),
		textStep("parent again"),
	))
	initializeHarness(t, h)

	response, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	sourceID, _ := resultOf(t, response)["sessionId"].(string)
	promptWithMessageID(t, h, 3, sourceID, "parent turn")
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })

	response, _ = h.call(4, "session/fork", map[string]any{
		"sessionId":  sourceID,
		"cwd":        cwd,
		"mcpServers": []any{helperServer(helperEnv("CODJENT_MCP_EXIT_FILE=" + exitMarker))},
	})
	result := resultOf(t, response)
	forkID, _ := result["sessionId"].(string)
	if forkID == "" || forkID == sourceID {
		t.Fatalf("fork sessionId = %q (source %q)", forkID, sourceID)
	}
	if _, ok := result["configOptions"]; !ok {
		t.Fatalf("fork has no configOptions: %v", result)
	}

	source, err := h.service.GetThread(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("GetThread source: %v", err)
	}
	fork, err := h.service.GetThread(context.Background(), forkID)
	if err != nil {
		t.Fatalf("GetThread fork: %v", err)
	}
	if len(source.Messages) != 2 || len(fork.Messages) != 2 {
		t.Fatalf("cloned transcript lengths: source=%d fork=%d", len(source.Messages), len(fork.Messages))
	}
	for index := range source.Messages {
		if source.Messages[index].ID == fork.Messages[index].ID {
			t.Fatalf("fork reused message ID %q", source.Messages[index].ID)
		}
	}

	promptWithMessageID(t, h, 5, forkID, "fork turn")
	trace := h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	assertMCPIdentity(t, trace.toolCalls["call_render"][0], "t3-code", "html_render")

	source, err = h.service.GetThread(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("GetThread source after fork turn: %v", err)
	}
	if len(source.Messages) != 2 {
		t.Fatalf("fork turn changed source transcript: %d messages", len(source.Messages))
	}
	fork, err = h.service.GetThread(context.Background(), forkID)
	if err != nil {
		t.Fatalf("GetThread fork after turn: %v", err)
	}
	if len(fork.Messages) != 6 {
		t.Fatalf("fork transcript = %d messages, want 6", len(fork.Messages))
	}

	promptWithMessageID(t, h, 6, sourceID, "parent turn again")
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	source, err = h.service.GetThread(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("GetThread source after second turn: %v", err)
	}
	if len(source.Messages) != 4 {
		t.Fatalf("parent transcript = %d messages, want 4", len(source.Messages))
	}

	response, _ = h.call(7, "session/fork", map[string]any{"sessionId": "missing"})
	if code := errorCode(t, response); code != codeUnknownSession {
		t.Fatalf("unknown fork error code = %d", code)
	}
	response, _ = h.call(8, "session/close", map[string]any{"sessionId": forkID})
	resultOf(t, response)
	if _, err := os.Stat(exitMarker); err != nil {
		t.Fatalf("fork MCP subprocess was not released: %v", err)
	}
}

func TestSessionDeleteCancelsRunsAndRemovesPersistedHistory(t *testing.T) {
	h := newHarness(t, func() llm.Model {
		return mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
			func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
				return &blockingStream{ctx: ctx}, nil
			},
		))
	})
	initializeHarness(t, h)

	cwd := t.TempDir()
	response, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	activeID, _ := resultOf(t, response)["sessionId"].(string)
	response, _ = h.call(3, "session/new", map[string]any{"cwd": cwd})
	keepID, _ := resultOf(t, response)["sessionId"].(string)

	response, _ = h.call(4, "session/prompt", map[string]any{
		"sessionId": activeID,
		"prompt":    []any{map[string]any{"type": "text", "text": "block forever"}},
	})
	resultOf(t, response)
	if update := h.nextUpdate("state_update"); update["state"] != "running" {
		t.Fatalf("prompt state = %v", update["state"])
	}

	response, notifications := h.call(5, "session/delete", map[string]any{"sessionId": activeID})
	resultOf(t, response)
	sawIdle := false
	for _, update := range sessionUpdates(notifications) {
		if update["sessionUpdate"] == "state_update" && update["state"] == "idle" {
			sawIdle = true
			if update["stopReason"] != "cancelled" { //nolint:misspell // ACP spelling.
				t.Fatalf("delete stopReason = %v", update["stopReason"])
			}
		}
	}
	if !sawIdle {
		t.Fatal("delete did not report the canceled run's idle state")
	}

	if _, err := h.service.GetThread(context.Background(), activeID); !errors.Is(err, app.ErrThreadNotFound) {
		t.Fatalf("deleted thread still readable: %v", err)
	}
	ids := sessionIDs(t, mustCall(t, h, 6, "session/list", map[string]any{}))
	if len(ids) != 1 || ids[0] != keepID {
		t.Fatalf("session/list after delete = %v, want [%q]", ids, keepID)
	}

	response, _ = h.call(7, "session/delete", map[string]any{"sessionId": "missing"})
	if code := errorCode(t, response); code != codeUnknownSession {
		t.Fatalf("unknown delete error code = %d", code)
	}
}

func TestSessionResumeAndForkPreserveOmittedRoots(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	initializeHarness(t, h)
	cwd := t.TempDir()
	extra := t.TempDir()

	response, _ := h.call(2, "session/new", map[string]any{
		"cwd":                   cwd,
		"additionalDirectories": []string{extra},
	})
	sourceID, _ := resultOf(t, response)["sessionId"].(string)

	response, _ = h.call(3, "session/fork", map[string]any{
		"sessionId": sourceID,
		"cwd":       cwd,
	})
	forkID, _ := resultOf(t, response)["sessionId"].(string)
	fork, err := h.service.GetThread(context.Background(), forkID)
	if err != nil {
		t.Fatalf("GetThread fork: %v", err)
	}
	if !slices.Equal(fork.Thread.AdditionalDirs, []string{extra}) {
		t.Fatalf("fork omitted roots = %v, want [%q]", fork.Thread.AdditionalDirs, extra)
	}

	response, _ = h.call(4, "session/fork", map[string]any{
		"sessionId":             sourceID,
		"cwd":                   cwd,
		"additionalDirectories": []any{},
	})
	clearedForkID, _ := resultOf(t, response)["sessionId"].(string)
	clearedFork, err := h.service.GetThread(context.Background(), clearedForkID)
	if err != nil {
		t.Fatalf("GetThread cleared fork: %v", err)
	}
	if len(clearedFork.Thread.AdditionalDirs) != 0 {
		t.Fatalf("fork explicit empty roots = %v", clearedFork.Thread.AdditionalDirs)
	}

	response, _ = h.call(5, "session/close", map[string]any{"sessionId": sourceID})
	resultOf(t, response)
	response, _ = h.call(6, "session/resume", map[string]any{
		"sessionId": sourceID,
		"cwd":       cwd,
	})
	resultOf(t, response)
	resumed, err := h.service.GetThread(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("GetThread resumed: %v", err)
	}
	if !slices.Equal(resumed.Thread.AdditionalDirs, []string{extra}) {
		t.Fatalf("resume omitted roots = %v, want [%q]", resumed.Thread.AdditionalDirs, extra)
	}

	response, _ = h.call(7, "session/close", map[string]any{"sessionId": sourceID})
	resultOf(t, response)
	response, _ = h.call(8, "session/resume", map[string]any{
		"sessionId":             sourceID,
		"cwd":                   cwd,
		"additionalDirectories": []any{},
	})
	resultOf(t, response)
	cleared, err := h.service.GetThread(context.Background(), sourceID)
	if err != nil {
		t.Fatalf("GetThread cleared resume: %v", err)
	}
	if len(cleared.Thread.AdditionalDirs) != 0 {
		t.Fatalf("resume explicit empty roots = %v", cleared.Thread.AdditionalDirs)
	}
}

func TestSessionResumeFailureKeepsSessionUsable(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("still alive") })
	initializeHarness(t, h)
	cwd := t.TempDir()
	sessionID := createSession(t, h, 2, cwd, nil)

	response, _ := h.call(3, "session/resume", map[string]any{
		"sessionId": sessionID,
		"cwd":       cwd,
		"mcpServers": []any{map[string]any{
			"type":    "stdio",
			"name":    "broken",
			"command": "relative-command",
		}},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("invalid mcpServers error code = %d", code)
	}

	promptWithMessageID(t, h, 4, sessionID, "still there?")
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })

	response, _ = h.call(5, "session/resume", map[string]any{
		"sessionId":             sessionID,
		"cwd":                   cwd,
		"additionalDirectories": []any{filepath.Join(cwd, "missing-root")},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("invalid additionalDirectories error code = %d", code)
	}

	promptWithMessageID(t, h, 6, sessionID, "still there after roots failure?")
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
}

func TestSessionResumeRejectsUnknownAndUnsupportedCursors(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	initializeHarness(t, h)

	response, _ := h.call(2, "session/resume", map[string]any{"sessionId": "missing"})
	if code := errorCode(t, response); code != codeUnknownSession {
		t.Fatalf("unknown resume error code = %d", code)
	}

	cwd := t.TempDir()
	response, _ = h.call(3, "session/new", map[string]any{"cwd": cwd})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	response, _ = h.call(4, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "message"},
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("unsupported cursor error code = %d", code)
	}
	response, _ = h.call(5, "session/resume", map[string]any{
		"sessionId": sessionID,
		"cwd":       t.TempDir(),
	})
	if code := errorCode(t, response); code != codeInvalidParams {
		t.Fatalf("mismatched cwd error code = %d", code)
	}
	response, _ = h.call(6, "session/close", map[string]any{"sessionId": "missing"})
	resultOf(t, response)
}

func mustCall(t *testing.T, h *harness, id int, method string, params any) map[string]any {
	t.Helper()
	response, _ := h.call(id, method, params)
	return response
}

func TestReplayMapsToolResultsAndImages(t *testing.T) {
	h := newHarness(t, scriptedModel(
		toolCallStep(llm.ToolCall{
			CallID: "call_edit",
			Name:   "write_file",
			Input:  []byte(`{"path":"note.txt","content":"hello"}`),
		}),
		textStep("written"),
	))
	initializeHarness(t, h)
	cwd := t.TempDir()

	response, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	messageID := promptWithMessageID(t, h, 3, sessionID, "write a file")
	h.drain(func(permission map[string]any) string {
		return permissionAllowOnce
	})

	if _, err := os.Stat(filepath.Join(cwd, "note.txt")); err != nil {
		t.Fatalf("tool did not write the file: %v", err)
	}
	response, _ = h.call(4, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)

	response, notifications := h.call(5, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	resultOf(t, response)
	updates := sessionUpdates(notifications)
	var call map[string]any
	sawResult := false
	for _, update := range updates {
		switch update["sessionUpdate"] {
		case "user_message":
			if update["messageId"] != messageID {
				t.Fatalf("replayed prompt ID = %v, want %q", update["messageId"], messageID)
			}
		case "tool_call":
			if update["toolCallId"] == "call_edit" {
				call = update
			}
		case "tool_call_update":
			if update["toolCallId"] == "call_edit" {
				sawResult = true
			}
		}
	}
	if call == nil {
		t.Fatal("replay omitted the persisted tool call")
	}
	if call["status"] != "completed" {
		t.Fatalf("replayed tool status = %v", call["status"])
	}
	content, _ := call["content"].([]any)
	if len(content) != 1 || sawResult {
		t.Fatalf("replayed tool content = %v, separate update = %t", content, sawResult)
	}
	if title, _ := call["title"].(string); !strings.Contains(title, "note.txt") {
		t.Fatalf("replayed tool title = %q", title)
	}
}

func TestReplayIncludesImageParts(t *testing.T) {
	h := newHarness(t, func() llm.Model { return mockllm.New("hello") })
	initializeHarness(t, h)
	cwd := t.TempDir()

	response, _ := h.call(2, "session/new", map[string]any{"cwd": cwd})
	sessionID, _ := resultOf(t, response)["sessionId"].(string)
	response, _ = h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt": []any{
			map[string]any{"type": "text", "text": "describe"},
			map[string]any{"type": "image", "mimeType": "image/png", "data": testPNG},
		},
	})
	resultOf(t, response)
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission request"); return "" })
	response, _ = h.call(4, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, response)

	response, notifications := h.call(5, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	resultOf(t, response)
	sawImage := false
	for _, update := range sessionUpdates(notifications) {
		if update["sessionUpdate"] != "user_message" {
			continue
		}
		content, _ := update["content"].([]any)
		for _, item := range content {
			block, _ := item.(map[string]any)
			if block["type"] == "image" && block["mimeType"] == "image/png" && block["data"] == testPNG {
				sawImage = true
			}
		}
	}
	if !sawImage {
		t.Fatal("replay omitted the persisted image part")
	}
}
