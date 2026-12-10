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
	"github.com/ijaidev/gojent/core/session"
)

func TestNewChain_Validation(t *testing.T) {
	t.Parallel()

	noop := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
		return agent.CompactionResult{}, nil
	})
	var typedNil *compaction.ToolPruner

	bad := []compaction.ChainConfig{
		{},
		{Stages: []agent.Compactor{nil}},
		{Stages: []agent.Compactor{noop, typedNil}},
		{Stages: []agent.Compactor{noop}, TargetTokens: -1},
		{Stages: []agent.Compactor{noop}, TargetFraction: -0.1},
		{Stages: []agent.Compactor{noop}, TargetFraction: 1.2},
		{Stages: []agent.Compactor{noop}, TargetFraction: math.NaN()},
	}
	for i, cfg := range bad {
		if _, err := compaction.NewChain(cfg); err == nil {
			t.Errorf("case %d: expected validation error, got nil", i)
		}
	}

	var nilChain *compaction.Chain
	if _, err := nilChain.Compact(context.Background(), agent.CompactionRequest{}); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("nil receiver Compact err = %v, want ErrNilCompactor", err)
	}
}

func TestChain_S10_ShortCircuitUsageForwardingAndAggregation(t *testing.T) {
	t.Parallel()

	makeConvo := func(payloadSize int) []llm.Message {
		return []llm.Message{
			llm.UserMessage("t0"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c0", Name: "read", Input: json.RawMessage(`{}`)})),
			llm.ToolResultsMessage(llm.ToolResult{CallID: "c0", Name: "read", Content: []llm.Part{llm.NewTextPart(strings.Repeat("x", payloadSize))}}),
			llm.AssistantMessage("a0"),
			llm.UserMessage("t1"),
			llm.AssistantMessage("a1"),
		}
	}

	t.Run("short-circuits when pruning alone reduces conversation under TargetTokens", func(t *testing.T) {
		t.Parallel()

		msgs := makeConvo(2400) // ~600+ tokens
		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 200,
			LowWatermarkTokens:  100,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		stage2Called := false
		stage2 := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			stage2Called = true
			return agent.CompactionResult{Compacted: true, Messages: []llm.Message{llm.UserMessage("stage2")}}, nil
		})

		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages:       []agent.Compactor{pruner, stage2},
			TargetTokens: 150,
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		res, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true")
		}
		if stage2Called {
			t.Fatal("stage 2 was called even though pruning brought transcript below TargetTokens")
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}
	})

	t.Run("forwards pruned transcript and adjusted LastUsage when still above TargetTokens", func(t *testing.T) {
		t.Parallel()

		msgs := makeConvo(2400)
		// Also make turn 1 large so pruning turn 0 still leaves > TargetTokens.
		msgs[4] = llm.UserMessage(strings.Repeat("u", 1600))
		msgs[5] = llm.AssistantMessage(strings.Repeat("a", 1600))

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 300,
			LowWatermarkTokens:  150,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}

		var gotStage2Req agent.CompactionRequest
		stage1 := agent.CompactorFunc(func(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			res, err := pruner.Compact(ctx, req)
			res.Usage = llm.Usage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}
			return res, err
		})
		stage2 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			gotStage2Req = req
			return agent.CompactionResult{
				Messages:  []llm.Message{llm.UserMessage("summarized"), req.Messages[4], req.Messages[5]},
				Compacted: true,
				Usage:     llm.Usage{PromptTokens: 40, CompletionTokens: 15, TotalTokens: 55, ReasoningTokens: 3},
			}, nil
		})

		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages:         []agent.Compactor{stage1, stage2},
			TargetFraction: 0.25,
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		initialTokens := compaction.EstimateTokens(msgs)
		res, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:   agent.CompactionProactive,
			Messages:  msgs,
			Limits:    llm.Limits{ContextWindow: 1000}, // Target = 250 tokens
			LastUsage: llm.Usage{PromptTokens: initialTokens, CompletionTokens: 20, TotalTokens: initialTokens + 20, CachedTokens: initialTokens - 10},
			Session:   &session.Session{ID: "s1", ResourceID: "r1"},
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true")
		}

		// Stage 2 received the pruned transcript, not the raw unpruned transcript.
		if !strings.Contains(gotStage2Req.Messages[2].Content[0].(*llm.ToolResultPart).Text(), "pruned tool output") {
			t.Fatalf("stage 2 did not receive pruned tool output: %+v", gotStage2Req.Messages[2])
		}
		// LastUsage was reduced by stage 1's estimated token savings (~600 tokens).
		expectedAfterPrune := compaction.EstimateTokens(gotStage2Req.Messages)
		if gotStage2Req.LastUsage.PromptTokens != expectedAfterPrune {
			t.Errorf("stage 2 LastUsage.PromptTokens = %d, want %d (initial=%d)",
				gotStage2Req.LastUsage.PromptTokens, expectedAfterPrune, initialTokens)
		}
		if gotStage2Req.LastUsage.CachedTokens > gotStage2Req.LastUsage.PromptTokens {
			t.Errorf("CachedTokens (%d) exceeds PromptTokens (%d)",
				gotStage2Req.LastUsage.CachedTokens, gotStage2Req.LastUsage.PromptTokens)
		}

		// Total usage aggregates both stages.
		wantUsage := llm.Usage{PromptTokens: 50, CompletionTokens: 17, TotalTokens: 67, ReasoningTokens: 3}
		if res.Usage != wantUsage {
			t.Errorf("Usage = %+v, want %+v", res.Usage, wantUsage)
		}
	})

	t.Run("aggregates partial usage on error, non-compacting stages, and clears stale usage when tokens grow", func(t *testing.T) {
		t.Parallel()

		errStage := errors.New("summarizer failed")
		stage0 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			req.Session.ResourceID = "mutated"
			return agent.CompactionResult{
				Messages:  []llm.Message{llm.UserMessage(strings.Repeat("bigger ", 50))},
				Compacted: true,
				Usage:     llm.Usage{PromptTokens: 11, CompletionTokens: 4, TotalTokens: 15},
			}, nil
		})
		var stage1LastUsage llm.Usage
		var stage1Session string
		stage1 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			stage1LastUsage = req.LastUsage
			stage1Session = req.Session.ResourceID
			return agent.CompactionResult{
				Compacted: false,
				Usage:     llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
			}, errStage
		})

		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages: []agent.Compactor{stage0, stage1},
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		res, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:   agent.CompactionProactive,
			Messages:  []llm.Message{llm.UserMessage("tiny")},
			LastUsage: llm.Usage{PromptTokens: 999, TotalTokens: 999},
			Session:   &session.Session{ID: "s1", ResourceID: "orig"},
		})
		if !errors.Is(err, errStage) {
			t.Fatalf("err = %v, want %v", err, errStage)
		}
		if res.Compacted {
			t.Fatal("Compacted must be false on stage error")
		}
		if stage1LastUsage != (llm.Usage{}) {
			t.Errorf("expected stale LastUsage cleared when tokens did not shrink, got %+v", stage1LastUsage)
		}
		if stage1Session != "orig" {
			t.Errorf("stage 0 session mutation leaked to stage 1: %q", stage1Session)
		}
		wantPartial := llm.Usage{PromptTokens: 18, CompletionTokens: 7, TotalTokens: 25}
		if res.Usage != wantPartial {
			t.Errorf("partial Usage = %+v, want %+v", res.Usage, wantPartial)
		}
	})

	t.Run("proactive under TargetTokens short-circuits immediately; reactive runs stage 0 first", func(t *testing.T) {
		t.Parallel()

		calls := 0
		stage := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			calls++
			return agent.CompactionResult{
				Messages:  []llm.Message{llm.UserMessage("shrunk")},
				Compacted: true,
			}, nil
		})
		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages:       []agent.Compactor{stage},
			TargetTokens: 500,
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		msgs := []llm.Message{llm.UserMessage("short")}
		proRes, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || proRes.Compacted || calls != 0 {
			t.Fatalf("proactive under target = (%+v, %v, calls=%d), want Compacted=false, calls=0", proRes, err, calls)
		}

		reactRes, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil || !reactRes.Compacted || calls != 1 {
			t.Fatalf("reactive under target = (%+v, %v, calls=%d), want Compacted=true, calls=1", reactRes, err, calls)
		}
	})

	t.Run("ToolPruner followed by SlidingWindow preserves Stage 0 changes and aggregates Stage 1 usage when Stage 1 is no-op", func(t *testing.T) {
		t.Parallel()

		msgs := makeConvo(2000)
		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 300,
			LowWatermarkTokens:  100,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}
		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{
			MaxTokens: 120,
		})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}

		stage1 := agent.CompactorFunc(func(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			res, err := win.Compact(ctx, req)
			res.Usage = llm.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}
			return res, err
		})
		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages: []agent.Compactor{pruner, stage1},
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		res, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true from pruner stage")
		}
		// SlidingWindow did not drop turn 0 because ToolPruner already brought total <= 120.
		if len(res.Messages) != len(msgs) {
			t.Fatalf("len(res.Messages) = %d, want %d (no turns dropped)", len(res.Messages), len(msgs))
		}
		if want := (llm.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}); res.Usage != want {
			t.Errorf("Usage = %+v, want %+v", res.Usage, want)
		}
	})
}
