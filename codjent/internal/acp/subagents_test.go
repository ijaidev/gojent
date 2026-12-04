package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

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

func findSubagentIDFromResult(t *testing.T, res llm.ToolResult) (subagentID, sessionID string) {
	t.Helper()
	var snap subagent.Snapshot
	if err := json.Unmarshal([]byte(res.Text()), &snap); err != nil {
		t.Fatalf("unmarshal snapshot %q: %v", res.Text(), err)
	}
	return snap.SubagentID, snap.SessionID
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
				subID, _ := findSubagentIDFromResult(t, results["p_spawn"])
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
				subID, _ := findSubagentIDFromResult(t, results["p_spawn"])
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
				idB, _ := findSubagentIDFromResult(t, results["p_spawn_b"])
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
			case "tool_call":
				sawChildToolCall = true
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
			if upd["sessionUpdate"] == "tool_call" && upd["toolCallId"] == "p_spawn" {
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
				subID, _ := findSubagentIDFromResult(t, results["root_spawn"])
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
	var rootEditAsked, cleanupAsked bool

	frames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		params := permissionParams(t, permission)
		sid, _ := params["sessionId"].(string)
		tc := permissionToolCall(t, permission)
		callID, _ := tc["toolCallId"].(string)
		permissionSessions = append(permissionSessions, fmt.Sprintf("%s:%s", sid, callID))

		switch callID {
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

	// Verify plan mode blocks child mutating tool without issuing session/request_permission.
	setCollaborationMode(t, h, 10, rootID, "plan")
	promptText(h, 11, rootID, "plan check")
	planFrames := collectUntilRootIdle(h, rootID, func(permission map[string]any) string {
		t.Fatalf("plan mode requested permission instead of failing closed: %v", permission)
		return ""
	}, nil)
	var sawPlanWriteFailed bool
	for _, f := range planFrames {
		if f.update != nil && f.update["sessionUpdate"] == "tool_call_update" && f.update["toolCallId"] == "plan_write" {
			if f.update["status"] == "failed" {
				sawPlanWriteFailed = true
			}
		}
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
