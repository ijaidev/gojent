package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func taskCreateCall(callID, title string) llm.ToolCall {
	input, _ := json.Marshal(map[string]string{"title": title})
	return llm.ToolCall{CallID: callID, Name: "task_create", Input: input}
}

func taskUpdateCall(callID, taskID, status string) llm.ToolCall {
	input, _ := json.Marshal(map[string]string{"id": taskID, "status": status})
	return llm.ToolCall{CallID: callID, Name: "task_update", Input: input}
}

func writeFileCall(callID, path, content string) llm.ToolCall {
	input, _ := json.Marshal(map[string]string{"path": path, "content": content})
	return llm.ToolCall{CallID: callID, Name: "write_file", Input: input}
}

func setCollaborationMode(t *testing.T, h *harness, id int, sessionID, value string) {
	t.Helper()
	response, _ := h.call(id, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  "collaboration_mode",
		"type":      "id",
		"value":     value,
	})
	resultOf(t, response)
}

func planEntries(t *testing.T, update map[string]any) []any {
	t.Helper()
	plan, ok := update["plan"].(map[string]any)
	if !ok {
		t.Fatalf("plan_update plan = %T (%v)", update["plan"], update)
	}
	if plan["type"] != "items" {
		t.Fatalf("plan type = %v, want items", plan["type"])
	}
	if plan["planId"] == "" || plan["planId"] == nil {
		t.Fatalf("plan has no planId: %v", plan)
	}
	entries, ok := plan["entries"].([]any)
	if !ok {
		t.Fatalf("plan entries = %T (%v)", plan["entries"], plan)
	}
	return entries
}

func TestPlanModeDeniesMutatingToolsAndEmitsTaskUpdates(t *testing.T) {
	cwd := t.TempDir()
	target := filepath.Join(cwd, "note.txt")
	execMarker := filepath.Join(cwd, "exec-ran")
	writeTempFile(t, target, "alpha\n")

	requests := &requestLog{}
	h := newHarness(t, recordingModel(requests,
		toolCallStep(
			llm.ToolCall{CallID: "call_read", Name: "read_file", Input: json.RawMessage(`{"path":"note.txt"}`)},
			writeFileCall("call_write", "note.txt", "changed\n"),
			executeCommandCall("call_exec", "touch "+execMarker),
			taskCreateCall("call_create", "Inspect the workspace"),
			taskUpdateCall("call_update", "1", "in_progress"),
		),
		textStep("plan ready"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)
	setCollaborationMode(t, h, 3, sessionID, "plan")
	promptText(h, 4, sessionID, "plan the work")

	trace := h.drain(func(permission map[string]any) string {
		t.Fatalf("plan mode asked for permission: %v", permission)
		return ""
	})
	if len(trace.permissions) != 0 {
		t.Fatalf("plan mode made %d permission requests", len(trace.permissions))
	}

	if status := trace.lastUpdate("call_read")["status"]; status != "completed" {
		t.Fatalf("read status = %v, want completed", status)
	}
	if status := trace.lastUpdate("call_write")["status"]; status != "failed" {
		t.Fatalf("write status = %v, want failed", status)
	}
	if status := trace.lastUpdate("call_exec")["status"]; status != "failed" {
		t.Fatalf("execute status = %v, want failed", status)
	}
	if output, _ := trace.lastUpdate("call_write")["rawOutput"].(string); !strings.Contains(output, "Plan mode") {
		t.Fatalf("write denial = %q, want plan-mode feedback", output)
	}
	if status := trace.lastUpdate("call_create")["status"]; status != "completed" {
		t.Fatalf("task_create status = %v, want completed", status)
	}
	if status := trace.lastUpdate("call_update")["status"]; status != "completed" {
		t.Fatalf("task_update status = %v, want completed", status)
	}

	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(content) != "alpha\n" {
		t.Fatalf("plan mode changed the workspace: %q", content)
	}
	if _, err := os.Stat(execMarker); !os.IsNotExist(err) {
		t.Fatalf("denied execute_command produced a side effect: %v", err)
	}

	if len(trace.plans) != 2 {
		t.Fatalf("plan_update count = %d, want 2: %v", len(trace.plans), trace.plans)
	}
	first := planEntries(t, trace.plans[0])
	if len(first) != 1 {
		t.Fatalf("first plan entries = %v", first)
	}
	firstEntry, _ := first[0].(map[string]any)
	if firstEntry["content"] != "Inspect the workspace" || firstEntry["status"] != "pending" ||
		firstEntry["priority"] != "medium" {
		t.Fatalf("first plan entry = %v", firstEntry)
	}
	second := planEntries(t, trace.plans[1])
	if len(second) != 1 {
		t.Fatalf("second plan entries = %v", second)
	}
	secondEntry, _ := second[0].(map[string]any)
	if secondEntry["status"] != "in_progress" || secondEntry["priority"] != "medium" {
		t.Fatalf("second plan entry = %v", secondEntry)
	}

	logged := requests.all()
	if len(logged) == 0 {
		t.Fatal("model received no request")
	}
	system := requestSystemText(logged[0])
	if !strings.Contains(system, "Plan mode") {
		t.Fatalf("system context is missing plan instructions: %q", system)
	}
	names := requestTools(logged[0])
	for _, want := range []string{"task_create", "task_list", "task_update"} {
		if !containsTool(names, want) {
			t.Fatalf("run tools = %v, want %q", names, want)
		}
	}
}

func TestTaskUpdateRejectsUnknownStatus(t *testing.T) {
	h := newHarness(t, scriptedModel(
		toolCallStep(
			taskCreateCall("call_create", "Inspect the workspace"),
			taskUpdateCall("call_update", "1", "done"),
			llm.ToolCall{CallID: "call_list", Name: "task_list", Input: json.RawMessage(`{}`)},
		),
		textStep("done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)
	promptText(h, 3, sessionID, "update the task")

	trace := h.drain(func(permission map[string]any) string {
		t.Fatalf("task tools requested permission: %v", permission)
		return ""
	})
	if status := trace.lastUpdate("call_create")["status"]; status != "completed" {
		t.Fatalf("task_create status = %v, want completed", status)
	}
	if status := trace.lastUpdate("call_update")["status"]; status != "failed" {
		t.Fatalf("invalid task_update status = %v, want failed", status)
	}
	if output, _ := trace.lastUpdate("call_update")["rawOutput"].(string); !strings.Contains(output, "invalid status") {
		t.Fatalf("task_update failure = %q, want an invalid-status error", output)
	}
	if status := trace.lastUpdate("call_list")["status"]; status != "completed" {
		t.Fatalf("task_list status = %v, want completed", status)
	}
	if output, _ := trace.lastUpdate("call_list")["rawOutput"].(string); !strings.Contains(output, `"status":"pending"`) {
		t.Fatalf("task_list output = %q, want the task still pending", output)
	}
	if len(trace.plans) != 1 {
		t.Fatalf("plan_update count = %d, want only the create update", len(trace.plans))
	}
}

func TestPlanModeAllowsAskUserElicitation(t *testing.T) {
	h := newHarness(t, scriptedModel(
		toolCallStep(askUserCall("call_ask",
			map[string]any{"id": "scope", "question": "Any scope to exclude?", "type": "text"},
		)),
		textStep("plan ready"),
	))
	initializeHarnessWith(t, h, formElicitationCapabilities())
	sessionID := createSession(t, h, 2, t.TempDir(), nil)
	setCollaborationMode(t, h, 3, sessionID, "plan")
	promptText(h, 4, sessionID, "plan and ask")

	trace := h.drainInteractive(func(permission map[string]any) string {
		t.Fatalf("plan mode asked for elicitation permission: %v", permission)
		return ""
	}, func(message map[string]any) map[string]any {
		if params := elicitationParams(t, message); params["mode"] != "form" {
			t.Fatalf("elicitation params = %v", params)
		}
		return map[string]any{
			"action":  "accept",
			"content": map[string]any{"scope": "none"},
		}
	})
	if len(trace.elicitations) != 1 {
		t.Fatalf("elicitation requests = %d, want 1", len(trace.elicitations))
	}
	if status := trace.lastUpdate("call_ask")["status"]; status != "completed" {
		t.Fatalf("ask_user status = %v, want completed", status)
	}
}

func TestPlanModeDeniesNonReadOnlyMCPTools(t *testing.T) {
	cwd := t.TempDir()
	effectMarker := filepath.Join(cwd, "mcp-ran")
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
	setCollaborationMode(t, h, 3, sessionID, "plan")
	promptText(h, 4, sessionID, "inspect without changing anything")

	trace := h.drain(func(permission map[string]any) string {
		t.Fatalf("plan mode asked for MCP permission: %v", permission)
		return ""
	})
	if len(trace.permissions) != 0 {
		t.Fatalf("plan mode made %d permission requests", len(trace.permissions))
	}
	if status := trace.lastUpdate("call_read")["status"]; status != "completed" {
		t.Fatalf("read-only MCP status = %v, want completed", status)
	}
	if status := trace.lastUpdate("call_write")["status"]; status != "failed" {
		t.Fatalf("non-read-only MCP status = %v, want failed", status)
	}
	if output, _ := trace.lastUpdate("call_write")["rawOutput"].(string); !strings.Contains(output, "Plan mode") {
		t.Fatalf("MCP denial = %q, want plan-mode feedback", output)
	}
	if _, err := os.Stat(effectMarker); !os.IsNotExist(err) {
		t.Fatalf("denied MCP tool produced a side effect: %v", err)
	}
}

func TestTasksRehydrateOnResumeAndReplayPlanUpdate(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, scriptedModel(
		toolCallStep(
			taskCreateCall("call_create_1", "Inspect workspace"),
			taskCreateCall("call_create_2", "Write tests"),
			taskUpdateCall("call_update_1", "1", "in_progress"),
			taskUpdateCall("call_update_bad", "2", "done"),
		),
		textStep("turn 1 done"),
		toolCallStep(
			taskUpdateCall("call_update_2", "2", "completed"),
			taskCreateCall("call_create_3", "Ship it"),
		),
		textStep("turn 2 done"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)

	promptText(h, 3, sessionID, "start planning")
	trace1 := h.drain(func(permission map[string]any) string {
		t.Fatalf("task tools requested permission: %v", permission)
		return ""
	})
	if status := trace1.lastUpdate("call_update_bad")["status"]; status != "failed" {
		t.Fatalf("bad task_update status = %v, want failed", status)
	}

	closeResp, _ := h.call(4, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, closeResp)

	resumeResp, notifications := h.call(5, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	resultOf(t, resumeResp)

	updates := sessionUpdates(notifications)
	planIndex := -1
	completeIndex := -1
	var replayedPlan map[string]any
	for idx, upd := range updates {
		switch upd["sessionUpdate"] {
		case "plan_update":
			planIndex = idx
			replayedPlan = upd
		case "replay_complete":
			completeIndex = idx
		}
	}
	if replayedPlan == nil {
		t.Fatalf("session/resume replay emitted no plan_update: %v", updates)
	}
	if completeIndex < 0 || planIndex >= completeIndex {
		t.Fatalf("plan_update index = %d, replay_complete index = %d; want plan_update before replay_complete", planIndex, completeIndex)
	}
	entries := planEntries(t, replayedPlan)
	if len(entries) != 2 {
		t.Fatalf("replayed plan entries = %v, want 2", entries)
	}
	e0, _ := entries[0].(map[string]any)
	e1, _ := entries[1].(map[string]any)
	if e0["content"] != "Inspect workspace" || e0["status"] != "in_progress" {
		t.Fatalf("replayed entry[0] = %v", e0)
	}
	if e1["content"] != "Write tests" || e1["status"] != "pending" {
		t.Fatalf("replayed entry[1] = %v", e1)
	}
	// Clear the replay backlog queued by call before reading live run updates.
	h.drain(func(map[string]any) string {
		t.Fatal("unexpected permission request during replay drain")
		return ""
	})

	promptText(h, 6, sessionID, "finish tasks")
	trace2 := h.drain(func(permission map[string]any) string {
		t.Fatalf("task tools requested permission after resume: %v", permission)
		return ""
	})
	if status := trace2.lastUpdate("call_update_2")["status"]; status != "completed" {
		t.Fatalf("resumed task_update status = %v, output = %v", status, trace2.lastUpdate("call_update_2")["rawOutput"])
	}
	if status := trace2.lastUpdate("call_create_3")["status"]; status != "completed" {
		t.Fatalf("resumed task_create status = %v, output = %v", status, trace2.lastUpdate("call_create_3")["rawOutput"])
	}
	if output, _ := trace2.lastUpdate("call_create_3")["rawOutput"].(string); !strings.Contains(output, `"id":"3"`) {
		t.Fatalf("resumed task_create output = %q, want id 3", output)
	}
	if len(trace2.plans) != 2 {
		t.Fatalf("resumed plan_update count = %d, want 2", len(trace2.plans))
	}
	finalEntries := planEntries(t, trace2.plans[1])
	if len(finalEntries) != 3 {
		t.Fatalf("final plan entries = %v, want 3", finalEntries)
	}
	f0, _ := finalEntries[0].(map[string]any)
	f1, _ := finalEntries[1].(map[string]any)
	f2, _ := finalEntries[2].(map[string]any)
	if f0["status"] != "in_progress" || f1["status"] != "completed" || f2["content"] != "Ship it" || f2["status"] != "pending" {
		t.Fatalf("final entries = %v", finalEntries)
	}
}

func TestTasksRehydrateIndependentlyOnFork(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, scriptedModel(
		toolCallStep(taskCreateCall("call_create_1", "Draft spec")),
		textStep("created"),
		toolCallStep(
			taskUpdateCall("call_fork_update", "1", "completed"),
			taskCreateCall("call_fork_create", "Implement"),
		),
		textStep("fork updated"),
		toolCallStep(llm.ToolCall{CallID: "call_src_list", Name: "task_list", Input: json.RawMessage(`{}`)}),
		textStep("source listed"),
	))
	initializeHarness(t, h)
	sourceID := createSession(t, h, 2, cwd, nil)

	promptText(h, 3, sourceID, "create task")
	h.drain(func(permission map[string]any) string {
		t.Fatalf("unexpected permission: %v", permission)
		return ""
	})

	forkResp, _ := h.call(4, "session/fork", map[string]any{"sessionId": sourceID})
	forkID, _ := resultOf(t, forkResp)["sessionId"].(string)
	if forkID == "" || forkID == sourceID {
		t.Fatalf("fork sessionId = %q (source %q)", forkID, sourceID)
	}

	promptText(h, 5, forkID, "update fork tasks")
	forkTrace := h.drain(func(permission map[string]any) string {
		t.Fatalf("unexpected permission on fork: %v", permission)
		return ""
	})
	if status := forkTrace.lastUpdate("call_fork_update")["status"]; status != "completed" {
		t.Fatalf("fork task_update status = %v, output = %v", status, forkTrace.lastUpdate("call_fork_update")["rawOutput"])
	}
	if output, _ := forkTrace.lastUpdate("call_fork_create")["rawOutput"].(string); !strings.Contains(output, `"id":"2"`) {
		t.Fatalf("fork task_create output = %q, want id 2", output)
	}

	promptText(h, 6, sourceID, "list source tasks")
	srcTrace := h.drain(func(permission map[string]any) string {
		t.Fatalf("unexpected permission on source: %v", permission)
		return ""
	})
	srcOut, _ := srcTrace.lastUpdate("call_src_list")["rawOutput"].(string)
	if !strings.Contains(srcOut, `"total":1`) || !strings.Contains(srcOut, `"status":"pending"`) {
		t.Fatalf("source task_list = %q, want 1 pending task isolated from fork", srcOut)
	}
}

func TestTasksRehydrateScopedByInvocationOnReusedCallID(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, scriptedModel(
		// Turn 1: create task 1 using CallID "shared_call_id"
		toolCallStep(taskCreateCall("shared_call_id", "Keep me")),
		textStep("turn 1"),
		// Turn 2: failed update reusing the exact same CallID "shared_call_id"
		toolCallStep(taskUpdateCall("shared_call_id", "1", "invalid-status")),
		textStep("turn 2"),
		// Turn 3 after resume: create task 2
		toolCallStep(taskCreateCall("call_after_resume", "Second task")),
		textStep("turn 3"),
	))
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, cwd, nil)

	promptText(h, 3, sessionID, "first turn")
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission"); return "" })

	promptText(h, 4, sessionID, "second turn")
	trace2 := h.drain(func(map[string]any) string { t.Fatal("unexpected permission"); return "" })
	if status := trace2.lastUpdate("shared_call_id")["status"]; status != "failed" {
		t.Fatalf("turn 2 failed update status = %v, want failed", status)
	}

	closeResp, _ := h.call(5, "session/close", map[string]any{"sessionId": sessionID})
	resultOf(t, closeResp)

	resumeResp, notifications := h.call(6, "session/resume", map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	resultOf(t, resumeResp)

	var replayedPlan map[string]any
	for _, upd := range sessionUpdates(notifications) {
		if upd["sessionUpdate"] == "plan_update" {
			replayedPlan = upd
		}
	}
	if replayedPlan == nil {
		t.Fatal("expected replayed plan_update for task 1 despite reused CallID")
	}
	entries := planEntries(t, replayedPlan)
	if len(entries) != 1 {
		t.Fatalf("replayed plan entries = %v, want 1", entries)
	}
	entry0, _ := entries[0].(map[string]any)
	if entry0["content"] != "Keep me" || entry0["status"] != "pending" {
		t.Fatalf("replayed entry[0] = %v", entry0)
	}
	h.drain(func(map[string]any) string { t.Fatal("unexpected permission"); return "" })

	promptText(h, 7, sessionID, "third turn")
	trace3 := h.drain(func(map[string]any) string { t.Fatal("unexpected permission"); return "" })
	if out, _ := trace3.lastUpdate("call_after_resume")["rawOutput"].(string); !strings.Contains(out, `"id":"2"`) {
		t.Fatalf("post-resume task_create output = %q, want id 2", out)
	}
}
