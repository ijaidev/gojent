package compaction_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

func TestNewSlidingWindow_Validation(t *testing.T) {
	t.Parallel()

	bad := []compaction.SlidingWindowConfig{
		{MaxTurns: -1},
		{MaxTokens: -1},
		{MaxTokensFraction: -0.1},
		{MaxTokensFraction: 1.1},
		{MaxTokensFraction: math.NaN()},
	}
	for i, cfg := range bad {
		if _, err := compaction.NewSlidingWindow(cfg); !errors.Is(err, compaction.ErrInvalidConfig) {
			t.Errorf("case %d: err = %v, want ErrInvalidConfig", i, err)
		}
	}

	var nilWindow *compaction.SlidingWindow
	if _, err := nilWindow.Compact(context.Background(), agent.CompactionRequest{}); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("nil receiver Compact err = %v, want ErrNilCompactor", err)
	}
}

func TestSlidingWindow_S8_TurnAndTokenBounds(t *testing.T) {
	t.Parallel()

	makeTurn := func(label string, payloadLen int) []llm.Message {
		reason := llm.NewReasoningPart("think " + label)
		if err := reason.Set("google", map[string]string{"sig": "sig-" + label}); err != nil {
			t.Fatalf("reason.Set: %v", err)
		}
		call := llm.NewToolCallPart(llm.ToolCall{
			CallID: "call-" + label,
			Name:   "echo",
			Input:  json.RawMessage(`{"v":"` + label + `"}`),
		})
		assistantCall := llm.AssistantMessageWithParts(reason, call)
		assistantCall.Provider = make(llm.ProviderData)
		if err := assistantCall.Provider.Set("openai", map[string]string{"id": "msg-" + label}); err != nil {
			t.Fatalf("assistantCall.Provider.Set: %v", err)
		}
		res := llm.NewToolResultPart(llm.ToolResult{
			CallID:  "call-" + label,
			Name:    "echo",
			Content: []llm.Part{llm.NewTextPart(strings.Repeat(label, payloadLen))},
		})
		return []llm.Message{
			llm.UserMessage("user " + label),
			assistantCall,
			llm.UserMessageWithParts(res),
			llm.AssistantMessage("answer " + label),
		}
	}

	t.Run("preserves leading system and developer prefix while dropping oldest complete turns by MaxTurns", func(t *testing.T) {
		t.Parallel()

		msgs := []llm.Message{
			llm.SystemMessage("keep system"),
			llm.DeveloperMessage("keep developer"),
		}
		msgs = append(msgs, makeTurn("0", 10)...)
		msgs = append(msgs, makeTurn("1", 10)...)
		msgs = append(msgs, makeTurn("2", 10)...)

		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 2})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}

		res, err := win.Compact(context.Background(), agent.CompactionRequest{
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
			t.Fatalf("ValidateTranscript: %v", err)
		}
		// 2 instruction msgs + 2 turns * 4 msgs = 10.
		if len(res.Messages) != 10 {
			t.Fatalf("len(res.Messages) = %d, want 10", len(res.Messages))
		}
		if res.Messages[0].Text() != "keep system" || res.Messages[1].Text() != "keep developer" {
			t.Fatalf("leading instructions altered: %+v", res.Messages[:2])
		}
		if res.Messages[2].Text() != "user 1" || res.Messages[6].Text() != "user 2" {
			t.Fatalf("kept wrong turns: [%q, %q]", res.Messages[2].Text(), res.Messages[6].Text())
		}
		// Verify retained provider metadata.
		var sig map[string]string
		if err := res.Messages[3].Content[0].(*llm.ReasoningPart).Get("google", &sig); err != nil || sig["sig"] != "sig-1" {
			t.Errorf("reasoning replay metadata lost: %v / %v", sig, err)
		}
		var msgMeta map[string]string
		if err := res.Messages[3].Provider.Get("openai", &msgMeta); err != nil || msgMeta["id"] != "msg-1" {
			t.Errorf("message replay metadata lost: %v / %v", msgMeta, err)
		}
	})

	t.Run("trims by MaxTokens and MaxTokensFraction without ever returning empty", func(t *testing.T) {
		t.Parallel()

		sys := llm.SystemMessage("system instructions")
		t0 := makeTurn("a", 400)
		t1 := makeTurn("b", 400)
		t2 := makeTurn("c", 400)
		var msgs []llm.Message
		msgs = append(msgs, sys)
		msgs = append(msgs, t0...)
		msgs = append(msgs, t1...)
		msgs = append(msgs, t2...)

		budget := compaction.EstimateTokens(append([]llm.Message{sys}, t2...)) + 10
		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTokens: budget})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}
		res, err := win.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("expected trimming by MaxTokens")
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}
		if len(res.Messages) != 5 || res.Messages[0].Text() != "system instructions" || res.Messages[1].Text() != "user c" {
			t.Fatalf("unexpected kept messages: len=%d first=%q second=%q", len(res.Messages), res.Messages[0].Text(), res.Messages[1].Text())
		}

		// Even if MaxTokens is smaller than system + newest turn, keeps newest complete turn.
		tinyWin, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{
			MaxTokensFraction: 0.1,
		})
		if err != nil {
			t.Fatalf("NewSlidingWindow tiny: %v", err)
		}
		tinyRes, err := tinyWin.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 100}, // limit = 10 tokens
		})
		if err != nil {
			t.Fatalf("tiny Compact: %v", err)
		}
		if !tinyRes.Compacted || len(tinyRes.Messages) != 5 || tinyRes.Messages[1].Text() != "user c" {
			t.Fatalf("expected newest turn + system kept even under tight budget, got compacted=%v len=%d", tinyRes.Compacted, len(tinyRes.Messages))
		}

		// Already a single turn -> cannot drop further, returns Compacted: false.
		singleRes, err := tinyWin.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: tinyRes.Messages,
			Limits:   llm.Limits{ContextWindow: 100},
		})
		if err != nil {
			t.Fatalf("single turn Compact: %v", err)
		}
		if singleRes.Compacted {
			t.Fatal("expected Compacted=false when only 1 turn remains")
		}
	})

	t.Run("no-op when within bounds, reactive fallback when window unknown, and context cancel", func(t *testing.T) {
		t.Parallel()

		msgs := append(makeTurn("x", 10), makeTurn("y", 10)...)
		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 5})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}
		res, err := win.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || res.Compacted {
			t.Fatalf("within bounds = (%+v, %v), want Compacted=false", res, err)
		}

		// Default SlidingWindow with unknown ContextWindow drops 1 turn on reactive overflow.
		defWin, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{})
		if err != nil {
			t.Fatalf("NewSlidingWindow default: %v", err)
		}
		reactRes, err := defWin.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil || !reactRes.Compacted || len(reactRes.Messages) != 4 || reactRes.Messages[0].Text() != "user y" {
			t.Fatalf("reactive fallback = (%+v, %v), want turn y only", reactRes, err)
		}

		// Reactive overflow also drops oldest turn when MaxTurns or MaxTokens were not exceeded by estimate.
		reactTurnsRes, err := win.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil || !reactTurnsRes.Compacted || len(reactTurnsRes.Messages) != 4 || reactTurnsRes.Messages[0].Text() != "user y" {
			t.Fatalf("reactive MaxTurns fallback = (%+v, %v), want turn y only", reactTurnsRes, err)
		}
		highBudgetWin, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTokens: 100_000})
		if err != nil {
			t.Fatalf("NewSlidingWindow highBudget: %v", err)
		}
		reactTokRes, err := highBudgetWin.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil || !reactTokRes.Compacted || len(reactTokRes.Messages) != 4 || reactTokRes.Messages[0].Text() != "user y" {
			t.Fatalf("reactive MaxTokens fallback = (%+v, %v), want turn y only", reactTokRes, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := win.Compact(ctx, agent.CompactionRequest{Messages: msgs}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}
	})
}
