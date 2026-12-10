package compaction_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

func TestNewToolPruner_Validation(t *testing.T) {
	t.Parallel()

	bad := []compaction.ToolPrunerConfig{
		{HighWatermarkTokens: -1},
		{LowWatermarkTokens: -1},
		{HighWatermarkTokens: 100, LowWatermarkTokens: 200},
		{HighWatermarkFraction: -0.1},
		{HighWatermarkFraction: 1.1},
		{HighWatermarkFraction: math.NaN()},
		{LowWatermarkFraction: -0.1},
		{LowWatermarkFraction: 1.5},
		{LowWatermarkFraction: math.Inf(1)},
		{HighWatermarkFraction: 0.5, LowWatermarkFraction: 0.7},
		{ProtectRecentTurns: -1},
		{ProtectRecentTokens: -1},
		{MinPayloadBytes: -1},
	}
	for i, cfg := range bad {
		if _, err := compaction.NewToolPruner(cfg); !errors.Is(err, compaction.ErrInvalidConfig) {
			t.Errorf("case %d (%+v): err = %v, want ErrInvalidConfig", i, cfg, err)
		}
	}

	var nilPruner *compaction.ToolPruner
	if _, err := nilPruner.Compact(context.Background(), agent.CompactionRequest{}); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("nil receiver Compact err = %v, want ErrNilCompactor", err)
	}
}

func TestToolPruner_S7_WatermarksPrefixPreservationAndCorrelation(t *testing.T) {
	t.Parallel()

	makeToolTurn := func(callID, toolName, output string) []llm.Message {
		call := llm.NewToolCallPart(llm.ToolCall{
			CallID: callID,
			Name:   toolName,
			Kind:   llm.ToolKindFunction,
			Input:  json.RawMessage(`{"q":"test"}`),
		})
		if err := call.Set("google", map[string]string{"sig": "sig-" + callID}); err != nil {
			t.Fatalf("call.Set: %v", err)
		}
		res := llm.NewToolResultPart(llm.ToolResult{
			CallID:  callID,
			Name:    toolName,
			Kind:    llm.ToolKindFunction,
			Status:  llm.ToolStatusCompleted,
			Content: []llm.Part{llm.NewTextPart(output)},
		})
		if err := res.Set("anthropic", map[string]string{"tag": "meta-" + callID}); err != nil {
			t.Fatalf("res.Set: %v", err)
		}
		reason := llm.NewReasoningPart("reasoning " + callID)
		if err := reason.Set("openai", map[string]string{"item": "r-" + callID}); err != nil {
			t.Fatalf("reason.Set: %v", err)
		}
		assistant := llm.AssistantMessageWithParts(reason, call)
		assistant.Provider = make(llm.ProviderData)
		if err := assistant.Provider.Set("openai", map[string]string{"resp": "msg-" + callID}); err != nil {
			t.Fatalf("assistant.Provider.Set: %v", err)
		}
		return []llm.Message{
			llm.UserMessage("prompt " + callID),
			assistant,
			llm.UserMessageWithParts(res),
			llm.AssistantMessage("done " + callID),
		}
	}

	t.Run("below high watermark leaves messages byte-for-byte unchanged", func(t *testing.T) {
		t.Parallel()

		msgs := append(makeToolTurn("c0", "read_file", strings.Repeat("a", 800)), makeToolTurn("c1", "read_file", strings.Repeat("b", 800))...)
		beforeJSON, err := json.Marshal(msgs)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		tokens := compaction.EstimateTokens(msgs)

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: tokens + 100,
			LowWatermarkTokens:  tokens / 2,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		res, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if res.Compacted {
			t.Fatalf("Compacted = true below high watermark, want false")
		}
		afterJSON, err := json.Marshal(msgs)
		if err != nil {
			t.Fatalf("Marshal after: %v", err)
		}
		if !bytes.Equal(beforeJSON, afterJSON) {
			t.Fatal("input messages mutated below high watermark")
		}
	})

	t.Run("above high watermark prunes oldest eligible results down to low watermark while protecting recent tail", func(t *testing.T) {
		t.Parallel()

		// 3 turns, each with a ~500-token tool output (2000 bytes).
		turn0 := makeToolTurn("c0", "read_file", strings.Repeat("0", 2000))
		turn1 := makeToolTurn("c1", "grep_files", strings.Repeat("1", 2000))
		turn2 := makeToolTurn("c2", "list_files", strings.Repeat("2", 2000))

		var msgs []llm.Message
		msgs = append(msgs, turn0...)
		msgs = append(msgs, turn1...)
		msgs = append(msgs, turn2...)
		beforeJSON, err := json.Marshal(msgs)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}

		turnTokens := compaction.EstimateTokens(turn0)
		// Total is ~3 * turnTokens (~1600).
		// High watermark = 2.5 * turnTokens -> triggers.
		// Low watermark = 2.1 * turnTokens -> pruning ONLY turn0 brings total to ~2.05 * turnTokens <= low,
		// so turn1 MUST stay untouched!
		high := compaction.EstimateTokens(msgs) - 50
		low := compaction.EstimateTokens(msgs) - turnTokens + 100

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: high,
			LowWatermarkTokens:  low,
			ProtectRecentTurns:  1,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		res, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true")
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("compacted transcript invalid: %v", err)
		}

		// Original caller slice must remain byte-for-byte unchanged.
		afterOrigJSON, err := json.Marshal(msgs)
		if err != nil {
			t.Fatalf("Marshal orig: %v", err)
		}
		if !bytes.Equal(beforeJSON, afterOrigJSON) {
			t.Fatal("Compact mutated caller slice")
		}

		// Turn 0 tool result was pruned, preserving CallID, Name, Kind, Status, and Provider metadata.
		prunedPart := res.Messages[2].Content[0].(*llm.ToolResultPart)
		if prunedPart.CallID != "c0" || prunedPart.Name != "read_file" || prunedPart.Kind != llm.ToolKindFunction || prunedPart.Status != llm.ToolStatusCompleted {
			t.Fatalf("pruned tool result metadata corrupted: %+v", prunedPart.ToolResult)
		}
		if !strings.Contains(prunedPart.Text(), "read_file") || !strings.Contains(prunedPart.Text(), "2000 bytes") {
			t.Errorf("unexpected placeholder text: %q", prunedPart.Text())
		}
		var partMeta map[string]string
		if err := prunedPart.Get("anthropic", &partMeta); err != nil || partMeta["tag"] != "meta-c0" {
			t.Errorf("prunedPart.Provider lost: %v / %v", partMeta, err)
		}

		// Turn 1 and Turn 2 remained untouched (stopped at low watermark).
		if got := res.Messages[6].Content[0].(*llm.ToolResultPart).Text(); got != strings.Repeat("1", 2000) {
			t.Errorf("turn 1 tool result should not have been pruned after hitting low watermark, got len=%d", len(got))
		}
		if got := res.Messages[10].Content[0].(*llm.ToolResultPart).Text(); got != strings.Repeat("2", 2000) {
			t.Errorf("turn 2 protected tool result was pruned, got len=%d", len(got))
		}

		// Re-running on already-pruned transcript below high watermark is a no-op.
		res2, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: res.Messages,
		})
		if err != nil {
			t.Fatalf("second Compact: %v", err)
		}
		if res2.Compacted {
			t.Fatal("expected second Compact to return Compacted=false")
		}
	})
}

func TestToolPruner_SingleTurnMultiStepAndTokenTailAndOptions(t *testing.T) {
	t.Parallel()

	t.Run("default tail protects last step in single-turn multi-step loop", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.UserMessage("investigate"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c0", Name: "read_file", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c0", Name: "read_file", Content: []llm.Part{llm.NewTextPart(strings.Repeat("x", 1600))}}),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "read_file", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c1", Name: "read_file", Content: []llm.Part{llm.NewTextPart(strings.Repeat("y", 1600))}}),
		}

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkFraction: 0.50,
			LowWatermarkFraction:  0.25,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		res, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 1000},
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("expected single-turn earlier step output to be pruned")
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}
		if res.Messages[2].Content[0].(*llm.ToolResultPart).Text() == strings.Repeat("x", 1600) {
			t.Error("c0 should have been pruned")
		}
		if res.Messages[4].Content[0].(*llm.ToolResultPart).Text() != strings.Repeat("y", 1600) {
			t.Error("newest c1 should have been protected")
		}
	})

	t.Run("ProtectRecentTokens, MinPayloadBytes, custom Placeholder, and InputRequired safety", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.UserMessage("step 0"),
			llm.AssistantMessageWithParts(
				llm.NewToolCallPart(llm.ToolCall{CallID: "small", Name: "ping", Input: json.RawMessage(`{}`)}),
				llm.NewToolCallPart(llm.ToolCall{CallID: "need-input", Name: "ask", Input: json.RawMessage(`{}`)}),
				llm.NewToolCallPart(llm.ToolCall{CallID: "big-file", Name: "load", Input: json.RawMessage(`{}`)}),
			),
			llm.UserMessageWithParts(
				llm.NewToolResultPart(llm.ToolResult{
					CallID:  "small",
					Name:    "ping",
					Content: []llm.Part{llm.NewTextPart(strings.Repeat("s", 300))},
				}),
				llm.NewToolResultPart(llm.ToolResult{
					CallID:        "need-input",
					Name:          "ask",
					Status:        llm.ToolStatusInputRequired,
					Content:       []llm.Part{llm.NewTextPart(strings.Repeat("q", 1000))},
					InputRequests: json.RawMessage(`{"prompt":"confirm?"}`),
				}),
				llm.NewToolResultPart(llm.ToolResult{
					CallID:     "big-file",
					Name:       "load",
					Content:    []llm.Part{llm.FileFromBytes([]byte(strings.Repeat("f", 2000)), "application/octet-stream")},
					Structured: json.RawMessage(`{"rows":[1,2,3]}`),
				}),
			),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "recent", Name: "echo", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "recent", Name: "echo", Content: []llm.Part{llm.NewTextPart(strings.Repeat("r", 1200))}}),
		}

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 100,
			LowWatermarkTokens:  50,
			ProtectRecentTokens: 250,
			MinPayloadBytes:     500,
			Placeholder: func(info compaction.PrunedToolResult) string {
				return fmt.Sprintf("OMITTED:%s:%s:%d", info.CallID, info.Name, info.PayloadBytes)
			},
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		res, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("expected compaction")
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}

		// small (< MinPayloadBytes) untouched.
		if got := res.Messages[2].Content[0].(*llm.ToolResultPart).Text(); got != strings.Repeat("s", 300) {
			t.Errorf("small output should be skipped, got %q", got)
		}
		// InputRequired untouched.
		askRes := res.Messages[2].Content[1].(*llm.ToolResultPart)
		if askRes.Status != llm.ToolStatusInputRequired || len(askRes.InputRequests) == 0 || askRes.Text() != strings.Repeat("q", 1000) {
			t.Errorf("InputRequired result altered: %+v", askRes.ToolResult)
		}
		// big-file pruned with custom placeholder and cleared Structured.
		bigRes := res.Messages[2].Content[2].(*llm.ToolResultPart)
		if got := bigRes.Text(); got != "OMITTED:big-file:load:2016" {
			t.Errorf("big-file placeholder = %q, want OMITTED:big-file:load:2016", got)
		}
		if len(bigRes.Structured) != 0 {
			t.Errorf("big-file Structured should be cleared, got %s", bigRes.Structured)
		}
		// recent protected by ProtectRecentTokens.
		if got := res.Messages[4].Content[0].(*llm.ToolResultPart).Text(); got != strings.Repeat("r", 1200) {
			t.Errorf("recent result should be protected, got len=%d", len(got))
		}
	})

	t.Run("reactive compaction prunes even with unknown ContextWindow and canceled context fails cleanly", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.UserMessage("old"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c0", Name: "dump", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c0", Name: "dump", Content: []llm.Part{llm.NewTextPart(strings.Repeat("d", 1000))}}),
			llm.UserMessage("new"),
			llm.AssistantMessage("ok"),
		}
		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		// Proactive with unknown ContextWindow -> untouched.
		proRes, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || proRes.Compacted {
			t.Fatalf("proactive unknown window = (%+v, %v), want Compacted=false", proRes, err)
		}

		// Reactive with unknown ContextWindow -> prunes old tool output.
		reactRes, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil || !reactRes.Compacted {
			t.Fatalf("reactive unknown window = (%+v, %v), want Compacted=true", reactRes, err)
		}
		if err := llm.ValidateTranscript(reactRes.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := pruner.Compact(ctx, agent.CompactionRequest{Trigger: agent.CompactionReactive, Messages: msgs}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Compact err = %v, want context.Canceled", err)
		}
	})

	t.Run("falls back to default placeholder on empty custom string and returns Compacted=false when nothing eligible", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.UserMessage("old"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c0", Name: "dump", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c0", Name: "dump", Content: []llm.Part{llm.NewTextPart(strings.Repeat("d", 1000))}}),
			llm.UserMessage("new"),
			llm.AssistantMessage("ok"),
		}

		// Empty custom placeholder falls back to non-empty default.
		emptyPlaceholderPruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 50,
			LowWatermarkTokens:  20,
			Placeholder:         func(compaction.PrunedToolResult) string { return "" },
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}
		res, err := emptyPlaceholderPruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || !res.Compacted {
			t.Fatalf("Compact = (%+v, %v), want Compacted=true", res, err)
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}
		if got := res.Messages[2].Content[0].(*llm.ToolResultPart).Text(); !strings.Contains(got, "pruned tool output: dump (1000 bytes)") {
			t.Errorf("fallback placeholder = %q", got)
		}

		// Nothing eligible (MinPayloadBytes exceeds all old outputs) -> Compacted: false.
		highMinPruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 50,
			LowWatermarkTokens:  20,
			MinPayloadBytes:     5000,
		})
		if err != nil {
			t.Fatalf("NewToolPruner highMin: %v", err)
		}
		noopRes, err := highMinPruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || noopRes.Compacted {
			t.Fatalf("high MinPayloadBytes = (%+v, %v), want Compacted=false", noopRes, err)
		}
	})

	t.Run("already-pruned default placeholders are idempotent across repeated proactive, reactive, and chained passes", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.UserMessage("turn 0"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c0", Name: "blob", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c0", Name: "blob", Content: []llm.Part{llm.NewTextPart(strings.Repeat("x", 1200))}}),
			llm.UserMessage("turn 1"),
			llm.AssistantMessage("ok"),
		}
		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 50,
			LowWatermarkTokens:  10,
			ProtectRecentTurns:  1,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		first, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || !first.Compacted {
			t.Fatalf("first Compact = (%+v, %v), want Compacted=true", first, err)
		}
		wantPlaceholder := "[pruned tool output: blob (1200 bytes)]"
		if got := first.Messages[2].Content[0].(*llm.ToolResultPart).Text(); got != wantPlaceholder {
			t.Fatalf("first placeholder = %q, want %q", got, wantPlaceholder)
		}

		// Second proactive pass (still above high watermark because new large turn is appended)
		// must NOT rewrite c0's original byte count placeholder.
		grown := append(llm.CloneMessages(first.Messages),
			llm.UserMessage("turn 2"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c2", Name: "blob", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c2", Name: "blob", Content: []llm.Part{llm.NewTextPart(strings.Repeat("y", 1200))}}),
			llm.UserMessage("turn 3"),
			llm.AssistantMessage("ok 3"),
		)
		second, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: grown,
		})
		if err != nil || !second.Compacted {
			t.Fatalf("second Compact = (%+v, %v), want Compacted=true", second, err)
		}
		if got := second.Messages[2].Content[0].(*llm.ToolResultPart).Text(); got != wantPlaceholder {
			t.Fatalf("c0 placeholder rewritten to %q, want unchanged %q", got, wantPlaceholder)
		}

		// Reactive pass on already-pruned transcript returns Compacted=false (idempotent).
		reactAgain, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: first.Messages,
		})
		if err != nil {
			t.Fatalf("reactive again err: %v", err)
		}
		if reactAgain.Compacted {
			t.Fatalf("expected reactive pass on already-pruned transcript to return Compacted=false, got %+v", reactAgain.Messages[2])
		}

		// In Chain(ToolPruner, SlidingWindow), already-pruned ToolPruner must not short-circuit SlidingWindow.
		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 1})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}
		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages:       []agent.Compactor{pruner, win},
			TargetTokens: 800,
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}
		chainRes, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: first.Messages,
		})
		if err != nil || !chainRes.Compacted {
			t.Fatalf("chain reactive on already-pruned = (%+v, %v), want SlidingWindow to trim", chainRes, err)
		}
		if len(chainRes.Messages) != 2 || chainRes.Messages[0].Text() != "turn 1" {
			t.Fatalf("expected SlidingWindow to keep turn 1 only, got %+v", chainRes.Messages)
		}
	})

	t.Run("reactive overflow falls back to pruning oversized newest tool result when nothing older is eligible", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.UserMessage("inspect huge file"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c-big", Name: "read_file", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c-big", Name: "read_file", Content: []llm.Part{llm.NewTextPart(strings.Repeat("z", 4000))}}),
		}
		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 100,
			LowWatermarkTokens:  50,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		// Proactive still protects the newest tool output.
		proRes, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || proRes.Compacted {
			t.Fatalf("proactive single huge output = (%+v, %v), want Compacted=false (protected)", proRes, err)
		}

		// Reactive overflow falls back to pruning the oversized newest result.
		reactRes, err := pruner.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil || !reactRes.Compacted {
			t.Fatalf("reactive single huge output = (%+v, %v), want Compacted=true", reactRes, err)
		}
		if err := llm.ValidateTranscript(reactRes.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}
		if got := reactRes.Messages[2].Content[0].(*llm.ToolResultPart).Text(); got != "[pruned tool output: read_file (4000 bytes)]" {
			t.Fatalf("reactive newest placeholder = %q", got)
		}
	})
}
