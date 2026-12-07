package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
)

func TestAgent_ModelPanicIsContained(t *testing.T) {
	model := &scriptModel{steps: []step{{
		run: func(context.Context, *llm.Request) (*llm.Response, error) {
			panic("model exploded")
		},
	}}}
	a := mustAgent(t, agent.Config{Name: "panic", Model: model})

	resp, err := a.GenerateWith(context.Background(), "go", agent.RunOptions{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if resp != nil {
		t.Errorf("expected no response, got %+v", resp)
	}
	var panicErr *agent.PanicError
	if !errors.As(err, &panicErr) {
		t.Fatalf("err = %T %v, want *agent.PanicError", err, err)
	}
	if !strings.Contains(panicErr.Error(), "model exploded") {
		t.Errorf("panic message = %q", panicErr.Error())
	}
}

func TestAgent_RequestDropsEmptyTextPartsFromInput(t *testing.T) {
	model := &scriptModel{steps: []step{finalText("done")}}
	a := mustAgent(t, agent.Config{Name: "sanitize", Model: model})

	input := llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.Part{llm.NewTextPart(""), llm.NewTextPart("hi")},
	}
	if _, err := a.GenerateMessages(context.Background(), []llm.Message{input}); err != nil {
		t.Fatalf("GenerateMessages: %v", err)
	}

	messages := model.Calls()[0].Messages
	if len(messages) != 1 {
		t.Fatalf("request messages = %+v", messages)
	}
	if len(messages[0].Content) != 1 || messages[0].Text() != "hi" {
		t.Errorf("request content = %+v, want only %q", messages[0].Content, "hi")
	}
}

func TestAgent_NilResponseIsAnError(t *testing.T) {
	model := &scriptModel{steps: []step{{}}}
	a := mustAgent(t, agent.Config{Name: "empty", Model: model})

	if _, err := a.Generate(context.Background(), "go"); !errors.Is(err, agent.ErrResponseRequired) {
		t.Fatalf("err = %v, want ErrResponseRequired", err)
	}
}

func TestAgent_RetriesTransientModelFailures(t *testing.T) {
	model := &scriptModel{steps: []step{
		{err: &llm.Error{Kind: llm.KindRateLimit, RetryAfter: time.Millisecond}},
		finalText("recovered"),
	}}
	a := mustAgent(t, agent.Config{Name: "retry", Model: model})
	opts := agent.RunOptions{Retry: agent.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Millisecond}}

	resp, err := a.GenerateWith(context.Background(), "go", opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if resp.Text != "recovered" || model.CallCount() != 2 {
		t.Errorf("Text = %q, calls = %d", resp.Text, model.CallCount())
	}
}

func TestAgent_DoesNotRetryInvalidRequests(t *testing.T) {
	model := &scriptModel{steps: []step{{err: &llm.Error{Kind: llm.KindInvalid}}}}
	a := mustAgent(t, agent.Config{Name: "invalid", Model: model})
	opts := agent.RunOptions{Retry: agent.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Millisecond}}

	_, err := a.GenerateWith(context.Background(), "go", opts)
	if err == nil || model.CallCount() != 1 {
		t.Fatalf("err = %v, calls = %d; want one non-retried call", err, model.CallCount())
	}
}

type scriptedStream struct {
	events []llm.StreamEvent
	err    error
	index  int
	closed bool
}

func (s *scriptedStream) Recv() (llm.StreamEvent, error) {
	if s.closed {
		return nil, llm.ErrStreamClosed
	}
	if s.index < len(s.events) {
		ev := s.events[s.index]
		s.index++
		return ev, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	return nil, io.EOF
}

func (s *scriptedStream) Close() error {
	s.closed = true
	return nil
}

type scriptedStreamStep struct {
	openErr error
	events  []llm.StreamEvent
	recvErr error
}

type scriptedStreamModel struct {
	mu    sync.Mutex
	steps []scriptedStreamStep
	calls int
}

var (
	_ llm.Model    = (*scriptedStreamModel)(nil)
	_ llm.Streamer = (*scriptedStreamModel)(nil)
)

func (m *scriptedStreamModel) ModelID() string { return "stream-retry" }

func (m *scriptedStreamModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "stream-retry",
		Features: llm.Features{Streaming: true, Tools: true, Reasoning: true},
	}
}

func (m *scriptedStreamModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, fmt.Errorf("Generate should not be called")
}

func (m *scriptedStreamModel) Stream(context.Context, *llm.Request) (llm.Stream, error) {
	m.mu.Lock()
	idx := m.calls
	m.calls++
	if idx >= len(m.steps) {
		m.mu.Unlock()
		return nil, fmt.Errorf("unexpected stream call %d", idx+1)
	}
	step := m.steps[idx]
	m.mu.Unlock()

	if step.openErr != nil {
		return nil, step.openErr
	}
	return &scriptedStream{events: step.events, err: step.recvErr}, nil
}

func (m *scriptedStreamModel) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func TestAgent_MidStreamRetryGuard(t *testing.T) {
	retryErr := &llm.Error{Kind: llm.KindRateLimit, RetryAfter: time.Millisecond}
	retryOpts := func(sink agent.Sink) agent.RunOptions {
		return agent.RunOptions{
			Sink:  sink,
			Retry: agent.RetryPolicy{MaxAttempts: 3, InitialDelay: time.Millisecond},
		}
	}

	summaryPart := llm.NewReasoningPart("")
	summaryPart.Summary = []string{"summary"}

	noRetryCases := []struct {
		name   string
		events []llm.StreamEvent
	}{
		{
			name: "after TextDelta",
			events: []llm.StreamEvent{
				llm.MessageStart{ID: "r1", Model: "stream-retry"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial"},
			},
		},
		{
			name: "after ThinkingDelta",
			events: []llm.StreamEvent{
				llm.MessageStart{ID: "r1", Model: "stream-retry"},
				llm.PartStart{Index: 0, Part: llm.NewReasoningPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeReasoning, Text: "thought"},
			},
		},
		{
			name: "after summary ThinkingDelta from PartStart",
			events: []llm.StreamEvent{
				llm.MessageStart{ID: "r1", Model: "stream-retry"},
				llm.PartStart{Index: 0, Part: summaryPart},
			},
		},
		{
			name: "after refusal TextDelta",
			events: []llm.StreamEvent{
				llm.MessageStart{ID: "r1", Model: "stream-retry"},
				llm.PartStart{Index: 0, Part: llm.NewRefusalPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeRefusal, Text: "cannot"},
			},
		},
		{
			name: "after ToolCallDelta",
			events: []llm.StreamEvent{
				llm.MessageStart{ID: "r1", Model: "stream-retry"},
				llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{})},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeToolCall, Call: &llm.ToolCallDelta{
					CallID: "c1", Name: "echo", InputFragment: `{"value":`,
				}},
			},
		},
	}

	for _, tc := range noRetryCases {
		t.Run("does not retry "+tc.name, func(t *testing.T) {
			model := &scriptedStreamModel{
				steps: []scriptedStreamStep{
					{events: tc.events, recvErr: retryErr},
					{events: []llm.StreamEvent{
						llm.PartStart{Index: 0, Part: llm.NewTextPart("should-not-run")},
						llm.PartEnd{Index: 0},
						llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
					}},
				},
			}
			a := mustAgent(t, agent.Config{Name: "no-midstream-retry", Model: model})
			sink := &eventRecorder{}

			_, err := a.GenerateWith(context.Background(), "go", retryOpts(sink))
			if !errors.Is(err, retryErr) {
				t.Fatalf("err = %v, want %v", err, retryErr)
			}
			if model.CallCount() != 1 {
				t.Fatalf("CallCount = %d, want 1 (must not retry after visible delta)", model.CallCount())
			}
		})
	}

	t.Run("retries mid-stream error before any visible delta after MessageStart", func(t *testing.T) {
		model := &scriptedStreamModel{
			steps: []scriptedStreamStep{
				{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "r1", Model: "stream-retry"},
						llm.ProviderEvent{Provider: "test", Raw: json.RawMessage(`{"ping":true}`)},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
					},
					recvErr: retryErr,
				},
				{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "r2", Model: "stream-retry"},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
						llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "recovered"},
						llm.PartEnd{Index: 0},
						llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
					},
				},
			},
		}
		a := mustAgent(t, agent.Config{Name: "retry-before-delta", Model: model})
		sink := &eventRecorder{}

		resp, err := a.GenerateWith(context.Background(), "go", retryOpts(sink))
		if err != nil {
			t.Fatalf("GenerateWith: %v", err)
		}
		if resp.Text != "recovered" {
			t.Errorf("Text = %q, want recovered", resp.Text)
		}
		if model.CallCount() != 2 {
			t.Errorf("CallCount = %d, want 2", model.CallCount())
		}
	})

	t.Run("retries mid-stream error after deltas when Sink is nil", func(t *testing.T) {
		model := &scriptedStreamModel{
			steps: []scriptedStreamStep{
				{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "r1", Model: "stream-retry"},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
						llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial"},
					},
					recvErr: retryErr,
				},
				{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "r2", Model: "stream-retry"},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
						llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "retried-ok"},
						llm.PartEnd{Index: 0},
						llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
					},
				},
			},
		}
		a := mustAgent(t, agent.Config{Name: "retry-nil-sink", Model: model})

		resp, err := a.GenerateWith(context.Background(), "go", retryOpts(nil))
		if err != nil {
			t.Fatalf("GenerateWith: %v", err)
		}
		if resp.Text != "retried-ok" {
			t.Errorf("Text = %q, want retried-ok", resp.Text)
		}
		if model.CallCount() != 2 {
			t.Errorf("CallCount = %d, want 2 (nil sink observed no deltas)", model.CallCount())
		}
	})

	t.Run("retries error on Stream open", func(t *testing.T) {
		model := &scriptedStreamModel{
			steps: []scriptedStreamStep{
				{openErr: retryErr},
				{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "r2", Model: "stream-retry"},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
						llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "ok"},
						llm.PartEnd{Index: 0},
						llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
					},
				},
			},
		}
		a := mustAgent(t, agent.Config{Name: "retry-open", Model: model})
		sink := &eventRecorder{}

		resp, err := a.GenerateWith(context.Background(), "go", retryOpts(sink))
		if err != nil {
			t.Fatalf("GenerateWith: %v", err)
		}
		if resp.Text != "ok" || model.CallCount() != 2 {
			t.Errorf("Text = %q, calls = %d; want ok, 2", resp.Text, model.CallCount())
		}
	})
}
