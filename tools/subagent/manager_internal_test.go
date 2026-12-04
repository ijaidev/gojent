package subagent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/llm"
)

type internalFuncModel struct {
	fn func(ctx context.Context, req *llm.Request) (*llm.Response, error)
}

func (m *internalFuncModel) ModelID() string { return "internal-func" }
func (m *internalFuncModel) Info() llm.Info {
	return llm.Info{Provider: "test", Model: "internal-func"}
}
func (m *internalFuncModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	return m.fn(ctx, req)
}
func (m *internalFuncModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	resp, err := m.fn(ctx, req)
	if err != nil {
		return nil, err
	}
	return llm.NewSliceStream(ctx, []llm.StreamEvent{
		llm.MessageStart{ID: "msg-1", Model: m.ModelID()},
		llm.PartStart{Index: 0, Part: llm.NewTextPart(resp.Message.Text())},
		llm.MessageEnd{FinishReason: resp.FinishReason, Usage: resp.Usage},
	}), nil
}

func TestHandleForegroundCancel_BoundToTurnAndRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	turn2Started := make(chan struct{})
	turn2Release := make(chan struct{})
	var callNum atomic.Int32

	m, err := NewManager(ManagerConfig{
		Profiles: []Profile{{
			Name: "worker",
			Model: &internalFuncModel{
				fn: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
					n := callNum.Add(1)
					if n == 1 {
						return &llm.Response{
							Message:      llm.AssistantMessage("turn-1"),
							FinishReason: llm.FinishReasonStop,
						}, nil
					}
					close(turn2Started)
					select {
					case <-turn2Release:
						return &llm.Response{
							Message:      llm.AssistantMessage("turn-2"),
							FinishReason: llm.FinishReasonStop,
						}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = m.Close(ctx) }()

	snap1, err := m.Spawn(ctx, SpawnInput{Profile: "worker", Prompt: "p1"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}

	m.mu.Lock()
	s := m.subagents[snap1.SubagentID]
	staleRunDone := s.runDone
	m.mu.Unlock()
	staleTurn := &queuedTurn{
		done:    make(chan struct{}),
		runDone: staleRunDone,
	}
	close(staleTurn.done)

	// Start turn 2 in the background.
	turn2Ch := make(chan Snapshot, 1)
	turn2ErrCh := make(chan error, 1)
	go func() {
		snap2, sendErr := m.Send(ctx, SendInput{SubagentID: snap1.SubagentID, Prompt: "p2"})
		turn2ErrCh <- sendErr
		turn2Ch <- snap2
	}()

	select {
	case <-turn2Started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for turn 2: %v", ctx.Err())
	}

	// Simulate a late foreground cancel from turn 1 arriving while turn 2 is running;
	// it must NOT cancel turn 2.
	m.handleForegroundCancel(s, staleTurn)

	// Also simulate an unclosed stale turn pointing to the old runDone;
	// because s.runDone != staleRunDone and s.activeTurn != unclosedStale, it must NOT cancel turn 2.
	unclosedStale := &queuedTurn{
		done:    make(chan struct{}),
		runDone: staleRunDone,
	}
	m.handleForegroundCancel(s, unclosedStale)

	close(turn2Release)
	if sendErr := <-turn2ErrCh; sendErr != nil {
		t.Fatalf("turn 2 Send err = %v, want nil (must not be canceled by stale handleForegroundCancel)", sendErr)
	}
	snap2 := <-turn2Ch
	if snap2.Status != StatusCompleted || snap2.Output != "turn-2" {
		t.Fatalf("turn 2 snapshot = %+v, want completed turn-2", snap2)
	}
}
