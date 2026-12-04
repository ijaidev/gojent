package agent_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

// bareTool lets tests construct specs that a validated constructor would
// normally reject, such as an empty name.
type bareTool struct {
	name string
}

var _ tool.Tool = bareTool{}

func (t bareTool) Spec() tool.Spec {
	return tool.Spec{Name: t.name}
}

func (t bareTool) Execute(context.Context, tool.Call) (tool.Result, error) {
	return tool.Result{}, nil
}

func TestNew_RejectsInvalidTools(t *testing.T) {
	model := &scriptModel{}

	tests := []struct {
		name    string
		tools   []tool.Tool
		wantErr error
	}{
		{
			name:    "nil tool",
			tools:   []tool.Tool{nil},
			wantErr: agent.ErrToolNil,
		},
		{
			name:    "empty name",
			tools:   []tool.Tool{bareTool{}},
			wantErr: agent.ErrToolNameRequired,
		},
		{
			name:    "duplicate name",
			tools:   []tool.Tool{bareTool{name: "echo"}, bareTool{name: "echo"}},
			wantErr: agent.ErrDuplicateTool,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := agent.New(agent.Config{
				Name:  "test",
				Model: model,
				Tools: tc.tools,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("agent.New err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestGenerateWith_RejectsInvalidTools(t *testing.T) {
	tests := []struct {
		name    string
		tools   []tool.Tool
		wantErr error
	}{
		{
			name:    "nil tool",
			tools:   []tool.Tool{nil},
			wantErr: agent.ErrToolNil,
		},
		{
			name:    "empty name",
			tools:   []tool.Tool{bareTool{}},
			wantErr: agent.ErrToolNameRequired,
		},
		{
			name:    "duplicate name",
			tools:   []tool.Tool{bareTool{name: "echo"}, bareTool{name: "echo"}},
			wantErr: agent.ErrDuplicateTool,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := &scriptModel{steps: []step{finalText("unused")}}
			a := mustAgent(t, agent.Config{Name: "test", Model: model})

			_, err := a.Generate(context.Background(), "go", agent.WithTools(tc.tools...))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Generate err = %v, want %v", err, tc.wantErr)
			}
			if model.CallCount() != 0 {
				t.Errorf("model calls = %d, want 0", model.CallCount())
			}
		})
	}
}

func TestGenerateWith_RunToolReplacesAgentTool(t *testing.T) {
	model := &scriptModel{steps: []step{finalText("ok")}}
	echo := newEchoTool(t, "echo", nil)
	replacement := bareTool{name: "echo"}
	a := mustAgent(t, agent.Config{Name: "test", Model: model, Tools: []tool.Tool{echo}})

	if _, err := a.Generate(context.Background(), "go", agent.WithTools(replacement)); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	definitions := model.Calls()[0].Tools
	if len(definitions) != 1 || definitions[0].Name != "echo" {
		t.Fatalf("tool definitions = %+v, want one echo", definitions)
	}
}

type concurrentModel struct {
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	overlapOnce sync.Once
	overlap     chan struct{}
}

func (*concurrentModel) ModelID() string { return "concurrent" }

func (*concurrentModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "concurrent",
		Features: llm.Features{Tools: true},
	}
}

func (m *concurrentModel) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	active := m.inFlight.Add(1)
	defer m.inFlight.Add(-1)
	for {
		prev := m.maxInFlight.Load()
		if active <= prev || m.maxInFlight.CompareAndSwap(prev, active) {
			break
		}
	}
	if active >= 2 {
		m.overlapOnce.Do(func() { close(m.overlap) })
	}
	select {
	case <-m.overlap:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	last := req.Messages[len(req.Messages)-1]
	return &llm.Response{
		Message:      llm.AssistantMessage("reply:" + last.Text()),
		FinishReason: llm.FinishReasonStop,
	}, nil
}

func TestAgent_ConcurrentRuns(t *testing.T) {
	t.Parallel()

	model := &concurrentModel{overlap: make(chan struct{})}
	a := mustAgent(t, agent.Config{
		Name:         "shared",
		Instructions: "immutable",
		Model:        model,
		Tools:        []tool.Tool{newEchoTool(t, "echo", nil)},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			store := session.NewMemory()
			sess := session.Session{
				ID:         fmt.Sprintf("sess-%d", id),
				ResourceID: fmt.Sprintf("tenant-%d", id),
			}
			prompt := fmt.Sprintf("hello-%d", id)
			want := "reply:" + prompt

			runOpts := agent.RunOptions{
				Session: &sess,
				Store:   store,
				Budget:  agent.Budget{MaxSteps: 2},
			}

			if id%2 == 0 {
				res, err := a.GenerateWith(ctx, prompt, runOpts)
				if err != nil {
					errs <- fmt.Errorf("worker %d GenerateWith: %w", id, err)
					return
				}
				if res.Text != want {
					errs <- fmt.Errorf("worker %d GenerateWith text = %q, want %q", id, res.Text, want)
					return
				}
			} else {
				run, err := a.StreamWith(ctx, prompt, runOpts)
				if err != nil {
					errs <- fmt.Errorf("worker %d StreamWith: %w", id, err)
					return
				}
				for range run.Events() {
				}
				res, err := run.Wait(ctx)
				if err != nil {
					errs <- fmt.Errorf("worker %d StreamWith wait: %w", id, err)
					return
				}
				if res.Text != want {
					errs <- fmt.Errorf("worker %d StreamWith text = %q, want %q", id, res.Text, want)
					return
				}
			}

			msgs, err := store.Load(ctx, sess)
			if err != nil {
				errs <- fmt.Errorf("worker %d Load: %w", id, err)
				return
			}
			if len(msgs) != 2 {
				errs <- fmt.Errorf("worker %d stored messages = %d, want 2", id, len(msgs))
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := model.maxInFlight.Load(); got < 2 {
		t.Fatalf("max concurrent model calls = %d, want >= 2", got)
	}
}
