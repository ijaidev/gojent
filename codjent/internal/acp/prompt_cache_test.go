package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func TestPromptCache_S10_CrossStepPrefixStabilityWithUnsortedMCP(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "note.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	alpha := newFakeMCPHTTP(t, "alpha", "Alpha server guidance.",
		[]fakeMCPTool{{
			name:        "lookup",
			description: "Lookup alpha.",
			readOnly:    testBoolPointer(true),
			handler:     func(map[string]any) string { return "alpha-ok" },
		}}, "", nil)
	mid := newFakeMCPHTTP(t, "mid", "Mid server guidance.",
		[]fakeMCPTool{{
			name:        "check",
			description: "Check mid.",
			readOnly:    testBoolPointer(true),
			handler:     func(map[string]any) string { return "mid-ok" },
		}}, "", nil)
	zeta := newFakeMCPHTTP(t, "zeta", "Zeta server guidance.",
		[]fakeMCPTool{{
			name:        "ping",
			description: "Ping zeta.",
			readOnly:    testBoolPointer(true),
			handler:     func(map[string]any) string { return "zeta-ok" },
		}}, "", nil)

	runWithOrder := func(name string, servers []any) (systemText string, toolsJSON []byte) {
		t.Helper()
		requests := &requestLog{}
		h := newHarness(t, recordingModel(requests,
			toolCallStep(llm.ToolCall{
				CallID: "call_read",
				Name:   "read_file",
				Input:  json.RawMessage(`{"path":"note.txt"}`),
			}),
			toolCallStep(llm.ToolCall{
				CallID: "call_mcp",
				Name:   "zeta_ping",
				Input:  json.RawMessage(`{}`),
			}),
			textStep("all done"),
		))
		initializeHarness(t, h)

		resp, _ := h.call(2, "session/new", map[string]any{
			"cwd":        cwd,
			"mcpServers": servers,
		})
		sessionID, _ := resultOf(t, resp)["sessionId"].(string)
		if sessionID == "" {
			t.Fatalf("%s: session/new returned empty sessionId: %v", name, resp)
		}

		promptText(h, 3, sessionID, "run multi-step turn")
		_ = h.drain(func(permission map[string]any) string {
			t.Fatalf("%s: unexpected permission request: %v", name, permission)
			return ""
		})

		logged := requests.all()
		if len(logged) != 3 {
			t.Fatalf("%s: captured %d model steps, want 3", name, len(logged))
		}

		firstSystem := requestSystemText(logged[0])
		firstTools, err := json.Marshal(logged[0].Tools)
		if err != nil {
			t.Fatalf("%s: marshal tools: %v", name, err)
		}

		// Verify all expected MCP tools are present in deterministic sorted order:
		// alpha_lookup < mid_check < zeta_ping.
		toolPos := make(map[string]int, len(logged[0].Tools))
		for idx, def := range logged[0].Tools {
			toolPos[def.Name] = idx
		}
		alphaToolIdx, hasAlpha := toolPos["alpha_lookup"]
		midToolIdx, hasMid := toolPos["mid_check"]
		zetaToolIdx, hasZeta := toolPos["zeta_ping"]
		if !hasAlpha || !hasMid || !hasZeta || alphaToolIdx >= midToolIdx || midToolIdx >= zetaToolIdx {
			t.Fatalf("%s: missing or unsorted MCP tools (alpha_lookup=%d/%v mid_check=%d/%v zeta_ping=%d/%v)",
				name, alphaToolIdx, hasAlpha, midToolIdx, hasMid, zetaToolIdx, hasZeta)
		}
		// Verify the zeta_ping MCP tool call actually succeeded in step 2.
		sawZetaOK := false
		for _, msg := range logged[2].Messages {
			for _, part := range msg.Content {
				if tr, ok := part.(*llm.ToolResultPart); ok && tr.CallID == "call_mcp" && strings.Contains(tr.Text(), "zeta-ok") {
					sawZetaOK = true
				}
			}
		}
		if !sawZetaOK {
			t.Fatalf("%s: expected call_mcp tool result containing zeta-ok in final step messages", name)
		}

		// Verify deterministic sorted MCP server instruction order: alpha < mid < zeta.
		alphaIdx := strings.Index(firstSystem, `MCP server "alpha" instructions:`)
		midIdx := strings.Index(firstSystem, `MCP server "mid" instructions:`)
		zetaIdx := strings.Index(firstSystem, `MCP server "zeta" instructions:`)
		if alphaIdx < 0 || midIdx < 0 || zetaIdx < 0 || alphaIdx >= midIdx || midIdx >= zetaIdx {
			t.Fatalf("%s: unsorted MCP instructions order (alpha=%d mid=%d zeta=%d) in:\n%s",
				name, alphaIdx, midIdx, zetaIdx, firstSystem)
		}

		for step := 1; step < len(logged); step++ {
			stepSystem := requestSystemText(logged[step])
			if stepSystem != firstSystem {
				t.Fatalf("%s: step %d system instructions drifted:\n--- step 0 ---\n%s\n--- step %d ---\n%s",
					name, step, firstSystem, step, stepSystem)
			}
			stepTools, err := json.Marshal(logged[step].Tools)
			if err != nil {
				t.Fatalf("%s: marshal step %d tools: %v", name, step, err)
			}
			if !bytes.Equal(stepTools, firstTools) {
				t.Fatalf("%s: step %d tool definitions drifted:\n--- step 0 ---\n%s\n--- step %d ---\n%s",
					name, step, firstTools, step, stepTools)
			}
		}

		if err := h.stop(); err != nil {
			t.Fatalf("%s: stop: %v", name, err)
		}
		return firstSystem, firstTools
	}

	srvAlpha := map[string]any{"type": "http", "name": "alpha", "url": alpha.URL}
	srvMid := map[string]any{"type": "http", "name": "mid", "url": mid.URL}
	srvZeta := map[string]any{"type": "http", "name": "zeta", "url": zeta.URL}

	sysA, toolsA := runWithOrder("order_zeta_alpha_mid", []any{srvZeta, srvAlpha, srvMid})
	sysB, toolsB := runWithOrder("order_mid_zeta_alpha", []any{srvMid, srvZeta, srvAlpha})

	if sysA != sysB {
		t.Fatalf("system instructions differed across server orderings:\n--- A ---\n%s\n--- B ---\n%s", sysA, sysB)
	}
	if !bytes.Equal(toolsA, toolsB) {
		t.Fatalf("tool definitions differed across server orderings:\n--- A ---\n%s\n--- B ---\n%s", toolsA, toolsB)
	}
}

func TestUsageObjectCacheTelemetry(t *testing.T) {
	full := usageObject(llm.Usage{
		PromptTokens:     100,
		CompletionTokens: 25,
		TotalTokens:      125,
		ReasoningTokens:  7,
		CachedTokens:     60,
		CacheWriteTokens: 40,
	})
	if full["inputTokens"] != 100 || full["outputTokens"] != 25 || full["totalTokens"] != 125 ||
		full["thoughtTokens"] != 7 || full["cachedReadTokens"] != 60 || full["cachedWriteTokens"] != 40 {
		t.Fatalf("usageObject(full) = %+v", full)
	}

	zero := usageObject(llm.Usage{
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
	})
	for _, omitted := range []string{"thoughtTokens", "cachedReadTokens", "cachedWriteTokens"} {
		if _, exists := zero[omitted]; exists {
			t.Fatalf("usageObject(zero) unexpectedly included %q: %+v", omitted, zero)
		}
	}
}

func TestPromptCache_S11_ACPCacheTelemetryParentAndSubagent(t *testing.T) {
	t.Run("non-zero cache read and write tokens reported without inflating usage_update", func(t *testing.T) {
		cwd := t.TempDir()
		parentStep1Usage := llm.Usage{
			PromptTokens:     100,
			CompletionTokens: 20,
			TotalTokens:      120,
			ReasoningTokens:  5,
			CachedTokens:     60,
			CacheWriteTokens: 40,
		}
		parentStep2Usage := llm.Usage{
			PromptTokens:     140,
			CompletionTokens: 30,
			TotalTokens:      170,
			ReasoningTokens:  3,
			CachedTokens:     90,
			CacheWriteTokens: 15,
		}
		childUsage := llm.Usage{
			PromptTokens:     80,
			CompletionTokens: 15,
			TotalTokens:      95,
			ReasoningTokens:  2,
			CachedTokens:     50,
			CacheWriteTokens: 25,
		}

		h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
			results := allToolResults(req)
			userText := lastUserText(req)
			switch {
			case strings.Contains(userText, "child telemetry check"):
				return sliceStream(ctx,
					llm.MessageStart{ID: "c1", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("child ok")},
					llm.MessageEnd{FinishReason: llm.FinishReasonStop, Usage: childUsage},
				), nil
			case len(results) > 0:
				return sliceStream(ctx,
					llm.MessageStart{ID: "p2", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("parent ok")},
					llm.MessageEnd{FinishReason: llm.FinishReasonStop, Usage: parentStep2Usage},
				), nil
			default:
				return sliceStream(ctx,
					llm.MessageStart{ID: "p1", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{
						CallID: "p_spawn",
						Name:   "subagent_spawn",
						Input:  json.RawMessage(`{"profile":"explorer","prompt":"child telemetry check"}`),
					})},
					llm.MessageEnd{FinishReason: llm.FinishReasonTool, Usage: parentStep1Usage},
				), nil
			}
		}))
		initializeHarness(t, h)
		rootID := createSession(t, h, 2, cwd, nil)

		promptText(h, 3, rootID, "spawn child for cache telemetry")
		frames := collectUntilRootIdle(h, rootID, nil, nil)

		var (
			childID            string
			parentUsageUpdates []map[string]any
			childUsageUpdates  []map[string]any
			parentIdleUsage    map[string]any
			childIdleUsage     map[string]any
			mirrorIdleUsage    map[string]any
		)
		for _, f := range frames {
			if f.update == nil {
				continue
			}
			if f.sessionID == rootID && f.update["sessionUpdate"] == "subagent_update" {
				if cid, _ := f.update["sessionId"].(string); cid != "" {
					childID = cid
				}
				if st, ok := f.update["state"].(map[string]any); ok && st["state"] == "idle" {
					mirrorIdleUsage, _ = st["usage"].(map[string]any)
				}
			}
			switch f.update["sessionUpdate"] {
			case "usage_update":
				if f.sessionID == rootID {
					parentUsageUpdates = append(parentUsageUpdates, f.update)
				} else if childID != "" && f.sessionID == childID {
					childUsageUpdates = append(childUsageUpdates, f.update)
				}
			case "state_update":
				if f.update["state"] == "idle" {
					if f.sessionID == rootID {
						parentIdleUsage, _ = f.update["usage"].(map[string]any)
					} else if childID != "" && f.sessionID == childID {
						childIdleUsage, _ = f.update["usage"].(map[string]any)
					}
				}
			}
		}

		if childID == "" {
			t.Fatal("missing child session ID")
		}
		const wantContextWindow = 128000 // mockllm default Limits.ContextWindow
		if len(parentUsageUpdates) != 2 {
			t.Fatalf("parent usage_update count = %d, want 2", len(parentUsageUpdates))
		}
		if used := parentUsageUpdates[0]["used"]; used != float64(120) {
			t.Fatalf("parent usage_update[0] used = %v, want 120 (no double counting)", used)
		}
		if size := parentUsageUpdates[0]["size"]; size != float64(wantContextWindow) {
			t.Fatalf("parent usage_update[0] size = %v, want %d", size, wantContextWindow)
		}
		if used := parentUsageUpdates[1]["used"]; used != float64(170) {
			t.Fatalf("parent usage_update[1] used = %v, want 170 (no double counting)", used)
		}
		if size := parentUsageUpdates[1]["size"]; size != float64(wantContextWindow) {
			t.Fatalf("parent usage_update[1] size = %v, want %d", size, wantContextWindow)
		}
		if len(childUsageUpdates) != 1 {
			t.Fatalf("child usage_update count = %d, want 1", len(childUsageUpdates))
		}
		if used := childUsageUpdates[0]["used"]; used != float64(95) {
			t.Fatalf("child usage_update[0] used = %v, want 95 (no double counting)", used)
		}
		if size := childUsageUpdates[0]["size"]; size != float64(wantContextWindow) {
			t.Fatalf("child usage_update[0] size = %v, want %d", size, wantContextWindow)
		}

		// Parent terminal usage accumulates across parent steps plus child subagent rollup.
		if parentIdleUsage == nil ||
			parentIdleUsage["inputTokens"] != float64(320) ||
			parentIdleUsage["outputTokens"] != float64(65) ||
			parentIdleUsage["totalTokens"] != float64(385) ||
			parentIdleUsage["thoughtTokens"] != float64(10) ||
			parentIdleUsage["cachedReadTokens"] != float64(200) ||
			parentIdleUsage["cachedWriteTokens"] != float64(80) {
			t.Fatalf("parent terminal usage = %v", parentIdleUsage)
		}

		// Child terminal usage (both on child state_update and mirrored parent subagent_update).
		assertChildUsage := func(label string, got map[string]any) {
			t.Helper()
			if got == nil ||
				got["inputTokens"] != float64(80) ||
				got["outputTokens"] != float64(15) ||
				got["totalTokens"] != float64(95) ||
				got["thoughtTokens"] != float64(2) ||
				got["cachedReadTokens"] != float64(50) ||
				got["cachedWriteTokens"] != float64(25) {
				t.Fatalf("%s usage = %v", label, got)
			}
		}
		assertChildUsage("child state_update", childIdleUsage)
		assertChildUsage("parent subagent_update mirror", mirrorIdleUsage)
	})

	t.Run("zero cache counts are omitted from parent and child payloads", func(t *testing.T) {
		cwd := t.TempDir()
		zeroUsage := llm.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30}

		h := newHarness(t, customStreamModel(func(ctx context.Context, req *llm.Request) (llm.Stream, error) {
			results := allToolResults(req)
			userText := lastUserText(req)
			switch {
			case strings.Contains(userText, "child zero cache"):
				return sliceStream(ctx,
					llm.MessageStart{ID: "c1", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("child ok")},
					llm.MessageEnd{FinishReason: llm.FinishReasonStop, Usage: zeroUsage},
				), nil
			case len(results) > 0:
				return sliceStream(ctx,
					llm.MessageStart{ID: "p2", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("parent ok")},
					llm.MessageEnd{FinishReason: llm.FinishReasonStop, Usage: zeroUsage},
				), nil
			default:
				return sliceStream(ctx,
					llm.MessageStart{ID: "p1", Model: "mock-1"},
					llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{
						CallID: "p_spawn",
						Name:   "subagent_spawn",
						Input:  json.RawMessage(`{"profile":"explorer","prompt":"child zero cache"}`),
					})},
					llm.MessageEnd{FinishReason: llm.FinishReasonTool, Usage: zeroUsage},
				), nil
			}
		}))
		initializeHarness(t, h)
		rootID := createSession(t, h, 2, cwd, nil)

		promptText(h, 3, rootID, "spawn child with zero cache counts")
		frames := collectUntilRootIdle(h, rootID, nil, nil)

		var childID string
		var parentIdleUsage, childIdleUsage map[string]any
		for _, f := range frames {
			if f.update == nil {
				continue
			}
			if f.sessionID == rootID && f.update["sessionUpdate"] == "subagent_update" {
				if cid, _ := f.update["sessionId"].(string); cid != "" {
					childID = cid
				}
			}
			if f.update["sessionUpdate"] == "state_update" && f.update["state"] == "idle" {
				if f.sessionID == rootID {
					parentIdleUsage, _ = f.update["usage"].(map[string]any)
				} else if childID != "" && f.sessionID == childID {
					childIdleUsage, _ = f.update["usage"].(map[string]any)
				}
			}
		}

		for label, u := range map[string]map[string]any{
			"parent": parentIdleUsage,
			"child":  childIdleUsage,
		} {
			if u == nil {
				t.Fatalf("%s terminal usage missing", label)
			}
			for _, omitted := range []string{"thoughtTokens", "cachedReadTokens", "cachedWriteTokens"} {
				if _, exists := u[omitted]; exists {
					t.Fatalf("%s usage unexpectedly included %q: %v", label, omitted, u)
				}
			}
		}
	})
}
