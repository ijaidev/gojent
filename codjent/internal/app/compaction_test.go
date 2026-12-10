package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

func TestStartCompactionRejectsOversizedInstructions(t *testing.T) {
	svc, _, _, _ := newTestService(t, AccessFull)
	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	_, err = svc.StartCompaction(
		context.Background(),
		thread.ID,
		strings.Repeat("a", maxMessageContentBytes+1),
	)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("StartCompaction oversized instructions error = %v", err)
	}
}

func TestCompactionTranscriptLimitAccountsForInstructionsAndSmallWindows(t *testing.T) {
	info := llm.Info{Limits: llm.Limits{ContextWindow: 8_000, MaxOutput: 2_000}}
	base := compactionTranscriptLimit(info, 0)
	if base <= 0 {
		t.Fatalf("base transcript limit = %d", base)
	}
	withInstructions := compactionTranscriptLimit(info, 4_000)
	if withInstructions >= base {
		t.Fatalf("limit with instructions = %d, want less than %d", withInstructions, base)
	}
	oversized := compactionTranscriptLimit(info, 20_000)
	if oversized != 0 {
		t.Fatalf("limit with oversized instructions = %d, want 0", oversized)
	}

	tiny := compactionTranscriptLimit(
		llm.Info{Limits: llm.Limits{ContextWindow: 1_000, MaxOutput: 500}},
		0,
	)
	if tiny <= 0 || tiny >= base {
		t.Fatalf("small-window limit = %d, want between 1 and %d", tiny, base)
	}
	if unknown := compactionTranscriptLimit(llm.Info{}, 0); unknown <= 0 {
		t.Fatalf("unknown-window limit = %d", unknown)
	}
}

func TestCompactionKeepsThreadReservedUntilRelease(t *testing.T) {
	svc, store, _, _ := newTestService(t, AccessFull, scriptedStep{text: "summary"}, scriptedStep{text: "next"})
	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := store.AppendMessages(context.Background(), &Message{
		ID:        newID("msg"),
		ThreadID:  thread.ID,
		Payload:   llm.UserMessage("prior context"),
		CreatedAt: nowUTC(),
	}); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	comp, err := svc.StartCompaction(context.Background(), thread.ID, "")
	if err != nil {
		t.Fatalf("StartCompaction: %v", err)
	}
	if _, err := comp.Run(nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := svc.StartMessage(context.Background(), thread.ID, "pipelined"); !errors.Is(err, ErrThreadBusy) {
		t.Fatalf("StartMessage before Release error = %v, want ErrThreadBusy", err)
	}

	comp.Release()
	if _, err := svc.StartMessage(context.Background(), thread.ID, "after release"); err != nil {
		t.Fatalf("StartMessage after Release: %v", err)
	}
}

// cancelingModelSource blocks model construction until its context ends.
type cancelingModelSource struct{}

func (cancelingModelSource) List() []provider.Info {
	return []provider.Info{{
		ID:           "test",
		Name:         "Test",
		DefaultModel: "test-model",
		Models:       []provider.ModelInfo{{ID: "test-model", Name: "Test Model"}},
	}}
}

func (cancelingModelSource) NewModel(ctx context.Context, _, _ string) (llm.Model, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCompactionCanceledDuringModelCreation(t *testing.T) {
	store := newFakeStore()
	svc, err := New(Config{
		Store:             store,
		Models:            cancelingModelSource{},
		Workspace:         t.TempDir(),
		DefaultProvider:   "test",
		DefaultModel:      "test-model",
		DefaultAccessMode: AccessFull,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	thread, err := svc.CreateThread(context.Background(), CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := store.AppendMessages(context.Background(), &Message{
		ID:        newID("msg"),
		ThreadID:  thread.ID,
		Payload:   llm.UserMessage("prior context"),
		CreatedAt: nowUTC(),
	}); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	comp, err := svc.StartCompaction(ctx, thread.ID, "")
	if err != nil {
		t.Fatalf("StartCompaction: %v", err)
	}
	cancel()
	if _, err := comp.Run(nil); !errors.Is(err, ErrCompactionCanceled) {
		t.Fatalf("Run after model-creation cancellation = %v, want ErrCompactionCanceled", err)
	}
	comp.Release()
}

func TestCompactionRejectsZeroBudgetAndIncompleteResponse(t *testing.T) {
	info := llm.Info{Limits: llm.Limits{ContextWindow: 8_000, MaxOutput: 2_000}}
	if _, err := compactionRequest(nil, strings.Repeat("a", 20_000), info); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("compactionRequest zero budget error = %v, want ErrInvalidInput", err)
	}

	if err := validateCompactionResponse(&llm.Response{
		Message:      llm.AssistantMessage("partial"),
		FinishReason: llm.FinishReasonLength,
	}); err == nil {
		t.Fatal("validateCompactionResponse accepted FinishReasonLength")
	}

	var emitted streamedText
	if got := emitted.delta(0, 0, "ha", false); got != "ha" {
		t.Fatalf("first delta = %q, want ha", got)
	}
	if got := emitted.delta(0, 0, "ha", false); got != "ha" {
		t.Fatalf("second identical incremental delta = %q, want ha", got)
	}
	if got := emitted.delta(0, 0, "haha", true); got != "" {
		t.Fatalf("duplicate cumulative replace = %q, want empty", got)
	}
}

type autoCompactModel struct {
	mu            sync.Mutex
	contextWindow int
	streamSteps   []func(context.Context, *llm.Request) (llm.Stream, error)
	generateSteps []func(context.Context, *llm.Request) (*llm.Response, error)
	streamReqs    []*llm.Request
	generateReqs  []*llm.Request
}

func (m *autoCompactModel) ModelID() string { return "compact-model" }

func (m *autoCompactModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "compact-model",
		Features: llm.Features{Streaming: true, Tools: true},
		Limits:   llm.Limits{ContextWindow: m.contextWindow, MaxOutput: 512},
	}
}

func (m *autoCompactModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	m.mu.Lock()
	idx := len(m.generateReqs)
	m.generateReqs = append(m.generateReqs, req.Clone())
	var fn func(context.Context, *llm.Request) (*llm.Response, error)
	if idx < len(m.generateSteps) {
		fn = m.generateSteps[idx]
	}
	m.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("unexpected Generate call #%d", idx)
	}
	return fn(ctx, req)
}

func (m *autoCompactModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	m.mu.Lock()
	idx := len(m.streamReqs)
	m.streamReqs = append(m.streamReqs, req.Clone())
	var fn func(context.Context, *llm.Request) (llm.Stream, error)
	if idx < len(m.streamSteps) {
		fn = m.streamSteps[idx]
	}
	m.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("unexpected Stream call #%d", idx)
	}
	return fn(ctx, req)
}

func (m *autoCompactModel) streamRequests() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*llm.Request, len(m.streamReqs))
	copy(out, m.streamReqs)
	return out
}

type staticModelSource struct {
	model llm.Model
}

func (s staticModelSource) List() []provider.Info {
	return []provider.Info{{
		ID:           "test",
		Name:         "Test",
		DefaultModel: "compact-model",
		Models:       []provider.ModelInfo{{ID: "compact-model", Name: "Compact Model"}},
	}}
}

func (s staticModelSource) NewModel(context.Context, string, string) (llm.Model, error) {
	return s.model, nil
}

func makeTextStream(ctx context.Context, text string, usage llm.Usage) llm.Stream {
	return llm.NewSliceStream(ctx, []llm.StreamEvent{
		llm.MessageStart{Model: "compact-model"},
		llm.PartStart{Index: 0, Part: llm.NewTextPart(text)},
		llm.PartEnd{Index: 0},
		llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop, Usage: usage},
	})
}

func makeToolCallStream(ctx context.Context, call llm.ToolCall, usage llm.Usage) llm.Stream {
	return llm.NewSliceStream(ctx, []llm.StreamEvent{
		llm.MessageStart{Model: "compact-model"},
		llm.PartStart{Index: 0, Part: llm.NewToolCallPart(call)},
		llm.PartEnd{Index: 0},
		llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonTool, Usage: usage},
	})
}

func waitForRunEvents(t *testing.T, svc *Service, runID string) []Event {
	t.Helper()
	backlog, live, cancel, err := svc.Subscribe(runID, 0)
	if err != nil {
		t.Fatalf("Subscribe(%q): %v", runID, err)
	}
	defer cancel()

	events := append([]Event(nil), backlog...)
	for _, ev := range events {
		if ev.Type == EventRunCompleted || ev.Type == EventRunFailed || ev.Type == EventRunCanceled {
			return events
		}
	}
	for ev := range live {
		events = append(events, ev)
		if ev.Type == EventRunCompleted || ev.Type == EventRunFailed || ev.Type == EventRunCanceled {
			return events
		}
	}
	return events
}

func TestAutoCompactionProactiveReactiveCheckpointsAndKillSwitch(t *testing.T) {
	ctx := context.Background()

	t.Run("proactive tool pruning and summarization persist checkpoint without mutating raw history", func(t *testing.T) {
		workspace := t.TempDir()
		bigFile := filepath.Join(workspace, "big.txt")
		if err := os.WriteFile(bigFile, []byte(strings.Repeat("payload-line\n", 400)), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		store := newFakeStore()
		checkpoints := compaction.NewMemoryCheckpointStore()
		model := &autoCompactModel{
			contextWindow: 1200,
			streamSteps: []func(context.Context, *llm.Request) (llm.Stream, error){
				// Run 1, step 0: call read_file on big.txt (below 80% watermark).
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return makeToolCallStream(ctx, llm.ToolCall{
						CallID: "call-big-1",
						Name:   "read_file",
						Input:  json.RawMessage(`{"path":"big.txt"}`),
					}, llm.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30}), nil
				},
				// Run 1, step 1: after reading big.txt, finish run 1.
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return makeTextStream(ctx, "read big.txt", llm.Usage{PromptTokens: 100, CompletionTokens: 15, TotalTokens: 115}), nil
				},
				// Run 2, step 0: proactive compaction prunes old big.txt tool output + summarizes if needed.
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return makeTextStream(ctx, "answered run 2", llm.Usage{PromptTokens: 40, CompletionTokens: 10, TotalTokens: 50}), nil
				},
				// Run 3, step 0: loads saved checkpoint directly without re-compacting.
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return makeTextStream(ctx, "answered run 3", llm.Usage{PromptTokens: 45, CompletionTokens: 10, TotalTokens: 55}), nil
				},
			},
			generateSteps: []func(context.Context, *llm.Request) (*llm.Response, error){
				func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					return &llm.Response{
						Message:      llm.AssistantMessage("Summary: read big.txt earlier."),
						FinishReason: llm.FinishReasonStop,
						Usage:        llm.Usage{PromptTokens: 25, CompletionTokens: 12, TotalTokens: 37},
					}, nil
				},
			},
		}

		svc, err := New(Config{
			Store:             store,
			Checkpoints:       checkpoints,
			Models:            staticModelSource{model: model},
			Workspace:         workspace,
			DefaultProvider:   "test",
			DefaultModel:      "compact-model",
			DefaultAccessMode: AccessFull,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = svc.Close(context.Background()) })

		thread, err := svc.CreateThread(ctx, CreateThreadInput{})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}

		// Run 1: produces [user1, tool_call, large tool_result, assistant1].
		run1, err := svc.StartMessage(ctx, thread.ID, "inspect big.txt")
		if err != nil {
			t.Fatalf("StartMessage 1: %v", err)
		}
		ev1 := waitForRunEvents(t, svc, run1.ID)
		if ev1[len(ev1)-1].Type != EventRunCompleted {
			t.Fatalf("run 1 terminal event = %+v", ev1[len(ev1)-1])
		}

		// Run 2: older turn contains bulky tool output crossing the 80% watermark of 1200 tokens.
		run2, err := svc.StartMessage(ctx, thread.ID, "continue with next task")
		if err != nil {
			t.Fatalf("StartMessage 2: %v", err)
		}
		ev2 := waitForRunEvents(t, svc, run2.ID)
		if ev2[len(ev2)-1].Type != EventRunCompleted {
			t.Fatalf("run 2 terminal event = %+v", ev2[len(ev2)-1])
		}

		var compStatuses []string
		for _, ev := range ev2 {
			if ev.Type == EventCompaction {
				compStatuses = append(compStatuses, ev.Data.(CompactionEvent).Status)
			}
		}
		if len(compStatuses) != 2 || compStatuses[0] != "in_progress" || compStatuses[1] != "completed" {
			t.Fatalf("run 2 compaction statuses = %v, want [in_progress completed]", compStatuses)
		}

		// Verify checkpoint was saved non-destructively and raw store kept all 6 messages intact.
		cp, ok, err := checkpoints.LoadCheckpoint(ctx, session.Session{ID: thread.ID})
		if err != nil || !ok || cp.Offset != 5 || cp.PrefixHash == "" {
			t.Fatalf("LoadCheckpoint after run 2 = (%+v, %v, %v), want Offset=5 with PrefixHash", cp, ok, err)
		}
		rawAfter2, err := store.ListMessages(ctx, thread.ID)
		if err != nil || len(rawAfter2) != 6 {
			t.Fatalf("raw messages after run 2 = (%d, %v), want 6", len(rawAfter2), err)
		}
		if !strings.Contains(rawAfter2[2].Payload.ToolResults()[0].Text(), "payload-line") {
			t.Fatalf("raw tool output was mutated: %q", rawAfter2[2].Payload.ToolResults()[0].Text())
		}

		// Run 3: materializes saved checkpoint + [assistant2, user3] cleanly without triggering compaction.
		run3, err := svc.StartMessage(ctx, thread.ID, "follow up on run 3")
		if err != nil {
			t.Fatalf("StartMessage 3: %v", err)
		}
		ev3 := waitForRunEvents(t, svc, run3.ID)
		if ev3[len(ev3)-1].Type != EventRunCompleted {
			t.Fatalf("run 3 terminal event = %+v", ev3[len(ev3)-1])
		}
		for _, ev := range ev3 {
			if ev.Type == EventCompaction {
				t.Fatalf("unexpected compaction event on run 3: %+v", ev.Data)
			}
		}
		req3 := model.streamRequests()[3]
		for _, msg := range req3.Messages {
			if strings.Contains(msg.Text(), "payload-line") {
				t.Fatalf("run 3 received uncompacted raw tool payload: %q", msg.Text())
			}
		}

		// Stale/prefix-mismatched checkpoint falls back cleanly to raw history.
		if err := checkpoints.SaveCheckpoint(ctx, session.Session{ID: thread.ID}, compaction.Checkpoint{
			Offset:     5,
			PrefixHash: "mismatched-hash",
			Messages:   []llm.Message{llm.UserMessage("stale-summary")},
		}); err != nil {
			t.Fatalf("SaveCheckpoint stale: %v", err)
		}
		rawMsgs, _ := store.ListMessages(ctx, thread.ID)
		mat, err := svc.materializeMessages(ctx, thread.ID, messagesToLLM(rawMsgs))
		if err != nil {
			t.Fatalf("materializeMessages stale: %v", err)
		}
		if len(mat) != len(rawMsgs) {
			t.Fatalf("stale checkpoint fallback len = %d, want raw len %d", len(mat), len(rawMsgs))
		}
	})

	t.Run("reactive overflow recovers once, rolls compaction usage into run usage, and respects DisableAutoCompact", func(t *testing.T) {
		runOverflowCase := func(t *testing.T, disableAuto bool) ([]Event, []*llm.Request, *compaction.MemoryCheckpointStore, *fakeStore, string) {
			t.Helper()
			store := newFakeStore()
			checkpoints := compaction.NewMemoryCheckpointStore()
			model := &autoCompactModel{
				contextWindow: 100_000,
				streamSteps: []func(context.Context, *llm.Request) (llm.Stream, error){
					func(_ context.Context, _ *llm.Request) (llm.Stream, error) {
						return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("prompt too long")}
					},
					func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
						return makeTextStream(ctx, "recovered after overflow", llm.Usage{PromptTokens: 30, CompletionTokens: 10, TotalTokens: 40}), nil
					},
				},
				generateSteps: []func(context.Context, *llm.Request) (*llm.Response, error){
					func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
						return &llm.Response{
							Message:      llm.AssistantMessage("Condensed older turns."),
							FinishReason: llm.FinishReasonStop,
							Usage:        llm.Usage{PromptTokens: 15, CompletionTokens: 10, TotalTokens: 25},
						}, nil
					},
				},
			}
			svc, err := New(Config{
				Store:              store,
				Checkpoints:        checkpoints,
				Models:             staticModelSource{model: model},
				Workspace:          t.TempDir(),
				DefaultProvider:    "test",
				DefaultModel:       "compact-model",
				DefaultAccessMode:  AccessFull,
				DisableAutoCompact: disableAuto,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = svc.Close(context.Background()) })

			thread, err := svc.CreateThread(ctx, CreateThreadInput{})
			if err != nil {
				t.Fatalf("CreateThread: %v", err)
			}
			if err := store.AppendMessages(ctx,
				&Message{ID: newID("msg"), ThreadID: thread.ID, Payload: llm.UserMessage("old turn user"), CreatedAt: nowUTC()},
				&Message{ID: newID("msg"), ThreadID: thread.ID, Payload: llm.AssistantMessage("old turn assistant"), CreatedAt: nowUTC()},
			); err != nil {
				t.Fatalf("AppendMessages: %v", err)
			}

			r, err := svc.StartMessage(ctx, thread.ID, "new prompt triggering overflow")
			if err != nil {
				t.Fatalf("StartMessage: %v", err)
			}
			return waitForRunEvents(t, svc, r.ID), model.streamRequests(), checkpoints, store, thread.ID
		}

		// Enabled (default): recovers via reactive compaction, rolls usage (25 + 40 = 65), persists checkpoint.
		events, reqs, checkpoints, store, threadID := runOverflowCase(t, false)
		last := events[len(events)-1]
		if last.Type != EventRunCompleted {
			t.Fatalf("reactive run terminal event = %+v", last)
		}
		completed := last.Data.(RunCompletedEvent)
		if completed.Usage.TotalTokens != 65 {
			t.Fatalf("RunCompletedEvent.Usage.TotalTokens = %d, want 65 (25 compaction + 40 retry)", completed.Usage.TotalTokens)
		}
		if len(reqs) != 2 {
			t.Fatalf("stream calls = %d, want 2", len(reqs))
		}
		if !strings.Contains(reqs[1].Messages[1].Text(), "Condensed older turns.") {
			t.Fatalf("retry request missing summary: %+v", reqs[1].Messages)
		}
		cp, ok, err := checkpoints.LoadCheckpoint(ctx, session.Session{ID: threadID})
		if err != nil || !ok || cp.Offset != 3 {
			t.Fatalf("LoadCheckpoint after reactive recovery = (%+v, %v, %v), want Offset=3", cp, ok, err)
		}
		if raw, _ := store.ListMessages(ctx, threadID); len(raw) != 4 {
			t.Fatalf("raw messages = %d, want 4 untouched", len(raw))
		}

		// Disabled kill-switch: fails immediately without compacting; explicit /compact still works.
		disabledEvents, disabledReqs, disabledCP, disabledStore, disabledThreadID := runOverflowCase(t, true)
		if disabledEvents[len(disabledEvents)-1].Type != EventRunFailed {
			t.Fatalf("disabled auto-compact terminal event = %+v, want EventRunFailed", disabledEvents[len(disabledEvents)-1])
		}
		if len(disabledReqs) != 1 {
			t.Fatalf("disabled auto-compact stream calls = %d, want 1", len(disabledReqs))
		}
		if _, ok, _ := disabledCP.LoadCheckpoint(ctx, session.Session{ID: disabledThreadID}); ok {
			t.Fatal("disabled auto-compact saved an unexpected checkpoint")
		}
		if raw, _ := disabledStore.ListMessages(ctx, disabledThreadID); len(raw) != 3 {
			t.Fatalf("raw messages = %d, want 3", len(raw))
		}
	})

	t.Run("interrupted run after mid-run compaction never writes pending checkpoint", func(t *testing.T) {
		store := newFakeStore()
		checkpoints := compaction.NewMemoryCheckpointStore()
		model := &autoCompactModel{
			contextWindow: 100_000,
			streamSteps: []func(context.Context, *llm.Request) (llm.Stream, error){
				// Step 0 attempt 1: overflow triggers reactive compaction.
				func(_ context.Context, _ *llm.Request) (llm.Stream, error) {
					return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("overflow")}
				},
				// Step 0 attempt 2: calls read_file to advance to step 1.
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return makeToolCallStream(ctx, llm.ToolCall{
						CallID: "call-1",
						Name:   "list_files",
						Input:  json.RawMessage(`{}`),
					}, llm.Usage{TotalTokens: 10}), nil
				},
				// Step 1: fails hard so the run ends interrupted.
				func(_ context.Context, _ *llm.Request) (llm.Stream, error) {
					return nil, errors.New("upstream 500")
				},
			},
			generateSteps: []func(context.Context, *llm.Request) (*llm.Response, error){
				func(_ context.Context, _ *llm.Request) (*llm.Response, error) {
					return &llm.Response{
						Message:      llm.AssistantMessage("Mid-run summary"),
						FinishReason: llm.FinishReasonStop,
					}, nil
				},
			},
		}

		svc, err := New(Config{
			Store:             store,
			Checkpoints:       checkpoints,
			Models:            staticModelSource{model: model},
			Workspace:         t.TempDir(),
			DefaultProvider:   "test",
			DefaultModel:      "compact-model",
			DefaultAccessMode: AccessFull,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = svc.Close(context.Background()) })

		thread, err := svc.CreateThread(ctx, CreateThreadInput{})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		if err := store.AppendMessages(ctx,
			&Message{ID: newID("msg"), ThreadID: thread.ID, Payload: llm.UserMessage("old u"), CreatedAt: nowUTC()},
			&Message{ID: newID("msg"), ThreadID: thread.ID, Payload: llm.AssistantMessage("old a"), CreatedAt: nowUTC()},
		); err != nil {
			t.Fatalf("AppendMessages: %v", err)
		}

		r, err := svc.StartMessage(ctx, thread.ID, "trigger mid-run failure")
		if err != nil {
			t.Fatalf("StartMessage: %v", err)
		}
		events := waitForRunEvents(t, svc, r.ID)
		if events[len(events)-1].Type != EventRunFailed {
			t.Fatalf("terminal event = %+v, want EventRunFailed", events[len(events)-1])
		}
		if _, ok, err := checkpoints.LoadCheckpoint(ctx, session.Session{ID: thread.ID}); err != nil || ok {
			t.Fatalf("interrupted run wrote checkpoint = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("manual /compact and auto-compaction propagate session in model context for dynamic headers", func(t *testing.T) {
		store := newFakeStore()
		checkpoints := compaction.NewMemoryCheckpointStore()
		var compactSessionID, autoSessionID string
		model := &autoCompactModel{
			contextWindow: 100_000,
			streamSteps: []func(context.Context, *llm.Request) (llm.Stream, error){
				// Manual /compact streams through model.Stream and must see session.FromContext(ctx).
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					sess, ok := session.FromContext(ctx)
					if !ok || sess.ID == "" {
						return nil, errors.New("provider: dynamic headers require a session in the run context")
					}
					compactSessionID = sess.ID
					return makeTextStream(ctx, "Manual summary with session context.", llm.Usage{TotalTokens: 10}), nil
				},
				// Auto-compaction reactive trigger: overflow first, then recovered turn.
				func(_ context.Context, _ *llm.Request) (llm.Stream, error) {
					return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("overflow")}
				},
				func(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
					return makeTextStream(ctx, "Recovered turn.", llm.Usage{TotalTokens: 10}), nil
				},
			},
			generateSteps: []func(context.Context, *llm.Request) (*llm.Response, error){
				func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
					sess, ok := session.FromContext(ctx)
					if !ok || sess.ID == "" {
						return nil, errors.New("provider: dynamic headers require a session in the run context")
					}
					autoSessionID = sess.ID
					return &llm.Response{
						Message:      llm.AssistantMessage("Auto summary with session context."),
						FinishReason: llm.FinishReasonStop,
					}, nil
				},
			},
		}

		svc, err := New(Config{
			Store:             store,
			Checkpoints:       checkpoints,
			Models:            staticModelSource{model: model},
			Workspace:         t.TempDir(),
			DefaultProvider:   "test",
			DefaultModel:      "compact-model",
			DefaultAccessMode: AccessFull,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = svc.Close(context.Background()) })

		thread, err := svc.CreateThread(ctx, CreateThreadInput{})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		if err := store.AppendMessages(ctx,
			&Message{ID: newID("msg"), ThreadID: thread.ID, Payload: llm.UserMessage("u1"), CreatedAt: nowUTC()},
			&Message{ID: newID("msg"), ThreadID: thread.ID, Payload: llm.AssistantMessage("a1"), CreatedAt: nowUTC()},
		); err != nil {
			t.Fatalf("AppendMessages: %v", err)
		}

		comp, err := svc.StartCompaction(ctx, thread.ID, "")
		if err != nil {
			t.Fatalf("StartCompaction: %v", err)
		}
		if _, err := comp.Run(nil); err != nil {
			t.Fatalf("comp.Run: %v", err)
		}
		comp.Release()
		if compactSessionID != thread.ID {
			t.Fatalf("/compact session ID = %q, want %q", compactSessionID, thread.ID)
		}

		r, err := svc.StartMessage(ctx, thread.ID, "next prompt")
		if err != nil {
			t.Fatalf("StartMessage: %v", err)
		}
		events := waitForRunEvents(t, svc, r.ID)
		if events[len(events)-1].Type != EventRunCompleted {
			t.Fatalf("auto-compaction run terminal event = %+v", events[len(events)-1])
		}
		if autoSessionID != thread.ID {
			t.Fatalf("auto-compaction summarizer session ID = %q, want %q", autoSessionID, thread.ID)
		}
	})
}
