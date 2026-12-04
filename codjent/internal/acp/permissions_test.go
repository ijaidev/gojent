package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
)

func toolCallStep(calls ...llm.ToolCall) []llm.StreamEvent {
	events := []llm.StreamEvent{llm.MessageStart{ID: "tools", Model: "mock-1"}}
	for index, call := range calls {
		events = append(events, llm.PartStart{Index: index, Part: llm.NewToolCallPart(call)})
	}
	events = append(events, llm.MessageEnd{
		FinishReason: llm.FinishReasonTool,
		Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	})
	return events
}

func textStep(text string) []llm.StreamEvent {
	return []llm.StreamEvent{
		llm.MessageStart{ID: "answer", Model: "mock-1"},
		llm.PartStart{Index: 0, Part: llm.NewTextPart(text)},
		llm.MessageEnd{
			FinishReason: llm.FinishReasonStop,
			Usage:        llm.Usage{PromptTokens: 9, CompletionTokens: 1, TotalTokens: 10},
		},
	}
}

// scriptedModel returns a provider model factory that replays model steps in
// order across runs. The last step repeats if a run asks for more.
func scriptedModel(steps ...[]llm.StreamEvent) func() llm.Model {
	var index atomic.Int32
	return func() llm.Model {
		return mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(
			func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
				position := int(index.Add(1)) - 1
				if position >= len(steps) {
					position = len(steps) - 1
				}
				return llm.NewSliceStream(ctx, steps[position]), nil
			},
		))
	}
}

type promptTrace struct {
	updates      []map[string]any
	toolCalls    map[string][]map[string]any
	permissions  []map[string]any
	elicitations []map[string]any
	plans        []map[string]any
}

func (t *promptTrace) toolUpdates(id string) []map[string]any {
	return t.toolCalls[id]
}

func (t *promptTrace) lastUpdate(id string) map[string]any {
	updates := t.toolCalls[id]
	if len(updates) == 0 {
		return nil
	}
	return updates[len(updates)-1]
}

// drain consumes frames until the run reports idle. respond handles each
// permission request; return an option ID or "" for a canceled outcome.
func (h *harness) drain(respond func(permission map[string]any) string) *promptTrace {
	h.t.Helper()
	return h.drainInteractive(respond, nil)
}

// drainInteractive is drain with a responder for elicitation/create. A nil
// elicitation responder declines, and a nil permission responder is never
// reached because callers must pass one.
func (h *harness) drainInteractive(respond func(permission map[string]any) string, elicit func(elicitation map[string]any) map[string]any) *promptTrace {
	h.t.Helper()
	trace := &promptTrace{toolCalls: make(map[string][]map[string]any)}
	for {
		message := h.next()
		switch message["method"] {
		case "session/request_permission":
			trace.permissions = append(trace.permissions, message)
			optionID := respond(message)
			h.respondPermission(message, optionID)
			continue
		case "elicitation/create":
			trace.elicitations = append(trace.elicitations, message)
			result := map[string]any{"action": "decline"}
			if elicit != nil {
				result = elicit(message)
			}
			h.write(map[string]any{
				"jsonrpc": "2.0",
				"id":      message["id"],
				"result":  result,
			})
			continue
		case "session/update":
		default:
			continue
		}
		params, _ := message["params"].(map[string]any)
		update, _ := params["update"].(map[string]any)
		trace.updates = append(trace.updates, update)
		switch update["sessionUpdate"] {
		case "tool_call", "tool_call_update":
			id, _ := update["toolCallId"].(string)
			trace.toolCalls[id] = append(trace.toolCalls[id], update)
		case "plan_update":
			trace.plans = append(trace.plans, update)
		case "state_update":
			if update["state"] == "idle" {
				return trace
			}
		}
	}
}

func (h *harness) respondPermission(permission map[string]any, optionID string) {
	h.t.Helper()
	outcome := map[string]any{}
	if optionID == "" {
		outcome["outcome"] = "cancelled" //nolint:misspell // ACP defines the British spelling.
	} else {
		outcome["outcome"] = "selected"
		outcome["optionId"] = optionID
	}
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      permission["id"],
		"result":  map[string]any{"outcome": outcome},
	})
}

func permissionParams(t *testing.T, permission map[string]any) map[string]any {
	t.Helper()
	params, ok := permission["params"].(map[string]any)
	if !ok {
		t.Fatalf("permission params = %T", permission["params"])
	}
	return params
}

func permissionToolCall(t *testing.T, permission map[string]any) map[string]any {
	t.Helper()
	toolCall, ok := permissionParams(t, permission)["toolCall"].(map[string]any)
	if !ok {
		t.Fatalf("permission toolCall = %T", permissionParams(t, permission)["toolCall"])
	}
	return toolCall
}

func requireOptionKinds(t *testing.T, permission map[string]any) {
	t.Helper()
	options, ok := permissionParams(t, permission)["options"].([]any)
	if !ok {
		t.Fatalf("permission options = %T", permissionParams(t, permission)["options"])
	}
	seen := make(map[string]bool, len(options))
	for _, item := range options {
		option, _ := item.(map[string]any)
		kind, _ := option["kind"].(string)
		seen[kind] = true
		if option["optionId"] == "" || option["name"] == "" {
			t.Fatalf("permission option is incomplete: %v", option)
		}
	}
	for _, kind := range []string{permissionAllowOnce, permissionAllowAlways, permissionRejectOnce, permissionRejectAlways} {
		if !seen[kind] {
			t.Fatalf("permission options missing %q: %v", kind, options)
		}
	}
}

func requireDiff(t *testing.T, content any, path string) map[string]any {
	t.Helper()
	blocks, ok := content.([]any)
	if !ok {
		t.Fatalf("content = %T", content)
	}
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		if block["type"] != "diff" {
			continue
		}
		if block["path"] != path {
			t.Fatalf("diff path = %v, want %q", block["path"], path)
		}
		return block
	}
	t.Fatalf("content has no diff block for %q: %v", path, content)
	return nil
}

func editFileCall(callID, path, oldString, newString string) llm.ToolCall {
	input, _ := json.Marshal(map[string]string{
		"path":       path,
		"old_string": oldString,
		"new_string": newString,
	})
	return llm.ToolCall{CallID: callID, Name: "edit_file", Input: input}
}

func executeCommandCall(callID, command string) llm.ToolCall {
	input, _ := json.Marshal(map[string]string{"command": command})
	return llm.ToolCall{CallID: callID, Name: "execute_command", Input: input}
}

func writeTempFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func promptText(h *harness, id int, sessionID, text string) {
	h.t.Helper()
	response, _ := h.call(id, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	resultOf(h.t, response)
}

func TestPermissionGatingReportsDiffAndRemembersAllowAlways(t *testing.T) {
	cwd := t.TempDir()
	target := filepath.Join(cwd, "note.txt")
	writeTempFile(t, target, "hello world\n")

	h := newHarness(t, scriptedModel(
		toolCallStep(editFileCall("call_edit", "note.txt", "hello", "goodbye")),
		toolCallStep(editFileCall("call_edit_2", "note.txt", "goodbye", "farewell")),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)
	promptText(h, 3, sessionID, "edit the note")

	permissions := 0
	trace := h.drain(func(permission map[string]any) string {
		permissions++
		if permissions > 1 {
			t.Fatalf("allow_always did not suppress the second prompt")
		}
		requireOptionKinds(t, permission)
		toolCall := permissionToolCall(t, permission)
		if toolCall["toolCallId"] != "call_edit" {
			t.Fatalf("permission toolCallId = %v", toolCall["toolCallId"])
		}
		if toolCall["kind"] != "edit" {
			t.Fatalf("permission kind = %v, want edit", toolCall["kind"])
		}
		if title, _ := toolCall["title"].(string); !strings.Contains(title, "note.txt") {
			t.Fatalf("permission title = %q", title)
		}
		locations, _ := toolCall["locations"].([]any)
		if len(locations) != 1 {
			t.Fatalf("permission locations = %v", toolCall["locations"])
		}
		location, _ := locations[0].(map[string]any)
		if location["path"] != target {
			t.Fatalf("permission location path = %v, want %q", location["path"], target)
		}
		diff := requireDiff(t, toolCall["content"], target)
		if diff["oldText"] != "hello world\n" || diff["newText"] != "goodbye world\n" {
			t.Fatalf("permission diff = %v", diff)
		}
		return permissionAllowAlways
	})
	if permissions != 1 {
		t.Fatalf("permission requests = %d, want 1", permissions)
	}

	completed := trace.lastUpdate("call_edit")
	if completed == nil || completed["status"] != "completed" {
		t.Fatalf("call_edit completion = %v", completed)
	}
	diff := requireDiff(t, completed["content"], target)
	if diff["oldText"] != "hello world\n" || diff["newText"] != "goodbye world\n" {
		t.Fatalf("completion diff = %v", diff)
	}
	if status := trace.lastUpdate("call_edit_2")["status"]; status != "completed" {
		t.Fatalf("call_edit_2 status = %v", status)
	}
	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(content) != "farewell world\n" {
		t.Fatalf("file content = %q", content)
	}
	if state := trace.updates[len(trace.updates)-1]; state["stopReason"] != "end_turn" {
		t.Fatalf("terminal update = %v", state)
	}
}

func TestPermissionCancellationAndRejectionDenyWithoutFailingTurn(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		optionID   string
		wantReason string
	}{
		{name: "reject_once", optionID: permissionRejectOnce, wantReason: "denied"},
		{name: "client_canceled", optionID: "", wantReason: "denied by the client"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cwd := t.TempDir()
			marker := filepath.Join(cwd, "marker.txt")
			h := newHarness(t, scriptedModel(
				toolCallStep(executeCommandCall("call_exec", "touch "+marker)),
				textStep("done"),
			))
			initializeHarness(t, h)
			sessionID := createSession(t, h, 2, cwd, nil)
			promptText(h, 3, sessionID, "run the command")

			trace := h.drain(func(permission map[string]any) string {
				requireOptionKinds(t, permission)
				toolCall := permissionToolCall(t, permission)
				if toolCall["kind"] != "execute" {
					t.Fatalf("permission kind = %v, want execute", toolCall["kind"])
				}
				return testCase.optionID
			})
			if len(trace.permissions) != 1 {
				t.Fatalf("permission requests = %d, want 1", len(trace.permissions))
			}
			result := trace.lastUpdate("call_exec")
			if result == nil || result["status"] != "failed" {
				t.Fatalf("denied tool update = %v", result)
			}
			if !strings.Contains(fmt.Sprint(result["rawOutput"]), testCase.wantReason) {
				t.Fatalf("denial output = %v", result["rawOutput"])
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("denied command ran: %v", err)
			}
			if state := trace.updates[len(trace.updates)-1]; state["stopReason"] != "end_turn" {
				t.Fatalf("terminal update = %v, want a usable end_turn turn", state)
			}
			var sawText bool
			for _, update := range trace.updates {
				if update["sessionUpdate"] == "agent_message_chunk" {
					sawText = true
				}
			}
			if !sawText {
				t.Fatal("model did not continue after the denial")
			}
		})
	}
}

func TestPermissionRejectAlwaysIsSessionScoped(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, scriptedModel(
		toolCallStep(executeCommandCall("call_exec_1", "touch "+filepath.Join(cwd, "one.txt"))),
		toolCallStep(executeCommandCall("call_exec_2", "touch "+filepath.Join(cwd, "two.txt"))),
		textStep("done"),
		toolCallStep(executeCommandCall("call_exec_3", "touch "+filepath.Join(cwd, "three.txt"))),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionA := createSession(t, h, 2, cwd, nil)
	promptText(h, 3, sessionA, "run twice")

	permissions := 0
	trace := h.drain(func(permission map[string]any) string {
		permissions++
		if permissions > 1 {
			t.Fatalf("reject_always did not suppress the second prompt")
		}
		return permissionRejectAlways
	})
	if permissions != 1 {
		t.Fatalf("permission requests = %d, want 1", permissions)
	}
	for _, id := range []string{"call_exec_1", "call_exec_2"} {
		update := trace.lastUpdate(id)
		if update == nil || update["status"] != "failed" {
			t.Fatalf("%s update = %v, want failed", id, update)
		}
		if !strings.Contains(fmt.Sprint(update["rawOutput"]), "rejected for this session") {
			t.Fatalf("%s denial = %v", id, update["rawOutput"])
		}
	}

	// A different ACP session must ask again: memory never leaks across sessions.
	sessionB := createSession(t, h, 4, cwd, nil)
	promptText(h, 5, sessionB, "run in another session")
	second := 0
	trace = h.drain(func(permission map[string]any) string {
		second++
		return permissionRejectOnce
	})
	if second != 1 {
		t.Fatalf("second session permission requests = %d, want 1", second)
	}
	if update := trace.lastUpdate("call_exec_3"); update == nil || update["status"] != "failed" {
		t.Fatalf("second session tool update = %v", update)
	}
}

func TestWriteFileEmitsDiffFromSnapshot(t *testing.T) {
	cwd := t.TempDir()
	newTarget := filepath.Join(cwd, "created.txt")
	existingTarget := filepath.Join(cwd, "existing.txt")
	writeTempFile(t, existingTarget, "before\n")

	writeInput, _ := json.Marshal(map[string]string{"path": "created.txt", "content": "fresh\n"})
	overwriteInput, _ := json.Marshal(map[string]string{"path": "existing.txt", "content": "after\n"})
	h := newHarness(t, scriptedModel(
		toolCallStep(
			llm.ToolCall{CallID: "call_new", Name: "write_file", Input: writeInput},
			llm.ToolCall{CallID: "call_overwrite", Name: "write_file", Input: overwriteInput},
		),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)
	promptText(h, 3, sessionID, "write files")

	permissions := 0
	trace := h.drain(func(permission map[string]any) string {
		permissions++
		if permissions > 2 {
			t.Fatalf("unexpected extra permission request")
		}
		toolCall := permissionToolCall(t, permission)
		if toolCall["kind"] != "edit" {
			t.Fatalf("write kind = %v", toolCall["kind"])
		}
		diff := requireDiff(t, toolCall["content"], map[string]string{
			"call_new": newTarget, "call_overwrite": existingTarget,
		}[fmt.Sprint(toolCall["toolCallId"])])
		switch toolCall["toolCallId"] {
		case "call_new":
			if diff["oldText"] != nil || diff["newText"] != "fresh\n" {
				t.Fatalf("new file diff = %v", diff)
			}
		case "call_overwrite":
			if diff["oldText"] != "before\n" || diff["newText"] != "after\n" {
				t.Fatalf("overwrite diff = %v", diff)
			}
		}
		return permissionAllowOnce
	})
	if permissions != 2 {
		t.Fatalf("permission requests = %d, want 2", permissions)
	}

	newDiff := requireDiff(t, trace.lastUpdate("call_new")["content"], newTarget)
	if newDiff["oldText"] != nil || newDiff["newText"] != "fresh\n" {
		t.Fatalf("new file completion diff = %v", newDiff)
	}
	overwriteDiff := requireDiff(t, trace.lastUpdate("call_overwrite")["content"], existingTarget)
	if overwriteDiff["oldText"] != "before\n" || overwriteDiff["newText"] != "after\n" {
		t.Fatalf("overwrite completion diff = %v", overwriteDiff)
	}
	for path, want := range map[string]string{newTarget: "fresh\n", existingTarget: "after\n"} {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(content) != want {
			t.Fatalf("%s content = %q", path, content)
		}
	}
}

func TestPermissionCancellationWhileWaitingStopsTurnCleanly(t *testing.T) {
	cwd := t.TempDir()
	marker := filepath.Join(cwd, "marker.txt")
	h := newHarness(t, scriptedModel(
		toolCallStep(executeCommandCall("call_exec", "touch "+marker)),
		textStep("follow up"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)
	promptText(h, 3, sessionID, "run the command")

	var permission map[string]any
	for permission == nil {
		message := h.next()
		if message["method"] == "session/request_permission" {
			permission = message
		}
	}
	h.notify("session/cancel", map[string]any{"sessionId": sessionID})

	trace := h.drain(func(got map[string]any) string {
		t.Fatalf("permission request %v repeated after cancel", got["id"])
		return ""
	})
	state := trace.updates[len(trace.updates)-1]
	if state["state"] != "idle" || state["stopReason"] != "cancelled" { //nolint:misspell // ACP defines the British spelling.
		t.Fatalf("terminal update = %v", state)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("canceled command ran: %v", err)
	}

	// The session stays usable after a canceled permission wait.
	promptText(h, 4, sessionID, "continue")
	trace = h.drain(func(got map[string]any) string {
		t.Fatalf("follow-up prompt requested permission: %v", got["id"])
		return ""
	})
	state = trace.updates[len(trace.updates)-1]
	if state["stopReason"] != "end_turn" {
		t.Fatalf("follow-up terminal update = %v", state)
	}
}

func TestPermissionPathsUseClientRootsAndNeverLeakOutsideContent(t *testing.T) {
	realRoot := t.TempDir()
	linkParent := t.TempDir()
	linkRoot := filepath.Join(linkParent, "workspace")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeTempFile(t, filepath.Join(realRoot, "note.txt"), "hello\n")

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	writeTempFile(t, secret, "outside secret\n")
	if err := os.Symlink(secret, filepath.Join(realRoot, "escape.txt")); err != nil {
		t.Fatalf("symlink outside file: %v", err)
	}

	h := newHarness(t, scriptedModel(
		toolCallStep(editFileCall("call_inside", "note.txt", "hello", "goodbye")),
		toolCallStep(editFileCall("call_escape", "escape.txt", "outside", "leaked")),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, linkRoot, nil)
	promptText(h, 3, sessionID, "edit inside and outside")

	permissions := 0
	trace := h.drain(func(permission map[string]any) string {
		permissions++
		toolCall := permissionToolCall(t, permission)
		locations, _ := toolCall["locations"].([]any)
		if len(locations) != 1 {
			t.Fatalf("%v locations = %v", toolCall["toolCallId"], toolCall["locations"])
		}
		location, _ := locations[0].(map[string]any)
		switch toolCall["toolCallId"] {
		case "call_inside":
			wantPath := filepath.Join(linkRoot, "note.txt")
			if location["path"] != wantPath {
				t.Fatalf("inside location = %v, want %q", location["path"], wantPath)
			}
			diff := requireDiff(t, toolCall["content"], wantPath)
			if diff["oldText"] != "hello\n" || diff["newText"] != "goodbye\n" {
				t.Fatalf("inside diff = %v", diff)
			}
			return permissionAllowOnce
		case "call_escape":
			if location["path"] != filepath.Join(linkRoot, "escape.txt") {
				t.Fatalf("escape location = %v", location["path"])
			}
			if toolCall["content"] != nil {
				t.Fatalf("outside file content leaked into the diff: %v", toolCall["content"])
			}
			return permissionRejectOnce
		default:
			t.Fatalf("unexpected permission for %v", toolCall["toolCallId"])
			return ""
		}
	})
	if permissions != 2 {
		t.Fatalf("permission requests = %d, want 2", permissions)
	}
	if status := trace.lastUpdate("call_inside")["status"]; status != "completed" {
		t.Fatalf("inside edit status = %v", status)
	}
	if status := trace.lastUpdate("call_escape")["status"]; status != "failed" {
		t.Fatalf("escape edit status = %v", status)
	}
	content, err := os.ReadFile(secret)
	if err != nil {
		t.Fatalf("read outside file: %v", err)
	}
	if string(content) != "outside secret\n" {
		t.Fatalf("outside file changed: %q", content)
	}
}

func TestToolCallReportingKindsLocationsAndDiffs(t *testing.T) {
	cwd := t.TempDir()
	target := filepath.Join(cwd, "note.txt")
	writeTempFile(t, target, "alpha\nbeta\n")

	readInput, _ := json.Marshal(map[string]any{"path": "note.txt", "start_line": 2})
	grepInput, _ := json.Marshal(map[string]any{"query": "alpha", "path": "."})

	h := newHarness(t, scriptedModel(
		toolCallStep(
			llm.ToolCall{CallID: "call_read", Name: "read_file", Input: readInput},
			llm.ToolCall{CallID: "call_grep", Name: "grep_files", Input: grepInput},
			editFileCall("call_edit", "note.txt", "beta", "BETA"),
		),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)
	promptText(h, 3, sessionID, "inspect and edit")

	permissions := 0
	trace := h.drain(func(permission map[string]any) string {
		permissions++
		if toolCall := permissionToolCall(t, permission); toolCall["toolCallId"] != "call_edit" {
			t.Fatalf("unexpected permission for %v", toolCall["toolCallId"])
		}
		return permissionAllowOnce
	})
	if permissions != 1 {
		t.Fatalf("read/search tools prompted: %d permission requests", permissions)
	}

	var readCall, grepCall, editCall map[string]any
	for _, update := range trace.toolUpdates("call_read") {
		if update["sessionUpdate"] == "tool_call" {
			readCall = update
		}
	}
	if readCall == nil || readCall["kind"] != "read" {
		t.Fatalf("read tool_call = %v", readCall)
	}
	if title, _ := readCall["title"].(string); !strings.Contains(title, "note.txt") {
		t.Fatalf("read title = %q", title)
	}
	readLocations, _ := readCall["locations"].([]any)
	if len(readLocations) != 1 {
		t.Fatalf("read locations = %v", readCall["locations"])
	}
	readLocation, _ := readLocations[0].(map[string]any)
	if readLocation["path"] != target || readLocation["line"] != float64(2) {
		t.Fatalf("read location = %v", readLocation)
	}

	for _, update := range trace.toolUpdates("call_grep") {
		if update["sessionUpdate"] == "tool_call" {
			grepCall = update
		}
	}
	if grepCall == nil || grepCall["kind"] != "search" {
		t.Fatalf("grep tool_call = %v", grepCall)
	}
	if title, _ := grepCall["title"].(string); !strings.Contains(title, "alpha") {
		t.Fatalf("grep title = %q", title)
	}
	grepLocations, _ := grepCall["locations"].([]any)
	if len(grepLocations) != 1 {
		t.Fatalf("grep locations = %v", grepCall["locations"])
	}

	for _, update := range trace.toolUpdates("call_edit") {
		if update["sessionUpdate"] == "tool_call" {
			editCall = update
		}
	}
	if editCall == nil || editCall["kind"] != "edit" {
		t.Fatalf("edit tool_call = %v", editCall)
	}
	editLocations, _ := editCall["locations"].([]any)
	if len(editLocations) != 1 {
		t.Fatalf("edit locations = %v", editCall["locations"])
	}
	editLocation, _ := editLocations[0].(map[string]any)
	if editLocation["path"] != target {
		t.Fatalf("edit location = %v", editLocation)
	}

	completed := trace.lastUpdate("call_edit")
	if completed == nil || completed["status"] != "completed" {
		t.Fatalf("edit completion = %v", completed)
	}
	diff := requireDiff(t, completed["content"], target)
	if diff["oldText"] != "alpha\nbeta\n" || diff["newText"] != "alpha\nBETA\n" {
		t.Fatalf("edit diff = %v", diff)
	}
	completedLocations, _ := completed["locations"].([]any)
	if len(completedLocations) != 1 {
		t.Fatalf("completed locations = %v", completed["locations"])
	}
	completedLocation, _ := completedLocations[0].(map[string]any)
	if completedLocation["line"] != float64(2) {
		t.Fatalf("completed edit line = %v, want 2", completedLocation["line"])
	}
}

func TestConcurrentRejectAlwaysBlocksInFlightAllowOnce(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, scriptedModel(textStep("unused")))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)

	sess, rpcErr := h.server.session(sessionID)
	if rpcErr != nil {
		t.Fatalf("session: %v", rpcErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runConcurrent := func(inFlightOption string) {
		t.Helper()
		// Use distinct tool names per sub-case so previous memory doesn't short-circuit.
		toolName := "write_file"
		if inFlightOption == permissionAllowAlways {
			toolName = "edit_file"
		}
		perms := newRunPermissions(false)
		res1Ch := make(chan app.ToolApprovalDecision, 1)
		res2Ch := make(chan app.ToolApprovalDecision, 1)

		go func() {
			dec, err := h.server.approveTool(ctx, sess, perms, app.ToolApprovalRequest{
				ToolCallID: "c1_" + inFlightOption,
				Name:       toolName,
				Arguments:  `{"path":"a.txt"}`,
			})
			if err != nil {
				t.Errorf("approveTool 1: %v", err)
			}
			res1Ch <- dec
		}()
		go func() {
			dec, err := h.server.approveTool(ctx, sess, perms, app.ToolApprovalRequest{
				ToolCallID: "c2_" + inFlightOption,
				Name:       toolName,
				Arguments:  `{"path":"b.txt"}`,
			})
			if err != nil {
				t.Errorf("approveTool 2: %v", err)
			}
			res2Ch <- dec
		}()

		nextPerm := func() map[string]any {
			t.Helper()
			for {
				msg := h.next()
				if msg["method"] == "session/request_permission" {
					return msg
				}
			}
		}

		permsByCallID := make(map[string]map[string]any, 2)
		for len(permsByCallID) < 2 {
			msg := nextPerm()
			tc := permissionToolCall(t, msg)
			callID, _ := tc["toolCallId"].(string)
			permsByCallID[callID] = msg
		}
		perm1 := permsByCallID["c1_"+inFlightOption]
		perm2 := permsByCallID["c2_"+inFlightOption]
		if perm1 == nil || perm2 == nil {
			t.Fatalf("missing expected permission requests: %v", permsByCallID)
		}

		// Record RejectAlways on perm2 first and wait for it to complete.
		h.respondPermission(perm2, permissionRejectAlways)
		dec2 := <-res2Ch
		if dec2.Allow || dec2.Note != "rejected for this session" {
			t.Fatalf("RejectAlways call unexpected decision: %+v", dec2)
		}

		// Now resolve the in-flight perm1 with AllowOnce / AllowAlways; must be blocked.
		h.respondPermission(perm1, inFlightOption)
		dec1 := <-res1Ch
		if dec1.Allow || dec1.Note != "rejected for this session" {
			t.Fatalf("in-flight %s unexpected decision after concurrent RejectAlways: %+v", inFlightOption, dec1)
		}
	}

	runConcurrent(permissionAllowOnce)
	runConcurrent(permissionAllowAlways)
}
