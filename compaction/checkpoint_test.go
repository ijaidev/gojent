package compaction_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/session/sessiontest"
	"github.com/ijaidev/gojent/core/tool"
)

type cpModelStep struct {
	response *llm.Response
	err      error
}

type cpScriptModel struct {
	mu     sync.Mutex
	limits llm.Limits
	steps  []cpModelStep
	calls  []llm.Request
	idx    int
}

func (m *cpScriptModel) ModelID() string { return "cp-script-model" }

func (m *cpScriptModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    m.ModelID(),
		Limits:   m.limits,
		Features: llm.Features{
			Tools:             true,
			ParallelToolCalls: true,
			Reasoning:         true,
		},
	}
}

func (m *cpScriptModel) Generate(_ context.Context, req *llm.Request) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, *req.Clone())
	if m.idx >= len(m.steps) {
		return &llm.Response{
			Message:      llm.AssistantMessage("ok"),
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

func (m *cpScriptModel) Calls() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]llm.Request, len(m.calls))
	for i := range m.calls {
		out[i] = *m.calls[i].Clone()
	}
	return out
}

type stubCheckpointStore struct {
	mu      sync.Mutex
	loadFn  func(context.Context, session.Session) (compaction.Checkpoint, bool, error)
	saveFn  func(context.Context, session.Session, compaction.Checkpoint) error
	saved   []compaction.Checkpoint
	entries map[string]compaction.Checkpoint
}

func (s *stubCheckpointStore) LoadCheckpoint(ctx context.Context, sess session.Session) (compaction.Checkpoint, bool, error) {
	if s.loadFn != nil {
		return s.loadFn(ctx, sess)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		return compaction.Checkpoint{}, false, nil
	}
	cp, ok := s.entries[sess.ResourceID+"\x00"+sess.ID]
	return cp, ok, nil
}

func (s *stubCheckpointStore) SaveCheckpoint(ctx context.Context, sess session.Session, cp compaction.Checkpoint) error {
	if s.saveFn != nil {
		return s.saveFn(ctx, sess, cp)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]compaction.Checkpoint)
	}
	s.saved = append(s.saved, cp)
	s.entries[sess.ResourceID+"\x00"+sess.ID] = cp
	return nil
}

type jsonCheckpointStore struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newJSONCheckpointStore() *jsonCheckpointStore {
	return &jsonCheckpointStore{data: make(map[string][]byte)}
}

func (s *jsonCheckpointStore) LoadCheckpoint(ctx context.Context, sess session.Session) (compaction.Checkpoint, bool, error) {
	if err := ctx.Err(); err != nil {
		return compaction.Checkpoint{}, false, err
	}
	if err := sess.Validate(); err != nil {
		return compaction.Checkpoint{}, false, err
	}
	s.mu.RLock()
	raw, ok := s.data[sess.ResourceID+"\x00"+sess.ID]
	s.mu.RUnlock()
	if !ok {
		return compaction.Checkpoint{}, false, nil
	}
	var cp compaction.Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return compaction.Checkpoint{}, false, err
	}
	return cp, true, nil
}

func (s *jsonCheckpointStore) SaveCheckpoint(ctx context.Context, sess session.Session, cp compaction.Checkpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sess.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.data[sess.ResourceID+"\x00"+sess.ID] = raw
	s.mu.Unlock()
	return nil
}

type failingSessionStore struct {
	loadErr   error
	appendErr error
}

func (s failingSessionStore) Load(context.Context, session.Session) ([]llm.Message, error) {
	return nil, s.loadErr
}

func (s failingSessionStore) Append(context.Context, session.Session, ...llm.Message) error {
	return s.appendErr
}

func TestCheckpointStore_SessionConformance(t *testing.T) {
	t.Parallel()

	sessiontest.Run(t, func(t *testing.T) session.Store {
		t.Helper()
		base := session.NewMemory()
		t.Cleanup(func() { _ = base.Close() })
		wrapped, err := compaction.WrapStore(base, compaction.NewMemoryCheckpointStore())
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		return wrapped
	})
}

func TestCheckpoint_ValidationAndNilReceivers(t *testing.T) {
	t.Parallel()

	base := session.NewMemory()
	cpStore := compaction.NewMemoryCheckpointStore()
	noop := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
		return agent.CompactionResult{}, nil
	})

	var typedNilBase *session.Memory
	var typedNilCP *compaction.MemoryCheckpointStore
	var typedNilCompactor *compaction.SlidingWindow

	if _, err := compaction.WrapStore(nil, cpStore); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("WrapStore(nil, cp) = %v, want ErrNilStore", err)
	}
	if _, err := compaction.WrapStore(typedNilBase, cpStore); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("WrapStore(typedNil, cp) = %v, want ErrNilStore", err)
	}
	if _, err := compaction.WrapStore(base, nil); !errors.Is(err, compaction.ErrNilCheckpointStore) {
		t.Errorf("WrapStore(base, nil) = %v, want ErrNilCheckpointStore", err)
	}
	if _, err := compaction.WrapStore(base, typedNilCP); !errors.Is(err, compaction.ErrNilCheckpointStore) {
		t.Errorf("WrapStore(base, typedNil) = %v, want ErrNilCheckpointStore", err)
	}

	if _, err := compaction.NewCheckpointingCompactor(nil, cpStore, noop); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("NewCheckpointingCompactor(nil, ...) = %v, want ErrNilStore", err)
	}
	if _, err := compaction.NewCheckpointingCompactor(typedNilBase, cpStore, noop); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("NewCheckpointingCompactor(typedNil, ...) = %v, want ErrNilStore", err)
	}
	if _, err := compaction.NewCheckpointingCompactor(base, nil, noop); !errors.Is(err, compaction.ErrNilCheckpointStore) {
		t.Errorf("NewCheckpointingCompactor(..., nil, ...) = %v, want ErrNilCheckpointStore", err)
	}
	if _, err := compaction.NewCheckpointingCompactor(base, typedNilCP, noop); !errors.Is(err, compaction.ErrNilCheckpointStore) {
		t.Errorf("NewCheckpointingCompactor(..., typedNil, ...) = %v, want ErrNilCheckpointStore", err)
	}
	if _, err := compaction.NewCheckpointingCompactor(base, cpStore, nil); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("NewCheckpointingCompactor(..., nil) = %v, want ErrNilCompactor", err)
	}
	if _, err := compaction.NewCheckpointingCompactor(base, cpStore, typedNilCompactor); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("NewCheckpointingCompactor(..., typedNil) = %v, want ErrNilCompactor", err)
	}

	var nilStore *compaction.Store
	if _, err := nilStore.Load(context.Background(), session.Session{ID: "s"}); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("nil Store.Load = %v, want ErrNilStore", err)
	}
	if err := nilStore.Append(context.Background(), session.Session{ID: "s"}, llm.UserMessage("hi")); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("nil Store.Append = %v, want ErrNilStore", err)
	}
	if _, err := nilStore.Compactor(noop); !errors.Is(err, compaction.ErrNilStore) {
		t.Errorf("nil Store.Compactor = %v, want ErrNilStore", err)
	}

	wrapped, err := compaction.WrapStore(base, cpStore)
	if err != nil {
		t.Fatalf("WrapStore: %v", err)
	}
	if _, err := wrapped.Compactor(nil); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("wrapped.Compactor(nil) = %v, want ErrNilCompactor", err)
	}

	var nilMem *compaction.MemoryCheckpointStore
	if _, _, err := nilMem.LoadCheckpoint(context.Background(), session.Session{ID: "s"}); !errors.Is(err, compaction.ErrNilCheckpointStore) {
		t.Errorf("nil MemoryCheckpointStore.LoadCheckpoint = %v, want ErrNilCheckpointStore", err)
	}
	if err := nilMem.SaveCheckpoint(context.Background(), session.Session{ID: "s"}, compaction.Checkpoint{Offset: 1, Messages: []llm.Message{llm.UserMessage("x")}}); !errors.Is(err, compaction.ErrNilCheckpointStore) {
		t.Errorf("nil MemoryCheckpointStore.SaveCheckpoint = %v, want ErrNilCheckpointStore", err)
	}

	var nilCompactor *compaction.CheckpointingCompactor
	if _, err := nilCompactor.Compact(context.Background(), agent.CompactionRequest{}); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("nil CheckpointingCompactor.Compact = %v, want ErrNilCompactor", err)
	}

	// MemoryCheckpointStore validation & cancellation checks.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	validMsg := []llm.Message{llm.UserMessage("ok")}
	if _, _, err := cpStore.LoadCheckpoint(canceledCtx, session.Session{ID: "s"}); !errors.Is(err, context.Canceled) {
		t.Errorf("LoadCheckpoint canceled = %v, want context.Canceled", err)
	}
	if _, _, err := cpStore.LoadCheckpoint(context.Background(), session.Session{}); !errors.Is(err, session.ErrIDRequired) {
		t.Errorf("LoadCheckpoint empty ID = %v, want ErrIDRequired", err)
	}
	if err := cpStore.SaveCheckpoint(canceledCtx, session.Session{ID: "s"}, compaction.Checkpoint{Offset: 1, Messages: validMsg}); !errors.Is(err, context.Canceled) {
		t.Errorf("SaveCheckpoint canceled = %v, want context.Canceled", err)
	}
	if err := cpStore.SaveCheckpoint(context.Background(), session.Session{}, compaction.Checkpoint{Offset: 1, Messages: validMsg}); !errors.Is(err, session.ErrIDRequired) {
		t.Errorf("SaveCheckpoint empty ID = %v, want ErrIDRequired", err)
	}
	for _, badCP := range []compaction.Checkpoint{
		{Offset: 0, Messages: validMsg},
		{Offset: -2, Messages: validMsg},
		{Offset: 1, Messages: nil},
		{Offset: 1, Messages: []llm.Message{llm.ToolResultsMessage(llm.ToolResult{CallID: "orphan", Name: "t", Content: []llm.Part{llm.NewTextPart("x")}})}},
	} {
		if err := cpStore.SaveCheckpoint(context.Background(), session.Session{ID: "s"}, badCP); !errors.Is(err, compaction.ErrInvalidCheckpoint) {
			t.Errorf("SaveCheckpoint(%+v) = %v, want ErrInvalidCheckpoint", badCP, err)
		}
	}
}

func TestCheckpoint_S11_MultiRunAgentReloadAndRecompaction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := session.NewMemory()
	checkpoints := compaction.NewMemoryCheckpointStore()
	wrapped, err := compaction.WrapStore(base, checkpoints)
	if err != nil {
		t.Fatalf("WrapStore: %v", err)
	}

	sess := session.Session{ID: "conv-1", ResourceID: "tenant-a"}
	// Seed 4 historical messages (2 turns).
	if err := wrapped.Append(ctx, sess,
		llm.UserMessage("u0: initial task"),
		llm.AssistantMessage("a0: ack"),
		llm.UserMessage("u1: gather details"),
		llm.AssistantMessage("a1: gathered"),
	); err != nil {
		t.Fatalf("seed Append: %v", err)
	}

	var compactorCalls []agent.CompactionRequest
	inner := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
		compactorCalls = append(compactorCalls, req)
		switch len(compactorCalls) {
		case 1:
			// Run 1 step 0: compact the 5 messages ([u0, a0, u1, a1, u2]) down to summary + newest user turn.
			last := req.Messages[len(req.Messages)-1]
			return agent.CompactionResult{
				Compacted: true,
				Messages: []llm.Message{
					llm.UserMessage("[summary-1: covered u0..a1]"),
					last,
				},
				Usage: llm.Usage{PromptTokens: 11, CompletionTokens: 4, TotalTokens: 15},
			}, nil
		case 2:
			// Run 2 step 0: no compaction triggered; should receive [summary-1, u2, a2, u3].
			return agent.CompactionResult{Compacted: false}, nil
		case 3:
			// Run 3 step 0: re-compact all active messages up to offset M > N.
			last := req.Messages[len(req.Messages)-1]
			return agent.CompactionResult{
				Compacted: true,
				Messages: []llm.Message{
					llm.UserMessage("[summary-2: covered through a3]"),
					last,
				},
				Usage: llm.Usage{PromptTokens: 13, CompletionTokens: 5, TotalTokens: 18},
			}, nil
		default:
			return agent.CompactionResult{Compacted: false}, nil
		}
	})

	compactor, err := wrapped.Compactor(inner)
	if err != nil {
		t.Fatalf("wrapped.Compactor: %v", err)
	}

	model := &cpScriptModel{
		steps: []cpModelStep{
			{response: &llm.Response{
				Message:      llm.AssistantMessage("a2: done run 1"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 20, CompletionTokens: 6, TotalTokens: 26},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("a3: done run 2"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 22, CompletionTokens: 6, TotalTokens: 28},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("a4: done run 3"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 24, CompletionTokens: 6, TotalTokens: 30},
			}},
		},
	}

	a, err := agent.New(agent.Config{
		Name:         "checkpoint-agent",
		Instructions: "stay concise",
		Model:        model,
		Store:        wrapped,
		Compactor:    compactor,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	// Run 1: compacts at offset 5 (4 seeded + u2), then appends a2 (raw len = 6).
	resp1, err := a.Generate(ctx, "u2: start run 1", agent.WithSession(sess.ID, sess.ResourceID))
	if err != nil {
		t.Fatalf("Run 1 Generate: %v", err)
	}
	if resp1.Text != "a2: done run 1" {
		t.Fatalf("Run 1 Text = %q", resp1.Text)
	}

	cp1, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint after Run 1 = (%+v, %v, %v), want ok=true", cp1, ok, err)
	}
	if cp1.Offset != 5 {
		t.Fatalf("cp1.Offset = %d, want 5", cp1.Offset)
	}

	// Underlying raw store must retain every raw message untouched.
	rawAfter1, err := base.Load(ctx, sess)
	if err != nil {
		t.Fatalf("base.Load after Run 1: %v", err)
	}
	if len(rawAfter1) != 6 {
		t.Fatalf("rawAfter1 len = %d, want 6", len(rawAfter1))
	}
	if rawAfter1[0].Text() != "u0: initial task" || rawAfter1[5].Text() != "a2: done run 1" {
		t.Fatalf("rawAfter1 corrupted: %+v", rawAfter1)
	}

	// Wrapped Load materializes [summary-1, u2] + raw[5:] ([a2]).
	loadedAfter1, err := wrapped.Load(ctx, sess)
	if err != nil {
		t.Fatalf("wrapped.Load after Run 1: %v", err)
	}
	wantLoaded1 := []string{"[summary-1: covered u0..a1]", "u2: start run 1", "a2: done run 1"}
	assertMessageTexts(t, "wrapped.Load after Run 1", loadedAfter1, wantLoaded1)

	// Run 2: does NOT re-compact; resumes from [summary-1, u2, a2] + new input u3.
	resp2, err := a.Generate(ctx, "u3: run 2 prompt", agent.WithSession(sess.ID, sess.ResourceID))
	if err != nil {
		t.Fatalf("Run 2 Generate: %v", err)
	}
	if resp2.Text != "a3: done run 2" {
		t.Fatalf("Run 2 Text = %q", resp2.Text)
	}

	// Verify compactor in Run 2 received the materialized checkpoint prefix + new messages, NOT raw u0..a1.
	assertMessageTexts(t, "Run 2 compactor input", compactorCalls[1].Messages, []string{
		"[summary-1: covered u0..a1]",
		"u2: start run 1",
		"a2: done run 1",
		"u3: run 2 prompt",
	})

	// Model in Run 2 saw instructions + materialized transcript.
	calls := model.Calls()
	assertMessageTexts(t, "Run 2 model request", calls[1].Messages, []string{
		"stay concise",
		"[summary-1: covered u0..a1]",
		"u2: start run 1",
		"a2: done run 1",
		"u3: run 2 prompt",
	})

	// Run 2 did not overwrite cp1.
	cpAfter2, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
	if err != nil || !ok || cpAfter2.Offset != 5 {
		t.Fatalf("checkpoint after Run 2 = (%+v, %v, %v), want Offset 5", cpAfter2, ok, err)
	}

	// Run 3: re-compacts at offset 9 (6 from Run 1 + u3, a3 from Run 2 + u4 from Run 3).
	resp3, err := a.Generate(ctx, "u4: run 3 prompt", agent.WithSession(sess.ID, sess.ResourceID))
	if err != nil {
		t.Fatalf("Run 3 Generate: %v", err)
	}
	if resp3.Text != "a4: done run 3" {
		t.Fatalf("Run 3 Text = %q", resp3.Text)
	}

	cpAfter3, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint after Run 3 = (%+v, %v, %v), want ok=true", cpAfter3, ok, err)
	}
	if cpAfter3.Offset != 9 {
		t.Fatalf("cpAfter3.Offset = %d, want 9", cpAfter3.Offset)
	}

	loadedAfter3, err := wrapped.Load(ctx, sess)
	if err != nil {
		t.Fatalf("wrapped.Load after Run 3: %v", err)
	}
	assertMessageTexts(t, "wrapped.Load after Run 3", loadedAfter3, []string{
		"[summary-2: covered through a3]",
		"u4: run 3 prompt",
		"a4: done run 3",
	})

	// Underlying store must still contain every single raw message (10 total: u0..a4) intact.
	rawAfter3, err := base.Load(ctx, sess)
	if err != nil {
		t.Fatalf("base.Load after Run 3: %v", err)
	}
	assertMessageTexts(t, "base.Load after Run 3", rawAfter3, []string{
		"u0: initial task",
		"a0: ack",
		"u1: gather details",
		"a1: gathered",
		"u2: start run 1",
		"a2: done run 1",
		"u3: run 2 prompt",
		"a3: done run 2",
		"u4: run 3 prompt",
		"a4: done run 3",
	})
}

func TestCheckpoint_MidRunToolStepsAndReactiveCompaction(t *testing.T) {
	t.Parallel()

	type args struct {
		Query string `json:"query"`
	}
	lookupTool := tool.MustNew(tool.Config[args, string]{
		ID:          "lookup",
		Description: "looks up info",
		Execute: func(_ context.Context, in args) (string, error) {
			return "result:" + in.Query, nil
		},
	})

	runCase := func(t *testing.T, reactive bool) {
		t.Helper()
		ctx := context.Background()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}

		sess := session.Session{ID: "midrun", ResourceID: "tenant-x"}
		if err := wrapped.Append(ctx, sess,
			llm.UserMessage("old user"),
			llm.AssistantMessage("old assistant"),
		); err != nil {
			t.Fatalf("seed Append: %v", err)
		}

		// Pass wrapped store to NewCheckpointingCompactor to verify automatic unwrapping
		// keeps raw offset accurate even when called outside Store.Compactor.
		win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 1})
		if err != nil {
			t.Fatalf("NewSlidingWindow: %v", err)
		}

		gated := agent.CompactorFunc(func(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if reactive {
				if req.Trigger != agent.CompactionReactive {
					return agent.CompactionResult{Compacted: false}, nil
				}
			} else if req.Step == 0 {
				return agent.CompactionResult{Compacted: false}, nil
			}
			return win.Compact(ctx, req)
		})
		compactor, err := compaction.NewCheckpointingCompactor(wrapped, checkpoints, gated)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}

		steps := []cpModelStep{
			// Step 0: tool call (base grows from 3 to 5 messages after tool run).
			{response: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "lookup", Input: json.RawMessage(`{"query":"go"}`)}),
				),
				FinishReason: llm.FinishReasonTool,
			}},
		}
		if reactive {
			steps = append(steps, cpModelStep{
				err: &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("overflow")},
			})
		}
		steps = append(steps, cpModelStep{
			response: &llm.Response{
				Message:      llm.AssistantMessage("final answer after tool"),
				FinishReason: llm.FinishReasonStop,
			},
		})

		a, err := agent.New(agent.Config{
			Name:      "midrun-agent",
			Model:     &cpScriptModel{steps: steps},
			Tools:     []tool.Tool{lookupTool},
			Store:     wrapped,
			Compactor: compactor,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		resp, err := a.Generate(ctx, "current question", agent.WithSession(sess.ID, sess.ResourceID))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "final answer after tool" {
			t.Fatalf("Text = %q", resp.Text)
		}

		// At step 1 compaction, raw had 5 messages: old user, old assistant, current question, tool call, tool result.
		// Step 1 then appended final answer (raw total = 6).
		cp, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
		if err != nil || !ok {
			t.Fatalf("LoadCheckpoint = (%+v, %v, %v), want ok=true", cp, ok, err)
		}
		if cp.Offset != 5 {
			t.Fatalf("cp.Offset = %d, want 5", cp.Offset)
		}

		raw, err := base.Load(ctx, sess)
		if err != nil {
			t.Fatalf("base.Load: %v", err)
		}
		if len(raw) != 6 {
			t.Fatalf("raw len = %d, want 6", len(raw))
		}

		loaded, err := wrapped.Load(ctx, sess)
		if err != nil {
			t.Fatalf("wrapped.Load: %v", err)
		}
		// Checkpoint replaced old turn with [current question, tool call, tool result], plus raw[5:] ([final answer]).
		if len(loaded) != 4 {
			t.Fatalf("loaded len = %d, want 4", len(loaded))
		}
		if loaded[0].Text() != "current question" || loaded[3].Text() != "final answer after tool" {
			t.Fatalf("unexpected loaded messages: %+v", loaded)
		}
		if err := llm.ValidateTranscript(loaded); err != nil {
			t.Fatalf("ValidateTranscript(loaded): %v", err)
		}
	}

	t.Run("proactive compaction on step 1 after tool batch", func(t *testing.T) {
		t.Parallel()
		runCase(t, false)
	})

	t.Run("reactive compaction on step 1 context overflow", func(t *testing.T) {
		t.Parallel()
		runCase(t, true)
	})
}

func TestCheckpoint_S11_TenantIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := session.NewMemory()
	checkpoints := compaction.NewMemoryCheckpointStore()
	wrapped, err := compaction.WrapStore(base, checkpoints)
	if err != nil {
		t.Fatalf("WrapStore: %v", err)
	}

	const sharedID = "shared-session-id"
	tenantA := session.Session{ID: sharedID, ResourceID: "tenant-a"}
	tenantB := session.Session{ID: sharedID, ResourceID: "tenant-b"}
	tenantEmpty := session.Session{ID: sharedID, ResourceID: ""}

	for _, pair := range []struct {
		sess session.Session
		tag  string
	}{
		{tenantA, "A"},
		{tenantB, "B"},
		{tenantEmpty, "EMPTY"},
	} {
		if err := wrapped.Append(ctx, pair.sess,
			llm.UserMessage(pair.tag+": u0"),
			llm.AssistantMessage(pair.tag+": a0"),
			llm.UserMessage(pair.tag+": u1"),
		); err != nil {
			t.Fatalf("Append %s: %v", pair.tag, err)
		}
	}

	summarizer := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
		tag := strings.Split(req.Messages[0].Text(), ":")[0]
		return agent.CompactionResult{
			Compacted: true,
			Messages: []llm.Message{
				llm.UserMessage("summary for " + tag),
				req.Messages[len(req.Messages)-1],
			},
		}, nil
	})

	compactor, err := wrapped.Compactor(summarizer)
	if err != nil {
		t.Fatalf("Compactor: %v", err)
	}

	// Compact tenant A only.
	if _, err := compactor.Compact(ctx, agent.CompactionRequest{
		Trigger:  agent.CompactionProactive,
		Messages: mustLoad(t, wrapped, tenantA),
		Session:  &tenantA,
	}); err != nil {
		t.Fatalf("Compact tenant A: %v", err)
	}

	// Append post-checkpoint turn to all three sessions.
	if err := wrapped.Append(ctx, tenantA, llm.AssistantMessage("A: a1")); err != nil {
		t.Fatalf("Append A a1: %v", err)
	}
	if err := wrapped.Append(ctx, tenantB, llm.AssistantMessage("B: a1")); err != nil {
		t.Fatalf("Append B a1: %v", err)
	}
	if err := wrapped.Append(ctx, tenantEmpty, llm.AssistantMessage("EMPTY: a1")); err != nil {
		t.Fatalf("Append EMPTY a1: %v", err)
	}

	// Tenant A sees its compacted view; raw base still has 4 messages for A.
	assertMessageTexts(t, "tenant A wrapped", mustLoad(t, wrapped, tenantA), []string{"summary for A", "A: u1", "A: a1"})
	assertMessageTexts(t, "tenant A raw", mustLoad(t, base, tenantA), []string{"A: u0", "A: a0", "A: u1", "A: a1"})

	// Tenant B and empty-resource tenant remain completely uncompacted and isolated.
	assertMessageTexts(t, "tenant B wrapped", mustLoad(t, wrapped, tenantB), []string{"B: u0", "B: a0", "B: u1", "B: a1"})
	assertMessageTexts(t, "tenant EMPTY wrapped", mustLoad(t, wrapped, tenantEmpty), []string{"EMPTY: u0", "EMPTY: a0", "EMPTY: u1", "EMPTY: a1"})

	if _, ok, err := checkpoints.LoadCheckpoint(ctx, tenantB); err != nil || ok {
		t.Fatalf("tenant B checkpoint = (%v, %v), want false/nil", ok, err)
	}
	if _, ok, err := checkpoints.LoadCheckpoint(ctx, tenantEmpty); err != nil || ok {
		t.Fatalf("tenant EMPTY checkpoint = (%v, %v), want false/nil", ok, err)
	}

	// Now compact tenant B with its own summary and verify tenant A is unchanged.
	if _, err := compactor.Compact(ctx, agent.CompactionRequest{
		Trigger:  agent.CompactionProactive,
		Messages: mustLoad(t, wrapped, tenantB),
		Session:  &tenantB,
	}); err != nil {
		t.Fatalf("Compact tenant B: %v", err)
	}
	assertMessageTexts(t, "tenant A still intact", mustLoad(t, wrapped, tenantA), []string{"summary for A", "A: u1", "A: a1"})
	assertMessageTexts(t, "tenant B compacted", mustLoad(t, wrapped, tenantB), []string{"summary for B", "B: a1"})
}

func TestCheckpoint_S11_FailureAndCancellationAtomicity(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sess := session.Session{ID: "atomic-sess", ResourceID: "tenant-1"}
	seedMsgs := []llm.Message{
		llm.UserMessage("u0"),
		llm.AssistantMessage("a0"),
		llm.UserMessage("u1"),
	}
	priorCP := compaction.Checkpoint{
		Offset:   2,
		Messages: []llm.Message{llm.UserMessage("prior-summary")},
	}

	setup := func(t *testing.T) (*session.Memory, *compaction.MemoryCheckpointStore, *compaction.Store) {
		t.Helper()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := wrapped.Append(ctx, sess, seedMsgs...); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := checkpoints.SaveCheckpoint(ctx, sess, priorCP); err != nil {
			t.Fatalf("SaveCheckpoint prior: %v", err)
		}
		return base, checkpoints, wrapped
	}

	assertPriorIntact := func(t *testing.T, checkpoints compaction.CheckpointStore) {
		t.Helper()
		got, ok, err := checkpoints.LoadCheckpoint(context.Background(), sess)
		if err != nil || !ok {
			t.Fatalf("LoadCheckpoint = (%+v, %v, %v), want ok=true", got, ok, err)
		}
		if got.Offset != priorCP.Offset || len(got.Messages) != 1 || got.Messages[0].Text() != "prior-summary" {
			t.Fatalf("prior checkpoint mutated: got %+v, want %+v", got, priorCP)
		}
	}

	t.Run("canceled during inner compaction even if inner returns nil error", func(t *testing.T) {
		t.Parallel()
		base, checkpoints, _ := setup(t)
		reqCtx, cancel := context.WithCancel(context.Background())

		inner := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			cancel()
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("must-not-persist")},
				Usage:     llm.Usage{PromptTokens: 9, CompletionTokens: 3, TotalTokens: 12},
			}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, checkpoints, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}

		res, err := compactor.Compact(reqCtx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Compact err = %v, want context.Canceled", err)
		}
		if res.Usage.TotalTokens != 12 {
			t.Errorf("Usage.TotalTokens = %d, want 12", res.Usage.TotalTokens)
		}
		assertPriorIntact(t, checkpoints)
	})

	t.Run("canceled before Compact", func(t *testing.T) {
		t.Parallel()
		base, checkpoints, _ := setup(t)
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		called := false
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			called = true
			return agent.CompactionResult{Compacted: true, Messages: []llm.Message{llm.UserMessage("x")}}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, checkpoints, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}

		if _, err := compactor.Compact(canceledCtx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Compact err = %v, want context.Canceled", err)
		}
		if called {
			t.Fatal("inner compactor called after context cancellation")
		}
		assertPriorIntact(t, checkpoints)
	})

	t.Run("inner compactor error leaves prior checkpoint untouched", func(t *testing.T) {
		t.Parallel()
		base, checkpoints, _ := setup(t)
		boom := errors.New("summarizer failed")
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("ignored")},
				Usage:     llm.Usage{TotalTokens: 7},
			}, boom
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, checkpoints, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}

		res, err := compactor.Compact(ctx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess})
		if !errors.Is(err, boom) {
			t.Fatalf("Compact err = %v, want %v", err, boom)
		}
		if res.Usage.TotalTokens != 7 {
			t.Errorf("Usage.TotalTokens = %d, want 7", res.Usage.TotalTokens)
		}
		assertPriorIntact(t, checkpoints)
	})

	t.Run("Compacted false does not write checkpoint", func(t *testing.T) {
		t.Parallel()
		base, checkpoints, _ := setup(t)
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: false,
				Messages:  []llm.Message{llm.UserMessage("should-be-ignored")},
				Usage:     llm.Usage{TotalTokens: 4},
			}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, checkpoints, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}

		res, err := compactor.Compact(ctx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess})
		if err != nil {
			t.Fatalf("Compact err = %v", err)
		}
		if res.Compacted || res.Usage.TotalTokens != 4 {
			t.Fatalf("unexpected result: %+v", res)
		}
		assertPriorIntact(t, checkpoints)
	})

	t.Run("invalid compacted transcripts fail closed without saving checkpoint", func(t *testing.T) {
		t.Parallel()

		var typedNilText *llm.TextPart
		invalidCases := []struct {
			name string
			msgs []llm.Message
		}{
			{
				name: "empty messages",
				msgs: nil,
			},
			{
				name: "typed nil part",
				msgs: []llm.Message{{Role: llm.RoleUser, Content: []llm.Part{typedNilText}}},
			},
			{
				name: "orphaned tool result",
				msgs: []llm.Message{
					llm.ToolResultsMessage(llm.ToolResult{CallID: "missing", Name: "read", Content: []llm.Part{llm.NewTextPart("ok")}}),
				},
			},
			{
				name: "unresolved trailing local tool call",
				msgs: []llm.Message{
					llm.UserMessage("hi"),
					llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "read", Input: json.RawMessage(`{}`)})),
				},
			},
		}

		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				base, checkpoints, _ := setup(t)
				inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
					return agent.CompactionResult{
						Compacted: true,
						Messages:  tc.msgs,
						Usage:     llm.Usage{TotalTokens: 5},
					}, nil
				})
				compactor, err := compaction.NewCheckpointingCompactor(base, checkpoints, inner)
				if err != nil {
					t.Fatalf("NewCheckpointingCompactor: %v", err)
				}
				res, err := compactor.Compact(ctx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess})
				if !errors.Is(err, compaction.ErrInvalidCheckpoint) {
					t.Fatalf("Compact err = %v, want ErrInvalidCheckpoint", err)
				}
				if res.Usage.TotalTokens != 5 {
					t.Errorf("Usage.TotalTokens = %d, want 5", res.Usage.TotalTokens)
				}
				assertPriorIntact(t, checkpoints)
			})
		}
	})

	t.Run("SaveCheckpoint error fails closed", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		if err := base.Append(ctx, sess, seedMsgs...); err != nil {
			t.Fatalf("Append: %v", err)
		}
		saveErr := errors.New("disk full")
		cpStore := &stubCheckpointStore{
			saveFn: func(context.Context, session.Session, compaction.Checkpoint) error {
				return saveErr
			},
		}
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("summary")},
				Usage:     llm.Usage{TotalTokens: 6},
			}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, cpStore, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}
		res, err := compactor.Compact(ctx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess})
		if !errors.Is(err, saveErr) {
			t.Fatalf("Compact err = %v, want %v", err, saveErr)
		}
		if res.Usage.TotalTokens != 6 {
			t.Errorf("Usage.TotalTokens = %d, want 6", res.Usage.TotalTokens)
		}
	})

	t.Run("base Load error fails closed before invoking inner", func(t *testing.T) {
		t.Parallel()
		loadErr := errors.New("db unavailable")
		cpStore := compaction.NewMemoryCheckpointStore()
		called := false
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			called = true
			return agent.CompactionResult{Compacted: true, Messages: []llm.Message{llm.UserMessage("x")}}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(failingSessionStore{loadErr: loadErr}, cpStore, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}
		if _, err := compactor.Compact(ctx, agent.CompactionRequest{Messages: seedMsgs, Session: &sess}); !errors.Is(err, loadErr) {
			t.Fatalf("Compact err = %v, want %v", err, loadErr)
		}
		if called {
			t.Fatal("inner compactor called after base.Load failure")
		}
	})
}

func TestCheckpoint_StaleOffsetAndEdgeCases(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sess := session.Session{ID: "edge", ResourceID: "tenant"}

	t.Run("stale checkpoint offset greater than raw length falls back to raw", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := wrapped.Append(ctx, sess, llm.UserMessage("fresh-0"), llm.AssistantMessage("fresh-1")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := checkpoints.SaveCheckpoint(ctx, sess, compaction.Checkpoint{
			Offset:   10,
			Messages: []llm.Message{llm.UserMessage("stale-summary")},
		}); err != nil {
			t.Fatalf("SaveCheckpoint: %v", err)
		}

		got, err := wrapped.Load(ctx, sess)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		assertMessageTexts(t, "stale offset fallback", got, []string{"fresh-0", "fresh-1"})
	})

	t.Run("custom checkpoint store with zero offset or empty messages falls back to raw", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []compaction.Checkpoint{
			{Offset: 0, Messages: []llm.Message{llm.UserMessage("ignored")}},
			{Offset: 1, Messages: nil},
		} {
			base := session.NewMemory()
			if err := base.Append(ctx, sess, llm.UserMessage("raw-0"), llm.AssistantMessage("raw-1")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			cpStore := &stubCheckpointStore{
				loadFn: func(context.Context, session.Session) (compaction.Checkpoint, bool, error) {
					return bad, true, nil
				},
			}
			wrapped, err := compaction.WrapStore(base, cpStore)
			if err != nil {
				t.Fatalf("WrapStore: %v", err)
			}
			got, err := wrapped.Load(ctx, sess)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			assertMessageTexts(t, "bad checkpoint fallback", got, []string{"raw-0", "raw-1"})
		}
	})

	t.Run("falls back to session.FromContext when req.Session is nil", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u0"), llm.AssistantMessage("a0")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("ctx-summary")},
			}, nil
		})
		compactor, err := wrapped.Compactor(inner)
		if err != nil {
			t.Fatalf("Compactor: %v", err)
		}

		ctxWithSess := session.NewContext(ctx, sess)
		if _, err := compactor.Compact(ctxWithSess, agent.CompactionRequest{
			Messages: mustLoad(t, wrapped, sess),
		}); err != nil {
			t.Fatalf("Compact: %v", err)
		}
		assertMessageTexts(t, "ctx session load", mustLoad(t, wrapped, sess), []string{"ctx-summary"})
	})

	t.Run("sessionless Compact delegates without saving checkpoints", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		cpStore := &stubCheckpointStore{}
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("ephemeral")},
			}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, cpStore, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}
		res, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: []llm.Message{llm.UserMessage("a"), llm.AssistantMessage("b")},
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted || len(res.Messages) != 1 || res.Messages[0].Text() != "ephemeral" {
			t.Fatalf("unexpected res: %+v", res)
		}
		if len(cpStore.saved) != 0 {
			t.Fatalf("saved %d checkpoints for sessionless compact, want 0", len(cpStore.saved))
		}
	})

	t.Run("invalid req.Session fails closed and zero raw offset skips saving", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		cpStore := &stubCheckpointStore{}
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("summary")},
			}, nil
		})
		compactor, err := compaction.NewCheckpointingCompactor(base, cpStore, inner)
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor: %v", err)
		}

		badSess := session.Session{ID: ""}
		if _, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: []llm.Message{llm.UserMessage("x")},
			Session:  &badSess,
		}); !errors.Is(err, session.ErrIDRequired) {
			t.Fatalf("Compact with invalid session = %v, want ErrIDRequired", err)
		}

		// Valid session but empty base store (rawOffset == 0): returns compacted without saving offset 0.
		res, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: []llm.Message{llm.UserMessage("x")},
			Session:  &sess,
		})
		if err != nil {
			t.Fatalf("Compact with empty raw store = %v", err)
		}
		if !res.Compacted || len(cpStore.saved) != 0 {
			t.Fatalf("expected compacted=true with 0 checkpoints saved, got res=%+v saved=%d", res, len(cpStore.saved))
		}
	})

	t.Run("truncated base store allows new compaction to replace stale offset", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := checkpoints.SaveCheckpoint(ctx, sess, compaction.Checkpoint{
			Offset:   10,
			Messages: []llm.Message{llm.UserMessage("stale-summary")},
		}); err != nil {
			t.Fatalf("SaveCheckpoint: %v", err)
		}
		if err := wrapped.Append(ctx, sess, llm.UserMessage("fresh-u"), llm.AssistantMessage("fresh-a")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		inner := agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("fresh-summary")},
			}, nil
		})
		compactor, err := wrapped.Compactor(inner)
		if err != nil {
			t.Fatalf("Compactor: %v", err)
		}
		if _, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: mustLoad(t, wrapped, sess),
			Session:  &sess,
		}); err != nil {
			t.Fatalf("Compact: %v", err)
		}
		cp, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
		if err != nil || !ok || cp.Offset != 2 {
			t.Fatalf("LoadCheckpoint = (%+v, %v, %v), want Offset 2", cp, ok, err)
		}
		assertMessageTexts(t, "replaced stale checkpoint", mustLoad(t, wrapped, sess), []string{"fresh-summary"})
	})

	t.Run("overlapping concurrent compaction never regresses checkpoint offset", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u0"), llm.AssistantMessage("a0")); err != nil {
			t.Fatalf("Append initial: %v", err)
		}

		slowStarted := make(chan struct{})
		releaseSlow := make(chan struct{})
		inner := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if len(req.Messages) == 2 {
				close(slowStarted)
				<-releaseSlow
				return agent.CompactionResult{
					Compacted: true,
					Messages:  []llm.Message{llm.UserMessage("stale-summary-2")},
				}, nil
			}
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("newer-summary-4")},
			}, nil
		})
		compactor, err := wrapped.Compactor(inner)
		if err != nil {
			t.Fatalf("Compactor: %v", err)
		}

		slowDone := make(chan error, 1)
		go func() {
			_, err := compactor.Compact(ctx, agent.CompactionRequest{
				Messages: []llm.Message{llm.UserMessage("u0"), llm.AssistantMessage("a0")},
				Session:  &sess,
			})
			slowDone <- err
		}()

		<-slowStarted
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u1"), llm.AssistantMessage("a1")); err != nil {
			t.Fatalf("Append newer: %v", err)
		}
		if _, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: mustLoad(t, wrapped, sess),
			Session:  &sess,
		}); err != nil {
			t.Fatalf("newer Compact: %v", err)
		}
		close(releaseSlow)
		if err := <-slowDone; err != nil {
			t.Fatalf("slow Compact: %v", err)
		}

		cp, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
		if err != nil || !ok || cp.Offset != 4 {
			t.Fatalf("LoadCheckpoint = (%+v, %v, %v), want Offset 4", cp, ok, err)
		}
		assertMessageTexts(t, "kept newer checkpoint", mustLoad(t, wrapped, sess), []string{"newer-summary-4"})
	})

	t.Run("recreated session growing to stale checkpoint offset ignores stale checkpoint via prefix hash", func(t *testing.T) {
		t.Parallel()
		oldBase := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		oldWrapped, err := compaction.WrapStore(oldBase, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore(oldBase): %v", err)
		}
		if err := oldWrapped.Append(ctx, sess, llm.UserMessage("old-u0"), llm.AssistantMessage("old-a0")); err != nil {
			t.Fatalf("Append old: %v", err)
		}
		inner := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("summary:" + req.Messages[0].Text())},
			}, nil
		})
		oldCompactor, err := oldWrapped.Compactor(inner)
		if err != nil {
			t.Fatalf("oldWrapped.Compactor: %v", err)
		}
		if _, err := oldCompactor.Compact(ctx, agent.CompactionRequest{
			Messages: mustLoad(t, oldWrapped, sess),
			Session:  &sess,
		}); err != nil {
			t.Fatalf("Compact old: %v", err)
		}
		cpOld, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
		if err != nil || !ok || cpOld.Offset != 2 || cpOld.PrefixHash == "" {
			t.Fatalf("LoadCheckpoint old = (%+v, %v, %v), want Offset 2 with non-empty PrefixHash", cpOld, ok, err)
		}

		// Simulate raw session deletion/recreation with the same session key and checkpoint store.
		newBase := session.NewMemory()
		newWrapped, err := compaction.WrapStore(newBase, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore(newBase): %v", err)
		}
		if err := newWrapped.Append(ctx, sess, llm.UserMessage("new-u0"), llm.AssistantMessage("new-a0")); err != nil {
			t.Fatalf("Append new: %v", err)
		}

		// Raw length equals cpOld.Offset (2), but prefix hash differs: Load must ignore stale checkpoint.
		assertMessageTexts(t, "recreated session load", mustLoad(t, newWrapped, sess), []string{"new-u0", "new-a0"})

		// A new compaction on the recreated session replaces the stale equal-offset checkpoint.
		newCompactor, err := newWrapped.Compactor(inner)
		if err != nil {
			t.Fatalf("newWrapped.Compactor: %v", err)
		}
		if _, err := newCompactor.Compact(ctx, agent.CompactionRequest{
			Messages: mustLoad(t, newWrapped, sess),
			Session:  &sess,
		}); err != nil {
			t.Fatalf("Compact new: %v", err)
		}
		assertMessageTexts(t, "recreated session compacted", mustLoad(t, newWrapped, sess), []string{"summary:new-u0"})
	})

	t.Run("concurrent append after request formation is preserved and not swallowed by checkpoint", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u0"), llm.AssistantMessage("a0")); err != nil {
			t.Fatalf("Append initial: %v", err)
		}

		// Request formed when raw had [u0, a0].
		reqMsgs := mustLoad(t, wrapped, sess)
		// Another run appends [u1, a1] concurrently before Compact reads raw store.
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u1"), llm.AssistantMessage("a1")); err != nil {
			t.Fatalf("Append concurrent: %v", err)
		}

		inner := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage(fmt.Sprintf("summary-%d", len(req.Messages)))},
			}, nil
		})
		compactor, err := wrapped.Compactor(inner)
		if err != nil {
			t.Fatalf("Compactor: %v", err)
		}
		if _, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: reqMsgs,
			Session:  &sess,
		}); err != nil {
			t.Fatalf("Compact 1: %v", err)
		}

		cp, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
		if err != nil || !ok || cp.Offset != 2 {
			t.Fatalf("LoadCheckpoint 1 = (%+v, %v, %v), want Offset 2", cp, ok, err)
		}
		assertMessageTexts(t, "concurrent messages preserved after first compact", mustLoad(t, wrapped, sess), []string{
			"summary-2", "u1", "a1",
		})

		// Repeat from an existing checkpoint: request sees [summary-2, u1, a1], then concurrent u2 arrives.
		reqMsgs2 := mustLoad(t, wrapped, sess)
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u2")); err != nil {
			t.Fatalf("Append concurrent 2: %v", err)
		}
		if _, err := compactor.Compact(ctx, agent.CompactionRequest{
			Messages: reqMsgs2,
			Session:  &sess,
		}); err != nil {
			t.Fatalf("Compact 2: %v", err)
		}
		cp2, ok, err := checkpoints.LoadCheckpoint(ctx, sess)
		if err != nil || !ok || cp2.Offset != 4 {
			t.Fatalf("LoadCheckpoint 2 = (%+v, %v, %v), want Offset 4", cp2, ok, err)
		}
		assertMessageTexts(t, "concurrent message preserved after re-compact", mustLoad(t, wrapped, sess), []string{
			"summary-3", "u2",
		})
	})

	t.Run("separate compactor instances sharing MemoryCheckpointStore reject stale and equal-offset overwrites", func(t *testing.T) {
		t.Parallel()
		base := session.NewMemory()
		checkpoints := compaction.NewMemoryCheckpointStore()
		wrapped, err := compaction.WrapStore(base, checkpoints)
		if err != nil {
			t.Fatalf("WrapStore: %v", err)
		}
		if err := wrapped.Append(ctx, sess, llm.UserMessage("u0"), llm.AssistantMessage("a0")); err != nil {
			t.Fatalf("Append initial: %v", err)
		}

		slowStarted := make(chan struct{})
		releaseSlow := make(chan struct{})
		compactorA, err := compaction.NewCheckpointingCompactor(base, checkpoints, agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			close(slowStarted)
			<-releaseSlow
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("slow-equal-summary")},
			}, nil
		}))
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor A: %v", err)
		}
		compactorB, err := compaction.NewCheckpointingCompactor(base, checkpoints, agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
			return agent.CompactionResult{
				Compacted: true,
				Messages:  []llm.Message{llm.UserMessage("winner-equal-summary")},
			}, nil
		}))
		if err != nil {
			t.Fatalf("NewCheckpointingCompactor B: %v", err)
		}

		initialMsgs := mustLoad(t, wrapped, sess)
		slowDone := make(chan error, 1)
		go func() {
			_, err := compactorA.Compact(ctx, agent.CompactionRequest{
				Messages: initialMsgs,
				Session:  &sess,
			})
			slowDone <- err
		}()

		<-slowStarted
		if _, err := compactorB.Compact(ctx, agent.CompactionRequest{
			Messages: initialMsgs,
			Session:  &sess,
		}); err != nil {
			t.Fatalf("compactorB.Compact: %v", err)
		}
		close(releaseSlow)
		if err := <-slowDone; err != nil {
			t.Fatalf("compactorA.Compact: %v", err)
		}

		// Equal-offset late finisher must not clobber the already-saved checkpoint.
		assertMessageTexts(t, "equal-offset winner preserved", mustLoad(t, wrapped, sess), []string{"winner-equal-summary"})
	})

	t.Run("Store.Load rejects invalid checkpoint transcript from custom CheckpointStore", func(t *testing.T) {
		t.Parallel()
		var typedNilText *llm.TextPart
		invalidCheckpoints := []struct {
			name string
			msgs []llm.Message
		}{
			{
				name: "typed nil part",
				msgs: []llm.Message{{Role: llm.RoleUser, Content: []llm.Part{typedNilText}}},
			},
			{
				name: "orphaned tool result",
				msgs: []llm.Message{
					llm.ToolResultsMessage(llm.ToolResult{CallID: "missing", Name: "read", Content: []llm.Part{llm.NewTextPart("ok")}}),
				},
			},
			{
				name: "unresolved trailing tool call",
				msgs: []llm.Message{
					llm.UserMessage("hi"),
					llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "read", Input: json.RawMessage(`{}`)})),
				},
			},
		}

		for _, tc := range invalidCheckpoints {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				base := session.NewMemory()
				if err := base.Append(ctx, sess, llm.UserMessage("u0"), llm.AssistantMessage("a0")); err != nil {
					t.Fatalf("Append: %v", err)
				}
				cpStore := &stubCheckpointStore{
					loadFn: func(context.Context, session.Session) (compaction.Checkpoint, bool, error) {
						return compaction.Checkpoint{
							Offset:   2,
							Messages: tc.msgs,
						}, true, nil
					},
				}
				wrapped, err := compaction.WrapStore(base, cpStore)
				if err != nil {
					t.Fatalf("WrapStore: %v", err)
				}
				if _, err := wrapped.Load(ctx, sess); !errors.Is(err, compaction.ErrInvalidCheckpoint) {
					t.Fatalf("Load err = %v, want ErrInvalidCheckpoint", err)
				}
			})
		}
	})
}

func TestCheckpoint_JSONRoundTripAndDeepClone(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	reasoning := llm.NewReasoningPart("thought")
	if err := reasoning.Set("anthropic", map[string]string{"signature": "sig-1"}); err != nil {
		t.Fatalf("reasoning.Set: %v", err)
	}
	call := llm.NewToolCallPart(llm.ToolCall{
		CallID: "call-1",
		Name:   "read",
		Input:  json.RawMessage(`{"path":"go.mod"}`),
	})
	if err := call.Set("openai", map[string]string{"item": "fc-1"}); err != nil {
		t.Fatalf("call.Set: %v", err)
	}
	assistant := llm.AssistantMessageWithParts(reasoning, call)
	assistant.Provider = make(llm.ProviderData)
	if err := assistant.Provider.Set("openai", map[string]string{"resp": "r-1"}); err != nil {
		t.Fatalf("assistant.Provider.Set: %v", err)
	}
	toolRes := llm.ToolResultsMessage(llm.ToolResult{
		CallID:  "call-1",
		Name:    "read",
		Status:  llm.ToolStatusCompleted,
		Content: []llm.Part{llm.NewTextPart("module github.com/ijaidev/gojent")},
	})

	cp := compaction.Checkpoint{
		Offset:     6,
		PrefixHash: "0123456789abcdef",
		Messages: []llm.Message{
			llm.UserMessage("summary of earlier turns"),
			assistant,
			toolRes,
		},
	}

	rawJSON, err := json.Marshal(cp)
	if err != nil {
		t.Fatalf("json.Marshal(Checkpoint): %v", err)
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawJSON, &rawMap); err != nil {
		t.Fatalf("json.Unmarshal rawMap: %v", err)
	}
	if _, ok := rawMap["offset"]; !ok {
		t.Errorf("JSON missing snake_case key \"offset\": %s", rawJSON)
	}
	if _, ok := rawMap["prefix_hash"]; !ok {
		t.Errorf("JSON missing snake_case key \"prefix_hash\": %s", rawJSON)
	}
	if _, ok := rawMap["messages"]; !ok {
		t.Errorf("JSON missing snake_case key \"messages\": %s", rawJSON)
	}
	if len(rawMap) != 3 {
		t.Errorf("unexpected JSON keys in %s", rawJSON)
	}

	var decoded compaction.Checkpoint
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(Checkpoint): %v", err)
	}
	if decoded.Offset != 6 || decoded.PrefixHash != "0123456789abcdef" || len(decoded.Messages) != 3 {
		t.Fatalf("decoded = %+v", decoded)
	}
	if err := llm.ValidateTranscript(decoded.Messages); err != nil {
		t.Fatalf("ValidateTranscript(decoded.Messages): %v", err)
	}

	var sig map[string]string
	decodedReasoning := decoded.Messages[1].Content[0].(*llm.ReasoningPart)
	if err := decodedReasoning.Get("anthropic", &sig); err != nil || sig["signature"] != "sig-1" {
		t.Errorf("decoded reasoning provider = %v, err=%v", sig, err)
	}
	var respMeta map[string]string
	if err := decoded.Messages[1].Provider.Get("openai", &respMeta); err != nil || respMeta["resp"] != "r-1" {
		t.Errorf("decoded message provider = %v, err=%v", respMeta, err)
	}

	// Verify MemoryCheckpointStore deep-clones on both save and load.
	memStore := compaction.NewMemoryCheckpointStore()
	sess := session.Session{ID: "clone-test", ResourceID: "tenant"}
	if err := memStore.SaveCheckpoint(ctx, sess, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	// Mutate caller's checkpoint slice and nested provider bytes after SaveCheckpoint.
	cp.Messages[0] = llm.UserMessage("mutated-after-save")
	call.Input[0] = '['
	assistant.Provider["openai"] = json.RawMessage(`{"resp":"mutated"}`)

	loaded1, ok, err := memStore.LoadCheckpoint(ctx, sess)
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint 1 = (%+v, %v, %v)", loaded1, ok, err)
	}
	if loaded1.Messages[0].Text() != "summary of earlier turns" {
		t.Fatalf("SaveCheckpoint aliased caller slice: %q", loaded1.Messages[0].Text())
	}
	loadedCall := loaded1.Messages[1].Content[1].(*llm.ToolCallPart)
	if string(loadedCall.Input) != `{"path":"go.mod"}` {
		t.Fatalf("SaveCheckpoint aliased ToolCallPart.Input: %s", loadedCall.Input)
	}

	// Mutate loaded1 and verify a second load sees untouched state.
	loaded1.Messages[0] = llm.UserMessage("mutated-after-load")
	loadedCall.Input[0] = '['
	loaded1.Messages[1].Provider["openai"] = json.RawMessage(`{"resp":"mutated2"}`)

	loaded2, ok, err := memStore.LoadCheckpoint(ctx, sess)
	if err != nil || !ok {
		t.Fatalf("LoadCheckpoint 2 = (%+v, %v, %v)", loaded2, ok, err)
	}
	if loaded2.Messages[0].Text() != "summary of earlier turns" {
		t.Fatalf("LoadCheckpoint aliased store state: %q", loaded2.Messages[0].Text())
	}
	if string(loaded2.Messages[1].Provider["openai"]) != `{"resp":"r-1"}` {
		t.Fatalf("LoadCheckpoint aliased ProviderData: %s", loaded2.Messages[1].Provider["openai"])
	}

	// Verify custom JSON-backed CheckpointStore integrates with WrapStore + agent.Agent.
	base := session.NewMemory()
	jsonCP := newJSONCheckpointStore()
	wrapped, err := compaction.WrapStore(base, jsonCP)
	if err != nil {
		t.Fatalf("WrapStore(jsonCP): %v", err)
	}
	if err := wrapped.Append(ctx, sess, llm.UserMessage("old u"), llm.AssistantMessage("old a")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	win, err := compaction.NewSlidingWindow(compaction.SlidingWindowConfig{MaxTurns: 1})
	if err != nil {
		t.Fatalf("NewSlidingWindow: %v", err)
	}
	compactor, err := wrapped.Compactor(win)
	if err != nil {
		t.Fatalf("Compactor: %v", err)
	}
	a, err := agent.New(agent.Config{
		Name:      "json-cp-agent",
		Model:     &cpScriptModel{},
		Store:     wrapped,
		Compactor: compactor,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := a.Generate(ctx, "new u", agent.WithSession(sess.ID, sess.ResourceID)); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertMessageTexts(t, "json checkpoint store load", mustLoad(t, wrapped, sess), []string{"new u", "ok"})
}

func TestCheckpoint_ConcurrentSessionsRaceSafe(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := session.NewMemory()
	checkpoints := compaction.NewMemoryCheckpointStore()
	wrapped, err := compaction.WrapStore(base, checkpoints)
	if err != nil {
		t.Fatalf("WrapStore: %v", err)
	}

	inner := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
		if len(req.Messages) == 0 {
			return agent.CompactionResult{Compacted: false}, nil
		}
		return agent.CompactionResult{
			Compacted: true,
			Messages:  []llm.Message{llm.UserMessage(fmt.Sprintf("summary-%d", len(req.Messages)))},
		}, nil
	})
	compactor, err := wrapped.Compactor(inner)
	if err != nil {
		t.Fatalf("Compactor: %v", err)
	}

	const workers = 8
	const iters = 15

	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			// Share session IDs across pairs of workers to exercise both same-session
			// serialization and cross-tenant parallelism.
			sess := session.Session{
				ID:         fmt.Sprintf("sess-%d", worker%2),
				ResourceID: fmt.Sprintf("tenant-%d", worker%4),
			}
			for i := range iters {
				if err := wrapped.Append(ctx, sess, llm.UserMessage(fmt.Sprintf("w%d-i%d", worker, i))); err != nil {
					errs <- err
					return
				}
				loaded, err := wrapped.Load(ctx, sess)
				if err != nil {
					errs <- err
					return
				}
				if _, err := compactor.Compact(ctx, agent.CompactionRequest{
					Trigger:  agent.CompactionProactive,
					Messages: loaded,
					Session:  &sess,
				}); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent worker error: %v", err)
		}
	}

	for s := range 4 {
		sess := session.Session{
			ID:         fmt.Sprintf("sess-%d", s%2),
			ResourceID: fmt.Sprintf("tenant-%d", s),
		}
		loaded, err := wrapped.Load(ctx, sess)
		if err != nil {
			t.Fatalf("final wrapped.Load(%+v): %v", sess, err)
		}
		if len(loaded) == 0 {
			t.Fatalf("final wrapped.Load(%+v) empty", sess)
		}
		if err := llm.ValidateTranscript(loaded); err != nil {
			t.Fatalf("ValidateTranscript(%+v): %v", sess, err)
		}
		raw, err := base.Load(ctx, sess)
		if err != nil {
			t.Fatalf("final base.Load(%+v): %v", sess, err)
		}
		if len(raw) != 2*iters {
			t.Fatalf("raw len for %+v = %d, want %d", sess, len(raw), 2*iters)
		}
	}
}

func mustLoad(t *testing.T, store session.Store, sess session.Session) []llm.Message {
	t.Helper()
	msgs, err := store.Load(context.Background(), sess)
	if err != nil {
		t.Fatalf("store.Load(%+v): %v", sess, err)
	}
	return msgs
}

func assertMessageTexts(t *testing.T, label string, msgs []llm.Message, want []string) {
	t.Helper()
	if len(msgs) != len(want) {
		gotTexts := make([]string, len(msgs))
		for i := range msgs {
			gotTexts[i] = msgs[i].Text()
		}
		t.Fatalf("%s: len=%d (%v), want %d (%v)", label, len(msgs), gotTexts, len(want), want)
	}
	for i := range want {
		if got := msgs[i].Text(); got != want[i] {
			t.Errorf("%s[%d] = %q, want %q", label, i, got, want[i])
		}
	}
}
