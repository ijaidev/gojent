package compaction_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

type testStep struct {
	response *llm.Response
	err      error
}

type scriptTestModel struct {
	mu     sync.Mutex
	limits llm.Limits
	steps  []testStep
	calls  []llm.Request
	idx    int
}

func (m *scriptTestModel) ModelID() string { return "script-test" }

func (m *scriptTestModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    m.ModelID(),
		Limits:   m.limits,
		Features: llm.Features{
			Tools:             true,
			ParallelToolCalls: true,
			Reasoning:         true,
			PromptCaching:     llm.CacheModeAutomatic,
		},
	}
}

func (m *scriptTestModel) Generate(_ context.Context, req *llm.Request) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, *req.Clone())
	if m.idx >= len(m.steps) {
		return &llm.Response{
			Message:      llm.AssistantMessage("done"),
			FinishReason: llm.FinishReasonStop,
			Usage:        llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		}, nil
	}
	step := m.steps[m.idx]
	m.idx++
	if step.err != nil {
		return nil, step.err
	}
	return step.response, nil
}

func (m *scriptTestModel) Calls() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]llm.Request, len(m.calls))
	for i := range m.calls {
		out[i] = *m.calls[i].Clone()
	}
	return out
}

type sinkRecorder struct {
	mu     sync.Mutex
	events []agent.Event
}

func (s *sinkRecorder) Emit(ev agent.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
}

func (s *sinkRecorder) Events() []agent.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agent.Event, len(s.events))
	copy(out, s.events)
	return out
}

func TestAgentIntegration_ToolPrunerCachePrefixAndStorePreservation(t *testing.T) {
	t.Parallel()

	type in struct {
		Value string `json:"value"`
	}
	blobTool := tool.MustNew(tool.Config[in, string]{
		ID:          "blob",
		Description: "returns payload",
		Execute: func(_ context.Context, args in) (string, error) {
			return args.Value, nil
		},
	})

	store := session.NewMemory()
	sess := agent.WithSession("s-prune", "tenant-a")

	model := &scriptTestModel{
		limits: llm.Limits{ContextWindow: 1000},
		steps: []testStep{
			// Step 0: request small tool output -> still below high watermark on step 1.
			{response: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "blob", Input: json.RawMessage(`{"value":"small-out"}`)}),
				),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25},
			}},
			// Step 1: request large tool output -> pushes total over high watermark on step 2.
			{response: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewToolCallPart(llm.ToolCall{CallID: "c2", Name: "blob", Input: json.RawMessage(`{"value":"` + strings.Repeat("A", 1200) + `"}`)}),
				),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 30, CompletionTokens: 5, TotalTokens: 35},
			}},
			// Step 2: request another large tool output (now c1 & c2 exist; step 2 keeps c2 protected? Wait: c2 is lastUser!).
			// Let's do one more step so c2 becomes older than the newest step's c3!
			{response: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewToolCallPart(llm.ToolCall{CallID: "c3", Name: "blob", Input: json.RawMessage(`{"value":"` + strings.Repeat("B", 1200) + `"}`)}),
				),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 40, CompletionTokens: 5, TotalTokens: 45},
			}},
			// Step 3: final answer.
			{response: &llm.Response{
				Message:      llm.AssistantMessage("all good"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 50, CompletionTokens: 8, TotalTokens: 58},
			}},
		},
	}

	// High watermark = 450, Low watermark = 350.
	// Step 0 (~20t) -> no prune.
	// Step 1 (~50t) -> no prune; prefix byte-identical to step 0.
	// Step 2 (~370t, below 450) -> no prune; prefix byte-identical to step 1!
	// Step 3 (~700t > 450) -> prunes c2 (1200 bytes -> ~40 bytes), leaving c3 protected!
	pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
		HighWatermarkTokens: 450,
		LowWatermarkTokens:  350,
	})
	if err != nil {
		t.Fatalf("NewToolPruner: %v", err)
	}

	sink := &sinkRecorder{}
	a, err := agent.New(agent.Config{
		Name:         "pruner-agent",
		Instructions: "system prompt",
		Model:        model,
		Tools:        []tool.Tool{blobTool},
		Store:        store,
		Compactor:    pruner,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	resp, err := a.Generate(context.Background(), "run steps", sess, agent.WithSink(sink))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Text != "all good" {
		t.Fatalf("Text = %q, want all good", resp.Text)
	}

	calls := model.Calls()
	if len(calls) != 4 {
		t.Fatalf("model calls = %d, want 4", len(calls))
	}

	// Below high watermark (steps 0..2), prompt prefixes must remain byte-for-byte identical.
	p1, _ := json.Marshal(calls[1].Messages[:len(calls[0].Messages)])
	p0, _ := json.Marshal(calls[0].Messages)
	if !bytes.Equal(p0, p1) {
		t.Fatal("prefix changed between step 0 and step 1 below high watermark")
	}
	p2, _ := json.Marshal(calls[2].Messages[:len(calls[1].Messages)])
	p1Full, _ := json.Marshal(calls[1].Messages)
	if !bytes.Equal(p1Full, p2) {
		t.Fatal("prefix changed between step 1 and step 2 below high watermark")
	}

	// On step 3 (after crossing high watermark), c2 (index 5) was pruned while c3 (index 7) remained intact.
	c2StepRes, ok := calls[3].Messages[5].Content[0].(*llm.ToolResultPart)
	if !ok {
		t.Fatalf("calls[3].Messages[5].Content[0] = %T, want *llm.ToolResultPart", calls[3].Messages[5].Content[0])
	}
	if c2Text := c2StepRes.Text(); !strings.Contains(c2Text, "pruned tool output: blob (1200 bytes)") {
		t.Errorf("step 3 c2 = %q, want pruned placeholder", c2Text)
	}
	c3StepRes, ok := calls[3].Messages[7].Content[0].(*llm.ToolResultPart)
	if !ok {
		t.Fatalf("calls[3].Messages[7].Content[0] = %T, want *llm.ToolResultPart", calls[3].Messages[7].Content[0])
	}
	if c3Text := c3StepRes.Text(); c3Text != strings.Repeat("B", 1200) {
		t.Errorf("step 3 c3 should stay intact, got len=%d", len(c3Text))
	}

	// Raw store preserves full unpruned c2 payload.
	stored, err := store.Load(context.Background(), session.Session{ID: "s-prune", ResourceID: "tenant-a"})
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	c2Res, ok := stored[4].Content[0].(*llm.ToolResultPart)
	if !ok {
		t.Fatalf("stored[4].Content[0] = %T, want *llm.ToolResultPart", stored[4].Content[0])
	}
	if got := c2Res.Text(); got != strings.Repeat("A", 1200) {
		t.Errorf("stored raw c2 payload mutated, got len=%d", len(got))
	}
}

func TestAgentIntegration_SlidingWindowAndReactiveChain(t *testing.T) {
	t.Parallel()

	t.Run("SlidingWindow trims old persisted session turns while keeping instructions and raw store", func(t *testing.T) {
		t.Parallel()

		store := session.NewMemory()
		rawSess := session.Session{ID: "s-win", ResourceID: "t1"}
		err := store.Append(context.Background(), rawSess,
			llm.UserMessage("old 0"),
			llm.AssistantMessage("ans 0"),
			llm.UserMessage("old 1"),
			llm.AssistantMessage("ans 1"),
		)
		if err != nil {
			t.Fatalf("seed store: %v", err)
		}

		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 2})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}
		model := &scriptTestModel{steps: []testStep{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("ans 2"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 15, CompletionTokens: 5, TotalTokens: 20},
			},
		}}}
		a, err := agent.New(agent.Config{
			Name:         "win-agent",
			Instructions: "keep me",
			Model:        model,
			Store:        store,
			Compactor:    win,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		resp, err := a.Generate(context.Background(), "new 2", agent.WithSession("s-win", "t1"))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "ans 2" {
			t.Fatalf("Text = %q, want ans 2", resp.Text)
		}

		sent := model.Calls()[0].Messages
		if len(sent) != 4 || sent[0].Text() != "keep me" || sent[1].Text() != "old 1" || sent[3].Text() != "new 2" {
			t.Fatalf("unexpected model messages: %+v", sent)
		}

		stored, err := store.Load(context.Background(), rawSess)
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(stored) != 6 || stored[0].Text() != "old 0" {
			t.Fatalf("raw store modified: len=%d", len(stored))
		}
	})

	t.Run("Chain recovers reactively on ContextOverflow and rolls usage into run budget", func(t *testing.T) {
		t.Parallel()

		store := session.NewMemory()
		rawSess := session.Session{ID: "s-chain", ResourceID: "t1"}
		if err := store.Append(context.Background(), rawSess,
			llm.UserMessage("old turn"),
			llm.AssistantMessage("old reply"),
		); err != nil {
			t.Fatalf("seed store: %v", err)
		}

		stage0 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if req.Trigger == agent.CompactionReactive {
				return agent.CompactionResult{
					Compacted: false,
					Usage:     llm.Usage{PromptTokens: 4, CompletionTokens: 1, TotalTokens: 5},
				}, nil
			}
			return agent.CompactionResult{}, nil
		})
		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 1})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}
		stage1 := agent.CompactorFunc(func(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if req.Trigger != agent.CompactionReactive {
				return agent.CompactionResult{}, nil
			}
			res, err := win.Compact(ctx, req)
			res.Usage = llm.Usage{PromptTokens: 6, CompletionTokens: 2, TotalTokens: 8}
			return res, err
		})

		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages: []agent.Compactor{stage0, stage1},
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		overflowErr := &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("too many tokens")}
		model := &scriptTestModel{steps: []testStep{
			{err: overflowErr},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("recovered"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25},
			}},
		}}

		a, err := agent.New(agent.Config{
			Name:      "chain-agent",
			Model:     model,
			Store:     store,
			Compactor: chain,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		sink := &sinkRecorder{}
		resp, err := a.Generate(context.Background(), "fresh prompt", agent.WithSession("s-chain", "t1"), agent.WithSink(sink))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "recovered" {
			t.Fatalf("Text = %q, want recovered", resp.Text)
		}
		// Usage = stage0 (5) + stage1 (8) + model (25) = 38 total tokens.
		wantUsage := llm.Usage{PromptTokens: 30, CompletionTokens: 8, TotalTokens: 38}
		if resp.Usage != wantUsage {
			t.Errorf("resp.Usage = %+v, want %+v", resp.Usage, wantUsage)
		}
	})
}
