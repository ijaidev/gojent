package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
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
