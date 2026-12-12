package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/providers/mockllm"
	"github.com/ijaidev/gojent/tools/subagent"
)

type streamHandlerFunc func(ctx context.Context, req *llm.Request) (llm.Stream, error)

func customStreamModel(fn streamHandlerFunc) func() llm.Model {
	return func() llm.Model {
		return mockllm.New("unused").ApplyOptions(mockllm.WithCustomStreamHandler(fn))
	}
}

func lastUserText(req *llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == llm.RoleUser {
			if text := req.Messages[i].Text(); text != "" {
				return text
			}
		}
	}
	return ""
}

func allToolResults(req *llm.Request) map[string]llm.ToolResult {
	out := make(map[string]llm.ToolResult)
	for _, msg := range req.Messages {
		toolResults := msg.ToolResults()
		for i := range toolResults {
			out[toolResults[i].CallID] = toolResults[i]
		}
	}
	return out
}

func sliceStream(ctx context.Context, events ...llm.StreamEvent) llm.Stream {
	return llm.NewSliceStream(ctx, events)
}

func thoughtAndTextStep(thought, text string) []llm.StreamEvent {
	return []llm.StreamEvent{
		llm.MessageStart{ID: "answer", Model: "mock-1"},
		llm.PartStart{Index: 0, Part: llm.NewReasoningPart(thought)},
		llm.PartStart{Index: 1, Part: llm.NewTextPart(text)},
		llm.MessageEnd{
			FinishReason: llm.FinishReasonStop,
			Usage:        llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
		},
	}
}

func findSubagentIDFromResult(res llm.ToolResult) (subagentID, sessionID string, err error) {
	var snap subagent.Snapshot
	if err := json.Unmarshal([]byte(res.Text()), &snap); err != nil {
		return "", "", fmt.Errorf("unmarshal snapshot %q: %w", res.Text(), err)
	}
	return snap.SubagentID, snap.SessionID, nil
}

func hasSessionContentItem(update map[string]any, wantSessionID string) bool {
	content, _ := update["content"].([]any)
	for _, item := range content {
		block, _ := item.(map[string]any)
		if block["type"] == "session" && block["sessionId"] == wantSessionID {
			return true
		}
	}
	return false
}

type recordedFrame struct {
	sessionID string
	method    string
	raw       map[string]any
	update    map[string]any
}

func collectUntilRootIdle(h *harness, rootSessionID string, respond func(permission map[string]any) string, onUpdate func(frame recordedFrame)) []recordedFrame {
	h.t.Helper()
	var frames []recordedFrame
	for {
		msg := h.next()
		method, _ := msg["method"].(string)
		switch method {
		case "session/request_permission":
			params, _ := msg["params"].(map[string]any)
			sid, _ := params["sessionId"].(string)
			frame := recordedFrame{sessionID: sid, method: method, raw: msg}
			frames = append(frames, frame)
			if onUpdate != nil {
				onUpdate(frame)
			}
			opt := ""
			if respond != nil {
				opt = respond(msg)
			}
			h.respondPermission(msg, opt)
		case "session/update":
			params, _ := msg["params"].(map[string]any)
			sid, _ := params["sessionId"].(string)
			upd, _ := params["update"].(map[string]any)
			frame := recordedFrame{sessionID: sid, method: method, raw: msg, update: upd}
			frames = append(frames, frame)
			if onUpdate != nil {
				onUpdate(frame)
			}
			if sid == rootSessionID && upd["sessionUpdate"] == "state_update" && upd["state"] == "idle" {
				return frames
			}
		default:
			frames = append(frames, recordedFrame{method: method, raw: msg})
		}
	}
}

func TestSubagentsACPStreamingLinksCancelRestrictedMethodsAndReplay(t *testing.T) {
	cwd := t.TempDir()
	notePath := filepath.Join(cwd, "info.txt")
	if err := os.WriteFile(notePath, []byte("subagent-visible\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	childBlockedEntered := make(chan struct{})
	releaseBlockedChild := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() {
		closeOnce.Do(func() { close(releaseBlockedChild) })
	})

	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)

		switch prompt {
		case "inspect note":
			if _, ok := results["child_read"]; !ok {
				input, _ := json.Marshal(map[string]string{"path": "info.txt"})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "child_read",
					Name:   "read_file",
					Input:  input,
				})...), nil
			}
			return sliceStream(ctx, thoughtAndTextStep("analyzed info", "child read complete")...), nil

		case "follow up task":
			return sliceStream(ctx, textStep("follow up complete")...), nil

		case "start subagent workflow":
			if _, ok := results["p_spawn"]; !ok {
				input, _ := json.Marshal(map[string]any{
					"profile":     "worker",
					"title":       "Research Worker",
					"description": "Inspect files",
					"prompt":      "inspect note",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_spawn",
					Name:   "subagent_spawn",
					Input:  input,
				})...), nil
			}
			if _, ok := results["p_send"]; !ok {
				subID, _, err := findSubagentIDFromResult(results["p_spawn"])
				if err != nil {
					return nil, err
				}
				input, _ := json.Marshal(map[string]any{
					"subagent_id": subID,
					"prompt":      "follow up task",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_send",
					Name:   "subagent_send",
					Input:  input,
				})...), nil
			}
			if _, ok := results["p_wait"]; !ok {
				subID, _, err := findSubagentIDFromResult(results["p_spawn"])
				if err != nil {
					return nil, err
				}
				input, _ := json.Marshal(map[string]any{
					"subagent_ids": []string{subID},
					"mode":         "all",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_wait",
					Name:   "subagent_wait",
					Input:  input,
				})...), nil
			}
			return sliceStream(ctx, textStep("workflow done")...), nil

		case "block until canceled":
			close(childBlockedEntered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-releaseBlockedChild:
				return sliceStream(ctx, textStep("unblocked")...), nil
			}

		case "fast sibling":
			return sliceStream(ctx, textStep("sibling finished")...), nil

		case "cancel test":
			if _, ok := results["p_spawn_a"]; !ok {
				inA, _ := json.Marshal(map[string]any{
					"profile":    "worker",
					"title":      "Child A",
					"prompt":     "block until canceled",
					"background": true,
				})
				inB, _ := json.Marshal(map[string]any{
					"profile":    "explorer",
					"title":      "Child B",
					"prompt":     "fast sibling",
					"background": true,
				})
				return sliceStream(ctx, toolCallStep(
					llm.ToolCall{CallID: "p_spawn_a", Name: "subagent_spawn", Input: inA},
					llm.ToolCall{CallID: "p_spawn_b", Name: "subagent_spawn", Input: inB},
				)...), nil
			}
			if _, ok := results["p_wait_b"]; !ok {
				idB, _, err := findSubagentIDFromResult(results["p_spawn_b"])
				if err != nil {
					return nil, err
				}
				waitIn, _ := json.Marshal(map[string]any{"subagent_ids": []string{idB}, "mode": "all"})
				return sliceStream(ctx, toolCallStep(
					llm.ToolCall{CallID: "p_wait_b", Name: "subagent_wait", Input: waitIn},
				)...), nil
			}
			return sliceStream(ctx, textStep("cancel workflow done")...), nil

		default:
			return sliceStream(ctx, textStep("ok")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, cwd, nil)

	promptText(h, 3, rootID, "start subagent workflow")
	frames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		t.Fatalf("unexpected permission request: %v", permission)
		return ""
	}, nil)

	// Find child subagent_update announcement on root.
	var childID string
	announceIdx := -1
	for i, f := range frames {
		if f.sessionID != rootID || f.update == nil || f.update["sessionUpdate"] != "subagent_update" {
			continue
		}
		childID, _ = f.update["sessionId"].(string)
		announceIdx = i
		if f.update["title"] != "Research Worker" || f.update["description"] != "Inspect files" {
			t.Fatalf("initial subagent_update metadata = %v", f.update)
		}
		caps, _ := f.update["capabilities"].(map[string]any)
		if _, ok := caps["cancel"].(map[string]any); !ok {
			t.Fatalf("subagent_update missing capabilities.cancel: %v", f.update)
		}
		if f.update["cwd"] == "" {
			t.Fatalf("subagent_update missing cwd: %v", f.update)
		}
		break
	}
	if childID == "" || announceIdx < 0 {
		t.Fatalf("no subagent_update found on root %s: %+v", rootID, frames)
	}

	// Verify strict causal ordering: subagent_update arrives before any child update or parent session content item.
	var (
		sawSessionMsg       bool
		sawRunningChild     bool
		sawRunningParent    bool
		sawThoughtChunk     bool
		sawTextChunk        bool
		sawChildToolCall    bool
		sawChildUsage       bool
		idleChildCount      int
		idleParentMirrorCnt int
		spawnHasSessionLink bool
		sendHasSessionLink  bool
		waitHasSessionLink  bool
	)
	for i, f := range frames {
		if f.sessionID == childID {
			if i <= announceIdx {
				t.Fatalf("child update %v arrived at index %d before subagent_update at %d", f.update, i, announceIdx)
			}
			switch f.update["sessionUpdate"] {
			case "session_message":
				sawSessionMsg = true
				if f.update["senderSessionId"] != rootID || f.update["recipientSessionId"] != childID {
					t.Fatalf("session_message routing = %v", f.update)
				}
			case "state_update":
				switch f.update["state"] {
				case "running":
					sawRunningChild = true
				case "idle":
					idleChildCount++
					if f.update["stopReason"] != "end_turn" {
						t.Fatalf("child idle stopReason = %v", f.update)
					}
				}
			case "agent_thought_chunk":
				sawThoughtChunk = true
			case "agent_message_chunk":
				sawTextChunk = true
			case "tool_call_update":
				if f.update["status"] == "pending" {
					sawChildToolCall = true
				}
			case "usage_update":
				sawChildUsage = true
			}
		}
		if f.sessionID == rootID && f.update != nil {
			if f.update["sessionUpdate"] == "subagent_update" && f.update["sessionId"] == childID {
				if st, ok := f.update["state"].(map[string]any); ok {
					switch st["state"] {
					case "running":
						sawRunningParent = true
					case "idle":
						idleParentMirrorCnt++
					}
				}
			}
			if f.update["sessionUpdate"] == "tool_call_update" {
				if hasSessionContentItem(f.update, childID) {
					if i <= announceIdx {
						t.Fatalf("parent tool_call_update referenced child %s before subagent_update", childID)
					}
					switch f.update["toolCallId"] {
					case "p_spawn":
						spawnHasSessionLink = true
					case "p_send":
						sendHasSessionLink = true
					case "p_wait":
						waitHasSessionLink = true
					}
				}
			}
		}
	}
	if !sawSessionMsg || !sawRunningChild || !sawRunningParent || !sawThoughtChunk || !sawTextChunk || !sawChildToolCall || !sawChildUsage {
		t.Fatalf("missing child streaming updates: msg=%t runChild=%t runParent=%t thought=%t text=%t tool=%t usage=%t",
			sawSessionMsg, sawRunningChild, sawRunningParent, sawThoughtChunk, sawTextChunk, sawChildToolCall, sawChildUsage)
	}
	// Two turns (spawn + send) -> exactly 2 idle updates on child and 2 mirrored on parent (no duplicates!).
	if idleChildCount != 2 || idleParentMirrorCnt != 2 {
		t.Fatalf("idle counts = (child %d, parent %d), want (2, 2)", idleChildCount, idleParentMirrorCnt)
	}
	if !spawnHasSessionLink || !sendHasSessionLink || !waitHasSessionLink {
		t.Fatalf("missing session content items: spawn=%t send=%t wait=%t",
			spawnHasSessionLink, sendHasSessionLink, waitHasSessionLink)
	}

	// session/list must omit child threads.
	listResp, _ := h.call(4, "session/list", map[string]any{"cwd": cwd})
	listRes := resultOf(t, listResp)
	sessionsList, _ := listRes["sessions"].([]any)
	if len(sessionsList) != 1 {
		t.Fatalf("session/list len = %d, want 1 (only root): %v", len(sessionsList), sessionsList)
	}
	if first, _ := sessionsList[0].(map[string]any); first["sessionId"] != rootID {
		t.Fatalf("session/list[0] = %v, want %q", first, rootID)
	}

	// Restricted client methods targeting live childID must fail with -32602.
	assertRestrictedChildMethods := func(baseID int, targetID string) {
		t.Helper()
		checks := []struct {
			method string
			params map[string]any
		}{
			{"session/prompt", map[string]any{"sessionId": targetID, "prompt": []any{map[string]any{"type": "text", "text": "hi"}}}},
			{"session/resume", map[string]any{"sessionId": targetID, "cwd": cwd}},
			{"session/fork", map[string]any{"sessionId": targetID}},
			{"session/close", map[string]any{"sessionId": targetID}},
			{"session/delete", map[string]any{"sessionId": targetID}},
			{"session/set_config_option", map[string]any{"sessionId": targetID, "configId": "collaboration_mode", "type": "id", "value": "plan"}},
		}
		for idx, c := range checks {
			resp, _ := h.call(baseID+idx, c.method, c.params)
			errObj, _ := resp["error"].(map[string]any)
			if errObj == nil {
				t.Fatalf("%s on child %q succeeded unexpectedly: %v", c.method, targetID, resp)
			}
			if int(errObj["code"].(float64)) != codeInvalidParams {
				t.Fatalf("%s on child %q error code = %v, want %d", c.method, targetID, errObj["code"], codeInvalidParams)
			}
		}
	}
	assertRestrictedChildMethods(10, childID)

	// Test session/cancel targeting ONLY child A while sibling child B and parent continue.
	promptText(h, 20, rootID, "cancel test")
	select {
	case <-childBlockedEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child A to enter blocked handler")
	}

	var childAID, childBID string
	var cancelFrames []recordedFrame
	var rootIdle, childAIdle bool
	var cancelSent bool

	for !rootIdle || !childAIdle {
		msg := h.next()
		method, _ := msg["method"].(string)
		if method != "session/update" {
			cancelFrames = append(cancelFrames, recordedFrame{method: method, raw: msg})
			continue
		}
		params, _ := msg["params"].(map[string]any)
		sid, _ := params["sessionId"].(string)
		upd, _ := params["update"].(map[string]any)
		cancelFrames = append(cancelFrames, recordedFrame{sessionID: sid, method: method, raw: msg, update: upd})

		if sid == rootID && upd["sessionUpdate"] == "subagent_update" {
			csid, _ := upd["sessionId"].(string)
			switch upd["title"] {
			case "Child A":
				childAID = csid
			case "Child B":
				childBID = csid
			}
		}
		if !cancelSent && childAID != "" {
			cancelSent = true
			h.write(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/cancel",
				"params":  map[string]any{"sessionId": childAID},
			})
		}
		if upd["sessionUpdate"] == "state_update" && upd["state"] == "idle" {
			switch sid {
			case rootID:
				rootIdle = true
			case childAID:
				childAIdle = true
			}
		}
	}

	if childAID == "" || childBID == "" {
		t.Fatalf("missing childAID=%q or childBID=%q", childAID, childBID)
	}
	var childACanceled, childBCompleted bool
	for _, f := range cancelFrames {
		if f.sessionID == childAID && f.update != nil && f.update["sessionUpdate"] == "state_update" && f.update["state"] == "idle" {
			if f.update["stopReason"] == acpCancelledStatus {
				childACanceled = true
			}
		}
		if f.sessionID == childBID && f.update != nil && f.update["sessionUpdate"] == "state_update" && f.update["state"] == "idle" {
			if f.update["stopReason"] == "end_turn" {
				childBCompleted = true
			}
		}
	}
	if !childACanceled {
		t.Fatal("child A was not canceled by session/cancel")
	}
	if !childBCompleted {
		t.Fatal("sibling child B did not complete with end_turn after child A was canceled")
	}

	// Close parent session -> persisted child threads must STILL reject restricted client methods.
	closeResp, _ := h.call(30, "session/close", map[string]any{"sessionId": rootID})
	resultOf(t, closeResp)
	assertRestrictedChildMethods(40, childID)

	// Resume parent with replayFrom: "start" -> verify subagent_update (no live cancel/state),
	// child session_message replay, and replay_complete on parent and children.
	resumeResp, resumeNotifs := h.call(50, "session/resume", map[string]any{
		"sessionId":  rootID,
		"cwd":        cwd,
		"replayFrom": map[string]any{"type": "start"},
	})
	resultOf(t, resumeResp)

	var (
		replayedSubagentIdx   = -1
		replayedChildMsg      bool
		replayedChildComplete bool
		replayedRootComplete  bool
		replayedSpawnLink     bool
	)
	for idx, notif := range resumeNotifs {
		if notif["method"] != "session/update" {
			continue
		}
		params, _ := notif["params"].(map[string]any)
		sid, _ := params["sessionId"].(string)
		upd, _ := params["update"].(map[string]any)
		if sid == rootID {
			if upd["sessionUpdate"] == "subagent_update" && upd["sessionId"] == childID {
				replayedSubagentIdx = idx
				if _, hasCaps := upd["capabilities"]; hasCaps {
					t.Fatalf("replayed subagent_update must omit live capabilities: %v", upd)
				}
				if _, hasState := upd["state"]; hasState {
					t.Fatalf("replayed subagent_update must omit live state: %v", upd)
				}
			}
			if upd["sessionUpdate"] == "tool_call_update" && upd["toolCallId"] == "p_spawn" {
				if hasSessionContentItem(upd, childID) {
					replayedSpawnLink = true
				}
			}
			if upd["sessionUpdate"] == "replay_complete" {
				replayedRootComplete = true
			}
		}
		if sid == childID {
			if replayedSubagentIdx < 0 || idx <= replayedSubagentIdx {
				t.Fatalf("replayed child %s update arrived before subagent_update", childID)
			}
			if upd["sessionUpdate"] == "session_message" {
				if upd["senderSessionId"] == rootID && upd["recipientSessionId"] == childID {
					replayedChildMsg = true
				}
			}
			if upd["sessionUpdate"] == "replay_complete" {
				replayedChildComplete = true
			}
		}
	}
	if replayedSubagentIdx < 0 || !replayedChildMsg || !replayedChildComplete || !replayedRootComplete || !replayedSpawnLink {
		t.Fatalf("replay coverage: subagent=%d childMsg=%t childComplete=%t rootComplete=%t spawnLink=%t",
			replayedSubagentIdx, replayedChildMsg, replayedChildComplete, replayedRootComplete, replayedSpawnLink)
	}
}

func TestSubagentsACPAskModeNestedGrandchildPermissionsAndWorktree(t *testing.T) {
	repoDir := initACPTestGitRepo(t)
	targetFile := filepath.Join(repoDir, "app.txt")
	if err := os.WriteFile(targetFile, []byte("alpha\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cmd := exec.Command("git", "-C", repoDir, "add", "app.txt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	cmd = exec.Command("git", "-C", repoDir, "commit", "-m", "add app.txt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}

	var childWorktreeDir string

	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)

		switch prompt {
		case "nested ask flow":
			if _, ok := results["root_spawn"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"profile":   "worker",
					"title":     "Child Worker",
					"workspace": "worktree",
					"prompt":    "child nested flow",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "root_spawn",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			if _, ok := results["root_edit"]; !ok {
				// Root must still prompt for edit_file even if child selected allow_always!
				in, _ := json.Marshal(map[string]string{
					"path":       "app.txt",
					"old_string": "alpha",
					"new_string": "root-edited",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "root_edit",
					Name:   "edit_file",
					Input:  in,
				})...), nil
			}
			if _, ok := results["root_cleanup"]; !ok {
				subID, _, err := findSubagentIDFromResult(results["root_spawn"])
				if err != nil {
					return nil, err
				}
				in, _ := json.Marshal(map[string]string{"subagent_id": subID})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "root_cleanup",
					Name:   "subagent_cleanup",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("nested ask complete")...), nil

		case "child nested flow":
			if _, ok := results["child_spawn_gc"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"profile": "worker",
					"title":   "Grandchild Worker",
					"prompt":  "grandchild write flow",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "child_spawn_gc",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			if _, ok := results["child_edit"]; !ok {
				in, _ := json.Marshal(map[string]string{
					"path":       "app.txt",
					"old_string": "alpha",
					"new_string": "child-edited",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "child_edit",
					Name:   "edit_file",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("child done")...), nil

		case "grandchild write flow":
			if _, ok := results["gc_write_deny"]; !ok {
				in, _ := json.Marshal(map[string]string{
					"path":    "denied.txt",
					"content": "should not exist",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "gc_write_deny",
					Name:   "write_file",
					Input:  in,
				})...), nil
			}
			if _, ok := results["gc_write_allow"]; !ok {
				in, _ := json.Marshal(map[string]string{
					"path":    "allowed.txt",
					"content": "written in worktree",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "gc_write_allow",
					Name:   "write_file",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("grandchild done")...), nil

		case "plan check":
			if _, ok := results["plan_spawn_wt"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"profile":   "worker",
					"title":     "Plan Worktree Child",
					"workspace": "worktree",
					"prompt":    "should never run",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "plan_spawn_wt",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			if _, ok := results["plan_spawn"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"profile": "worker",
					"title":   "Plan Child",
					"prompt":  "try mutate in plan",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "plan_spawn",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("plan verified")...), nil

		case "try mutate in plan":
			if _, ok := results["plan_write"]; !ok {
				in, _ := json.Marshal(map[string]string{
					"path":    "plan-blocked.txt",
					"content": "nope",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "plan_write",
					Name:   "write_file",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("child plan finished")...), nil

		default:
			return sliceStream(ctx, textStep("ok")...), nil
		}
	}))

	initializeHarness(t, h)
	rootID := createSession(t, h, 2, repoDir, nil)

	promptText(h, 3, rootID, "nested ask flow")

	var childID, grandchildID string
	var childAnnounceIdx, gcAnnounceIdx, gcPermIdx int
	childAnnounceIdx, gcAnnounceIdx, gcPermIdx = -1, -1, -1
	var gcAnnouncedOnRoot bool
	var permissionSessions []string
	var rootSpawnAsked, rootEditAsked, cleanupAsked bool

	frames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		params := permissionParams(t, permission)
		sid, _ := params["sessionId"].(string)
		tc := permissionToolCall(t, permission)
		callID, _ := tc["toolCallId"].(string)
		permissionSessions = append(permissionSessions, fmt.Sprintf("%s:%s", sid, callID))

		switch callID {
		case "root_spawn":
			rootSpawnAsked = true
			return permissionAllowOnce
		case "gc_write_deny":
			return permissionRejectOnce
		case "gc_write_allow":
			return permissionAllowOnce
		case "child_edit":
			return permissionAllowAlways
		case "root_edit":
			rootEditAsked = true
			return permissionAllowOnce
		case "root_cleanup":
			cleanupAsked = true
			return permissionAllowOnce
		default:
			return permissionAllowOnce
		}
	}, func(f recordedFrame) {
		if f.method == "session/update" && f.update != nil && f.update["sessionUpdate"] == "subagent_update" {
			sid, _ := f.update["sessionId"].(string)
			title, _ := f.update["title"].(string)
			if f.sessionID == rootID && title == "Child Worker" && childID == "" {
				childID = sid
				childWorktreeDir, _ = f.update["cwd"].(string)
				dirs, ok := f.update["additionalDirectories"].([]any)
				if !ok || len(dirs) != 0 {
					t.Fatalf("isolated worktree subagent_update additionalDirectories = %#v, want empty []", f.update["additionalDirectories"])
				}
			}
			if title == "Grandchild Worker" {
				if f.sessionID == rootID {
					gcAnnouncedOnRoot = true
				}
				if childID != "" && f.sessionID == childID && grandchildID == "" {
					grandchildID = sid
				}
			}
		}
	})

	for i, f := range frames {
		if f.method == "session/update" && f.update != nil && f.update["sessionUpdate"] == "subagent_update" {
			if f.sessionID == rootID && f.update["sessionId"] == childID && childAnnounceIdx < 0 {
				childAnnounceIdx = i
			}
			if f.sessionID == childID && f.update["sessionId"] == grandchildID && gcAnnounceIdx < 0 {
				gcAnnounceIdx = i
			}
		}
		if f.method == "session/request_permission" && f.sessionID == grandchildID && gcPermIdx < 0 {
			gcPermIdx = i
		}
	}

	if gcAnnouncedOnRoot {
		t.Fatal("grandchild subagent_update was emitted on root session instead of immediate parent child session")
	}
	if childID == "" || grandchildID == "" || childAnnounceIdx < 0 || gcAnnounceIdx < 0 {
		t.Fatalf("missing lineage announcements: child=%q(%d) gc=%q(%d)", childID, childAnnounceIdx, grandchildID, gcAnnounceIdx)
	}
	if gcAnnounceIdx <= childAnnounceIdx {
		t.Fatalf("grandchild subagent_update (%d) must follow child subagent_update (%d)", gcAnnounceIdx, childAnnounceIdx)
	}
	if gcPermIdx < 0 || gcPermIdx <= gcAnnounceIdx {
		t.Fatalf("grandchild permission request (%d) must follow grandchild subagent_update (%d)", gcPermIdx, gcAnnounceIdx)
	}

	// Verify permission session routing and scoping.
	wantPerms := []string{
		rootID + ":root_spawn",
		grandchildID + ":gc_write_deny",
		grandchildID + ":gc_write_allow",
		childID + ":child_edit",
		rootID + ":root_edit",
		rootID + ":root_cleanup",
	}
	for _, want := range wantPerms {
		found := false
		for _, got := range permissionSessions {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing permission %q in %v", want, permissionSessions)
		}
	}
	for _, got := range permissionSessions {
		if got == childID+":child_spawn_gc" {
			t.Fatalf("inherit subagent_spawn unexpectedly requested permission: %v", permissionSessions)
		}
	}
	if !rootSpawnAsked {
		t.Fatal("subagent_spawn with workspace=worktree did not request permission in ask mode")
	}
	if !rootEditAsked {
		t.Fatal("child allow_always on edit_file leaked to root parent")
	}
	if !cleanupAsked {
		t.Fatal("subagent_cleanup did not request permission in ask mode")
	}

	// Verify denied.txt was never written anywhere, and allowed.txt never leaked into repoDir.
	if _, err := os.Stat(filepath.Join(repoDir, "denied.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("denied.txt leaked into repoDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "allowed.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("allowed.txt leaked from worktree into repoDir: %v", err)
	}
	// Worktree was cleaned up by root_cleanup.
	if childWorktreeDir != "" {
		if _, err := os.Stat(childWorktreeDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worktree %q still exists after subagent_cleanup: %v", childWorktreeDir, err)
		}
	}

	// Verify plan mode blocks worktree spawn and child mutating tool without issuing session/request_permission.
	setCollaborationMode(t, h, 10, rootID, "plan")
	promptText(h, 11, rootID, "plan check")
	planFrames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		t.Fatalf("plan mode requested permission instead of failing closed: %v", permission)
		return ""
	}, nil)
	var sawPlanWorktreeFailed, sawPlanWriteFailed bool
	for _, f := range planFrames {
		if f.update != nil && f.update["sessionUpdate"] == "tool_call_update" {
			switch f.update["toolCallId"] {
			case "plan_spawn_wt":
				if f.update["status"] == "failed" {
					sawPlanWorktreeFailed = true
				}
			case "plan_write":
				if f.update["status"] == "failed" {
					sawPlanWriteFailed = true
				}
			}
		}
	}
	if !sawPlanWorktreeFailed {
		t.Fatal("expected subagent_spawn with workspace=worktree under plan mode to fail closed")
	}
	if !sawPlanWriteFailed {
		t.Fatal("expected plan_write in child under plan mode to fail closed")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "plan-blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plan-blocked.txt was created despite plan mode: %v", err)
	}
}

func initACPTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("WriteFile README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	_ = time.Second
	return dir
}

func TestSubagentsBridgeClearsCallRefsAcrossRuns(t *testing.T) {
	cwd := t.TempDir()
	rootID := "root_1"
	srv := &Server{
		out:           io.Discard,
		childSessions: make(map[string]*acpSubagent),
	}
	bridge := newSubagentBridge(srv, &session{
		id:    rootID,
		cwd:   cwd,
		roots: []string{cwd},
	})

	bridge.observe(subagent.Event{
		Kind:            subagent.EventCreated,
		SubagentID:      "sub_1",
		SessionID:       "child_sess_1",
		ParentSessionID: rootID,
		ParentCallID:    "reused_call_id",
		Profile:         "worker",
		Snapshot:        &subagent.Snapshot{WorkspacePath: cwd},
	})

	// First consumption returns the linked child session and deletes the ref.
	first := bridge.takeSessionLinksForTool(rootID, "reused_call_id", "subagent_spawn", "")
	if len(first) != 1 || first[0] != "child_sess_1" {
		t.Fatalf("first takeSessionLinksForTool = %v, want [child_sess_1]", first)
	}
	// Reusing the same call ID on a later turn without new output must not inherit the old link.
	second := bridge.takeSessionLinksForTool(rootID, "reused_call_id", "subagent_spawn", "")
	if len(second) != 0 {
		t.Fatalf("second takeSessionLinksForTool = %v, want empty", second)
	}

	// Clearing at run end removes unconsumed callRefs for that session.
	bridge.recordCallRef(rootID, "aborted_call_id", "child_sess_1")
	bridge.clearSessionCallRefs(rootID)
	afterClear := bridge.takeSessionLinksForTool(rootID, "aborted_call_id", "subagent_spawn", "")
	if len(afterClear) != 0 {
		t.Fatalf("takeSessionLinksForTool after clear = %v, want empty", afterClear)
	}
}

func TestSubagentsConcurrentChildRejectAlwaysBlocksInFlightAllowOnce(t *testing.T) {
	cwd := t.TempDir()
	h := newHarness(t, customStreamModel(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
		return sliceStream(ctx, textStep("ok")...), nil
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, cwd, nil)

	rootSess, rpcErr := h.server.session(rootID)
	if rpcErr != nil {
		t.Fatalf("session: %v", rpcErr)
	}
	rootSess.subagentBridge.observe(subagent.Event{
		Kind:            subagent.EventCreated,
		SubagentID:      "sub_conc",
		SessionID:       "child_conc",
		ParentSessionID: rootID,
		Profile:         "worker",
		Snapshot:        &subagent.Snapshot{WorkspacePath: cwd},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Concurrent child approveChildTool calls on the same child session:
	//    RejectAlways on call 2 blocks in-flight AllowOnce on call 1.
	child1Ch := make(chan app.ToolApprovalDecision, 1)
	child2Ch := make(chan app.ToolApprovalDecision, 1)
	go func() {
		dec, err := h.server.approveChildTool(ctx, rootSess, app.ChildToolApprovalRequest{
			SessionID:       "child_conc",
			ParentSessionID: rootID,
			SubagentID:      "sub_conc",
			Cwd:             cwd,
			ToolCallID:      "cc1",
			Name:            "write_file",
			Arguments:       `{"path":"a.txt"}`,
		})
		if err != nil {
			t.Errorf("approveChildTool 1: %v", err)
		}
		child1Ch <- dec
	}()
	go func() {
		dec, err := h.server.approveChildTool(ctx, rootSess, app.ChildToolApprovalRequest{
			SessionID:       "child_conc",
			ParentSessionID: rootID,
			SubagentID:      "sub_conc",
			Cwd:             cwd,
			ToolCallID:      "cc2",
			Name:            "write_file",
			Arguments:       `{"path":"b.txt"}`,
		})
		if err != nil {
			t.Errorf("approveChildTool 2: %v", err)
		}
		child2Ch <- dec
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

	childPerms := make(map[string]map[string]any, 2)
	for len(childPerms) < 2 {
		msg := nextPerm()
		tc := permissionToolCall(t, msg)
		callID, _ := tc["toolCallId"].(string)
		childPerms[callID] = msg
	}
	p1 := childPerms["cc1"]
	p2 := childPerms["cc2"]
	if p1 == nil || p2 == nil {
		t.Fatalf("missing child permission requests: %v", childPerms)
	}
	h.respondPermission(p2, permissionRejectAlways)
	if dec2 := <-child2Ch; dec2.Allow || dec2.Note != "rejected for this session" {
		t.Fatalf("child RejectAlways unexpected decision: %+v", dec2)
	}
	h.respondPermission(p1, permissionAllowOnce)
	if dec1 := <-child1Ch; dec1.Allow || dec1.Note != "rejected for this session" {
		t.Fatalf("in-flight child AllowOnce unexpected decision despite concurrent child RejectAlways: %+v", dec1)
	}

	// 2. Concurrent root RejectAlways blocks in-flight child AllowAlways via ancestor check.
	childAncCh := make(chan app.ToolApprovalDecision, 1)
	rootAncCh := make(chan app.ToolApprovalDecision, 1)
	go func() {
		dec, err := h.server.approveChildTool(ctx, rootSess, app.ChildToolApprovalRequest{
			SessionID:       "child_conc",
			ParentSessionID: rootID,
			SubagentID:      "sub_conc",
			Cwd:             cwd,
			ToolCallID:      "cc_anc",
			Name:            "execute_command",
			Arguments:       `{"command":"echo child"}`,
		})
		if err != nil {
			t.Errorf("approveChildTool ancestor: %v", err)
		}
		childAncCh <- dec
	}()
	go func() {
		dec, err := h.server.approveTool(ctx, rootSess, newRunPermissions(false), app.ToolApprovalRequest{
			ToolCallID: "root_anc",
			Name:       "execute_command",
			Arguments:  `{"command":"echo root"}`,
		})
		if err != nil {
			t.Errorf("approveTool root: %v", err)
		}
		rootAncCh <- dec
	}()

	f1 := nextPerm()
	f2 := nextPerm()
	f1Params, _ := f1["params"].(map[string]any)
	childPerm, rootPerm := f1, f2
	if f1Params["sessionId"] == rootID {
		rootPerm, childPerm = f1, f2
	}
	h.respondPermission(rootPerm, permissionRejectAlways)
	if decRoot := <-rootAncCh; decRoot.Allow {
		t.Fatalf("root RejectAlways unexpectedly allowed: %+v", decRoot)
	}
	h.respondPermission(childPerm, permissionAllowAlways)
	if decChild := <-childAncCh; decChild.Allow {
		t.Fatalf("in-flight child AllowAlways allowed despite concurrent root RejectAlways: %+v", decChild)
	}
}

func TestSubagentsACPCancelIdleAndReuseAfterCancel(t *testing.T) {
	cwd := t.TempDir()
	childBlocked := make(chan struct{})
	var blockOnce sync.Once

	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)
		switch prompt {
		case "spawn initial":
			if _, ok := results["p_spawn"]; !ok {
				in, _ := json.Marshal(map[string]any{"profile": "worker", "prompt": "turn 1"})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_spawn",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("spawned")...), nil
		case "turn 1":
			return sliceStream(ctx, textStep("turn 1 ok")...), nil
		case "send after idle cancel":
			if _, ok := results["p_send_1"]; !ok {
				var subID string
				for _, m := range req.Messages {
					for _, r := range m.ToolResults() {
						if r.CallID == "p_spawn" {
							var err error
							subID, _, err = findSubagentIDFromResult(r)
							if err != nil {
								return nil, err
							}
						}
					}
				}
				in, _ := json.Marshal(map[string]any{"subagent_id": subID, "prompt": "turn 2"})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_send_1",
					Name:   "subagent_send",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("turn 2 dispatched")...), nil
		case "turn 2":
			return sliceStream(ctx, textStep("turn 2 ok")...), nil
		case "cancel running child":
			if _, ok := results["p_send_block"]; !ok {
				var subID string
				for _, m := range req.Messages {
					for _, r := range m.ToolResults() {
						if r.CallID == "p_spawn" {
							var err error
							subID, _, err = findSubagentIDFromResult(r)
							if err != nil {
								return nil, err
							}
						}
					}
				}
				in, _ := json.Marshal(map[string]any{"subagent_id": subID, "prompt": "block turn 3"})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_send_block",
					Name:   "subagent_send",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("after cancel")...), nil
		case "block turn 3":
			blockOnce.Do(func() { close(childBlocked) })
			<-ctx.Done()
			return nil, ctx.Err()
		case "reuse after cancel":
			if _, ok := results["p_send_final"]; !ok {
				var subID string
				for _, m := range req.Messages {
					for _, r := range m.ToolResults() {
						if r.CallID == "p_spawn" {
							var err error
							subID, _, err = findSubagentIDFromResult(r)
							if err != nil {
								return nil, err
							}
						}
					}
				}
				in, _ := json.Marshal(map[string]any{"subagent_id": subID, "prompt": "turn 4"})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_send_final",
					Name:   "subagent_send",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("reused ok")...), nil
		case "turn 4":
			return sliceStream(ctx, textStep("turn 4 ok")...), nil
		default:
			return sliceStream(ctx, textStep("ok")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, cwd, nil)

	// 1. Spawn child and wait for turn 1 to finish idle.
	promptText(h, 3, rootID, "spawn initial")
	frames1 := collectUntilRootIdle(h, rootID, nil, nil)
	var childID string
	for _, f := range frames1 {
		if f.sessionID == rootID && f.update != nil && f.update["sessionUpdate"] == "subagent_update" {
			childID, _ = f.update["sessionId"].(string)
			break
		}
	}
	if childID == "" {
		t.Fatal("missing child session ID")
	}

	// 2. Cancel the IDLE child, then send turn 2 -> must report end_turn, not canceled.
	cancelResp, _ := h.call(4, "session/cancel", map[string]any{"sessionId": childID})
	resultOf(t, cancelResp)

	promptText(h, 5, rootID, "send after idle cancel")
	frames2 := collectUntilRootIdle(h, rootID, nil, nil)
	var turn2Stop any
	for _, f := range frames2 {
		if f.sessionID == childID && f.update != nil && f.update["sessionUpdate"] == "state_update" && f.update["state"] == "idle" {
			turn2Stop = f.update["stopReason"]
		}
	}
	if turn2Stop != "end_turn" {
		t.Fatalf("turn 2 after idle cancel stopReason = %v, want end_turn", turn2Stop)
	}

	// 3. Cancel the RUNNING child on turn 3 -> reports canceled.
	promptText(h, 6, rootID, "cancel running child")
	blockTimer := time.NewTimer(5 * time.Second)
	select {
	case <-childBlocked:
		blockTimer.Stop()
	case <-blockTimer.C:
		t.Fatal("timed out waiting for child to block on turn 3")
	}
	cancelResp3, _ := h.call(7, "session/cancel", map[string]any{"sessionId": childID})
	resultOf(t, cancelResp3)
	frames3 := collectUntilRootIdle(h, rootID, nil, nil)
	var turn3Stop any
	for _, f := range frames3 {
		if f.sessionID == childID && f.update != nil && f.update["sessionUpdate"] == "state_update" && f.update["state"] == "idle" {
			turn3Stop = f.update["stopReason"]
		}
	}
	if turn3Stop != acpCancelledStatus {
		t.Fatalf("turn 3 canceled stopReason = %v, want %q", turn3Stop, acpCancelledStatus)
	}

	// 4. Reuse the child on turn 4 -> must report end_turn, not canceled.
	promptText(h, 8, rootID, "reuse after cancel")
	frames4 := collectUntilRootIdle(h, rootID, nil, nil)
	var turn4Stop any
	for _, f := range frames4 {
		if f.sessionID == childID && f.update != nil && f.update["sessionUpdate"] == "state_update" && f.update["state"] == "idle" {
			turn4Stop = f.update["stopReason"]
		}
	}
	if turn4Stop != "end_turn" {
		t.Fatalf("turn 4 after prior cancel stopReason = %v, want end_turn", turn4Stop)
	}
}

func TestSubagentsACPCancelToolRequiresPermissionAndRejectChildFailsClosed(t *testing.T) {
	if !toolNeedsPermission("subagent_cancel") {
		t.Fatal("toolNeedsPermission(\"subagent_cancel\") = false, want true")
	}

	cwd := t.TempDir()
	childEntered := make(chan struct{})
	childRelease := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(childRelease) })
	})

	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)
		switch prompt {
		case "cancel tool flow":
			if _, ok := results["p_spawn_bg"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"profile":    "worker",
					"prompt":     "hold child",
					"background": true,
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_spawn_bg",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			if _, ok := results["p_cancel"]; !ok {
				subID, _, err := findSubagentIDFromResult(results["p_spawn_bg"])
				if err != nil {
					return nil, err
				}
				in, _ := json.Marshal(map[string]any{"subagent_id": subID})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_cancel",
					Name:   "subagent_cancel",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("cancel checked")...), nil
		case "hold child":
			close(childEntered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-childRelease:
				return sliceStream(ctx, textStep("done")...), nil
			}
		default:
			return sliceStream(ctx, textStep("ok")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, cwd, nil)

	promptText(h, 3, rootID, "cancel tool flow")
	var cancelAsked bool
	frames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		tc := permissionToolCall(t, permission)
		if tc["toolCallId"] == "p_cancel" {
			cancelAsked = true
			return permissionAllowOnce
		}
		t.Fatalf("unexpected permission request: %v", permission)
		return permissionRejectOnce
	}, nil)
	if !cancelAsked {
		t.Fatal("subagent_cancel did not request permission in ask mode")
	}
	var cancelCompleted bool
	for _, f := range frames {
		if f.sessionID == rootID && f.update != nil && f.update["sessionUpdate"] == "tool_call_update" && f.update["toolCallId"] == "p_cancel" {
			if f.update["status"] == "completed" {
				cancelCompleted = true
			}
		}
	}
	if !cancelCompleted {
		t.Fatal("expected approved subagent_cancel to complete")
	}

	// Verify rejectIfChildSession fails closed when GetThread returns a non-ErrThreadNotFound error.
	if err := h.service.Close(context.Background()); err != nil {
		t.Fatalf("service.Close: %v", err)
	}
	if rpcErr := h.server.rejectIfChildSession(context.Background(), "unknown_session_id"); rpcErr == nil {
		t.Fatal("expected rejectIfChildSession to fail closed when GetThread returns non-ErrThreadNotFound error")
	}
}

func TestSubagentsACPPlanModeBlocksCancelWithoutPermission(t *testing.T) {
	cwd := t.TempDir()
	childEntered := make(chan struct{})
	childRelease := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(childRelease) })
	})

	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)
		switch prompt {
		case "spawn child":
			if _, ok := results["p_spawn_bg"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"profile":    "worker",
					"prompt":     "hold child",
					"background": true,
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_spawn_bg",
					Name:   "subagent_spawn",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("spawned")...), nil
		case "cancel in plan":
			if _, ok := results["p_plan_cancel"]; !ok {
				var subID string
				for _, m := range req.Messages {
					for _, r := range m.ToolResults() {
						if r.CallID == "p_spawn_bg" {
							var err error
							subID, _, err = findSubagentIDFromResult(r)
							if err != nil {
								return nil, err
							}
						}
					}
				}
				in, _ := json.Marshal(map[string]any{"subagent_id": subID})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "p_plan_cancel",
					Name:   "subagent_cancel",
					Input:  in,
				})...), nil
			}
			return sliceStream(ctx, textStep("plan blocked cancel")...), nil
		case "hold child":
			close(childEntered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-childRelease:
				return sliceStream(ctx, textStep("done")...), nil
			}
		default:
			return sliceStream(ctx, textStep("ok")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, cwd, nil)

	promptText(h, 3, rootID, "spawn child")
	collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		t.Fatalf("unexpected permission request on background spawn: %v", permission)
		return ""
	}, nil)

	select {
	case <-childEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background child to enter")
	}

	setCollaborationMode(t, h, 4, rootID, "plan")
	promptText(h, 5, rootID, "cancel in plan")
	planFrames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		t.Fatalf("plan mode requested permission for subagent_cancel instead of blocking: %v", permission)
		return ""
	}, nil)

	var sawPlanCancelBlocked bool
	for _, f := range planFrames {
		if f.sessionID == rootID && f.update != nil && f.update["sessionUpdate"] == "tool_call_update" && f.update["toolCallId"] == "p_plan_cancel" {
			if f.update["status"] == "failed" {
				sawPlanCancelBlocked = true
			}
		}
	}
	if !sawPlanCancelBlocked {
		t.Fatal("expected subagent_cancel to be blocked in plan mode")
	}
}

func TestSubagentsACPDynamicWorktreeProfileRequiresPermissionAndBlockedInPlan(t *testing.T) {
	repoDir := initACPTestGitRepo(t)

	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)
		switch prompt {
		case "define and spawn dynamic worktree":
			if _, ok := results["d_define"]; !ok {
				in, _ := json.Marshal(map[string]any{
					"name":         "dyn_wt",
					"instructions": "work in isolated worktree",
					"tools":        []string{"read_file"},
					"workspace":    "worktree",
				})
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "d_define",
					Name:   "subagent_define",
					Input:  in,
				})...), nil
			}
			if _, ok := results["d_spawn_default"]; !ok {
				// Spawn WITHOUT passing workspace, using mixed-case JSON keys to test typed decoding.
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "d_spawn_default",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"PROFILE":"dyn_wt","Prompt":"child default worktree"}`),
				})...), nil
			}
			if _, ok := results["d_spawn_inherit"]; !ok {
				// Explicit workspace="inherit" override must NOT require permission.
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "d_spawn_inherit",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"profile":"dyn_wt","workspace":"inherit","prompt":"child inherit override"}`),
				})...), nil
			}
			return sliceStream(ctx, textStep("ask checked")...), nil
		case "plan spawn dynamic worktree":
			if _, ok := results["d_plan_spawn"]; !ok {
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "d_plan_spawn",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"profile":"dyn_wt","prompt":"should be blocked in plan"}`),
				})...), nil
			}
			return sliceStream(ctx, textStep("plan checked")...), nil
		default:
			return sliceStream(ctx, textStep("ok")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, repoDir, nil)

	// 1. In ask mode: spawning dynamic worktree profile without workspace prompts; explicit inherit does not.
	promptText(h, 3, rootID, "define and spawn dynamic worktree")
	var askedDefault bool
	var askedInherit bool
	collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		tc := permissionToolCall(t, permission)
		switch tc["toolCallId"] {
		case "d_spawn_default":
			askedDefault = true
			return permissionAllowOnce
		case "d_spawn_inherit":
			askedInherit = true
			return permissionAllowOnce
		default:
			t.Fatalf("unexpected permission request: %v", permission)
			return permissionRejectOnce
		}
	}, nil)
	if !askedDefault {
		t.Fatal("dynamic worktree profile spawned without workspace arg did not request permission in ask mode")
	}
	if askedInherit {
		t.Fatal("dynamic worktree profile spawned with workspace=inherit unexpectedly requested permission")
	}

	// 2. In plan mode: spawning dynamic worktree profile without workspace fails closed without prompting.
	setCollaborationMode(t, h, 4, rootID, "plan")
	promptText(h, 5, rootID, "plan spawn dynamic worktree")
	planFrames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		t.Fatalf("plan mode requested permission instead of blocking dynamic worktree spawn: %v", permission)
		return ""
	}, nil)
	var sawPlanBlocked bool
	for _, f := range planFrames {
		if f.sessionID == rootID && f.update != nil && f.update["sessionUpdate"] == "tool_call_update" && f.update["toolCallId"] == "d_plan_spawn" {
			if f.update["status"] == "failed" {
				sawPlanBlocked = true
			}
		}
	}
	if !sawPlanBlocked {
		t.Fatal("expected dynamic worktree spawn without workspace arg to be blocked in plan mode")
	}
}

func TestResolveChildStopReasonUsesManagerOutcome(t *testing.T) {
	reason, errMsg := resolveChildStopReason(subagent.Event{
		Kind:         subagent.EventCompleted,
		FinishReason: llm.FinishReasonStop,
		Snapshot:     &subagent.Snapshot{Status: subagent.StatusCompleted},
	})
	if reason != "end_turn" || errMsg != "" {
		t.Fatalf("completed event got (%q, %q), want (end_turn, \"\")", reason, errMsg)
	}

	reason, errMsg = resolveChildStopReason(subagent.Event{
		Kind:     subagent.EventCanceled,
		Snapshot: &subagent.Snapshot{Status: subagent.StatusCanceled},
	})
	if reason != acpCancelledStatus || errMsg != "" {
		t.Fatalf("canceled event got (%q, %q), want (%q, \"\")", reason, errMsg, acpCancelledStatus)
	}
}

func TestSubagentsBridgeCancelBetweenOutcomeAndEventTurnCompletedPreservesEndTurn(t *testing.T) {
	h := newHarness(t, customStreamModel(func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
		return sliceStream(ctx, textStep("ok")...), nil
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, t.TempDir(), nil)

	sess, rpcErr := h.server.session(rootID)
	if rpcErr != nil {
		t.Fatalf("session(%s): %v", rootID, rpcErr)
	}
	if sess.subagentBridge == nil {
		t.Fatal("expected root session to have subagentBridge")
	}

	const (
		childSubID  = "sub_race_cancel"
		childSessID = "th_race_cancel"
	)
	snap := &subagent.Snapshot{
		SubagentID:      childSubID,
		SessionID:       childSessID,
		ParentSessionID: rootID,
		Profile:         "explorer",
		Description:     "race test child",
		Status:          subagent.StatusRunning,
	}
	sess.subagentBridge.observe(subagent.Event{
		Kind:       subagent.EventCreated,
		SubagentID: childSubID,
		SessionID:  childSessID,
		Snapshot:   snap,
	})
	sess.subagentBridge.observe(subagent.Event{
		Kind:       subagent.EventTurnStarted,
		SubagentID: childSubID,
		SessionID:  childSessID,
		Turn:       1,
		Prompt:     "do quick work",
		Snapshot:   snap,
	})

	// Simulate client session/cancel arriving over JSON-RPC after the manager
	// selected a completed outcome but before EventTurnCompleted is delivered.
	resp, _ := h.call(3, "session/cancel", map[string]any{"sessionId": childSessID})
	if resp["error"] != nil {
		t.Fatalf("session/cancel error: %v", resp["error"])
	}

	completedSnap := *snap
	completedSnap.Status = subagent.StatusCompleted
	sess.subagentBridge.observe(subagent.Event{
		Kind:         subagent.EventTurnCompleted,
		SubagentID:   childSubID,
		SessionID:    childSessID,
		Turn:         1,
		FinishReason: llm.FinishReasonStop,
		Snapshot:     &completedSnap,
	})

	var childStopReason, parentStopReason string
	for childStopReason == "" || parentStopReason == "" {
		frame := h.next()
		if frame["method"] != "session/update" {
			continue
		}
		params, _ := frame["params"].(map[string]any)
		sid, _ := params["sessionId"].(string)
		upd, _ := params["update"].(map[string]any)
		switch {
		case sid == childSessID && upd["sessionUpdate"] == "state_update" && upd["state"] == "idle":
			childStopReason, _ = upd["stopReason"].(string)
		case sid == rootID && upd["sessionUpdate"] == "subagent_update" && upd["sessionId"] == childSessID:
			if st, ok := upd["state"].(map[string]any); ok && st["state"] == "idle" {
				parentStopReason, _ = st["stopReason"].(string)
			}
		}
	}
	if childStopReason != "end_turn" {
		t.Fatalf("child state_update stopReason = %q, want %q", childStopReason, "end_turn")
	}
	if parentStopReason != "end_turn" {
		t.Fatalf("parent subagent_update stopReason = %q, want %q", parentStopReason, "end_turn")
	}
}

func TestSubagentPermissionEmitsRequiresActionStateUpdates(t *testing.T) {
	workspace := t.TempDir()
	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)
		switch prompt {
		case "spawn worker":
			if _, ok := results["root_spawn"]; !ok {
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "root_spawn",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"profile":"worker","prompt":"write child.txt","wait":true}`),
				})...), nil
			}
			return sliceStream(ctx, textStep("root done")...), nil
		case "write child.txt":
			if _, ok := results["child_write"]; !ok {
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "child_write",
					Name:   "write_file",
					Input:  json.RawMessage(`{"path":"child.txt","content":"ok"}`),
				})...), nil
			}
			return sliceStream(ctx, textStep("child done")...), nil
		default:
			return sliceStream(ctx, textStep("unexpected")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, workspace, nil)
	promptText(h, 3, rootID, "spawn worker")

	frames := collectUntilRootIdle(h, rootID, func(map[string]any) string {
		return permissionAllowOnce
	}, nil)

	var childID string
	var childStates []string
	var parentMirroredStates []string
	for _, f := range frames {
		if f.update == nil {
			continue
		}
		if f.sessionID == rootID && f.update["sessionUpdate"] == "subagent_update" {
			if sid, ok := f.update["sessionId"].(string); ok && sid != "" {
				childID = sid
			}
			if st, ok := f.update["state"].(map[string]any); ok {
				if state, ok := st["state"].(string); ok {
					parentMirroredStates = append(parentMirroredStates, state)
				}
			}
		}
		if childID != "" && f.sessionID == childID && f.update["sessionUpdate"] == "state_update" {
			if state, ok := f.update["state"].(string); ok {
				childStates = append(childStates, state)
			}
		}
	}
	if childID == "" {
		t.Fatal("expected child subagent sessionId")
	}
	want := []string{"running", "requires_action", "running", "idle"}
	assertStateSequence(t, childStates, want)
	assertStateSequence(t, parentMirroredStates, want)
}

func TestSubagentExecuteCommandStreamsLiveTerminals(t *testing.T) {
	workspace := t.TempDir()
	h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
		prompt := lastUserText(req)
		results := allToolResults(req)
		switch prompt {
		case "run in worker":
			if _, ok := results["root_spawn"]; !ok {
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "root_spawn",
					Name:   "subagent_spawn",
					Input:  json.RawMessage(`{"profile":"worker","prompt":"echo in child","wait":true}`),
				})...), nil
			}
			return sliceStream(ctx, textStep("root done")...), nil
		case "echo in child":
			if _, ok := results["child_exec"]; !ok {
				return sliceStream(ctx, toolCallStep(llm.ToolCall{
					CallID: "child_exec",
					Name:   "execute_command",
					Input:  json.RawMessage(`{"command":"printf 'subagent-term-out\\n'"}`),
				})...), nil
			}
			return sliceStream(ctx, textStep("child done")...), nil
		default:
			return sliceStream(ctx, textStep("unexpected")...), nil
		}
	}))
	initializeHarness(t, h)
	rootID := createSession(t, h, 2, workspace, nil)
	promptText(h, 3, rootID, "run in worker")

	frames := collectUntilRootIdle(h, rootID, func(map[string]any) string {
		return permissionAllowOnce
	}, nil)

	var (
		childID            string
		terminalID         string
		sawToolBeforeStart bool
		sawToolCall        bool
		sawTerminalStart   bool
		sawTerminalExit    bool
		sawTerminalAnchor  bool
		sawExitBeforeIdle  bool
		output             strings.Builder
	)
	for _, f := range frames {
		if f.update == nil {
			continue
		}
		if f.sessionID == rootID && f.update["sessionUpdate"] == "subagent_update" {
			if sid, ok := f.update["sessionId"].(string); ok && sid != "" {
				childID = sid
			}
		}
		if childID == "" || f.sessionID != childID {
			continue
		}
		switch f.update["sessionUpdate"] {
		case "tool_call_update":
			if f.update["toolCallId"] == "child_exec" {
				sawToolCall = true
				if f.update["status"] == "completed" {
					if content, ok := f.update["content"].([]any); ok {
						for _, item := range content {
							if block, ok := item.(map[string]any); ok && block["type"] == "terminal" && block["terminalId"] == terminalID {
								sawTerminalAnchor = true
							}
						}
					}
				}
			}
		case "terminal_update":
			if _, hasCmd := f.update["command"]; hasCmd {
				sawTerminalStart = true
				sawToolBeforeStart = sawToolCall
				terminalID, _ = f.update["terminalId"].(string)
			}
			if exit, ok := f.update["exitStatus"].(map[string]any); ok {
				if code, ok := exit["exitCode"].(float64); !ok || code != 0 {
					t.Fatalf("child terminal exitStatus = %v, want exitCode 0", exit)
				}
				sawTerminalExit = true
			}
		case "terminal_output_chunk":
			if f.update["terminalId"] == terminalID {
				encoded, _ := f.update["data"].(string)
				decoded, err := base64.StdEncoding.DecodeString(encoded)
				if err != nil {
					t.Fatalf("decode terminal_output_chunk: %v", err)
				}
				output.Write(decoded)
			}
		case "state_update":
			if f.update["state"] == "idle" {
				sawExitBeforeIdle = sawTerminalExit
			}
		}
	}
	if !sawTerminalStart || terminalID == "" {
		t.Fatal("expected child terminal_update start")
	}
	if !sawToolBeforeStart {
		t.Fatal("child terminal_update arrived before initial tool_call_update")
	}
	if !strings.Contains(output.String(), "subagent-term-out") {
		t.Fatalf("child terminal output = %q, want subagent-term-out", output.String())
	}
	if !sawTerminalExit {
		t.Fatal("expected child terminal_update exitStatus")
	}
	if !sawExitBeforeIdle {
		t.Fatal("child terminal exitStatus did not arrive before child idle")
	}
	if !sawTerminalAnchor {
		t.Fatal("child completed tool_call_update missing terminal content anchor")
	}
}
