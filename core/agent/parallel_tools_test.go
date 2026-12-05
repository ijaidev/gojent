package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

func TestAgent_MaxParallelToolsOptions(t *testing.T) {
	a := mustAgent(t, agent.Config{
		Name:             "parallel",
		Model:            &scriptModel{},
		MaxParallelTools: 3,
	})
	if got := a.ApplyAgentOptions(agent.RunOptions{}); got.MaxParallelTools != 3 {
		t.Fatalf("inherited MaxParallelTools = %d, want 3", got.MaxParallelTools)
	}
	if got := a.ApplyAgentOptions(agent.RunOptions{MaxParallelTools: 1}); got.MaxParallelTools != 1 {
		t.Fatalf("overridden MaxParallelTools = %d, want 1", got.MaxParallelTools)
	}

	var resolved agent.RunOptions
	agent.WithMaxParallelTools(5)(&resolved)
	if resolved.MaxParallelTools != 5 {
		t.Fatalf("WithMaxParallelTools(5) = %d, want 5", resolved.MaxParallelTools)
	}
}

func TestAgent_ParallelToolsOverlapAndPreserveOrder(t *testing.T) {
	entered := make(chan string, 2)
	releaseBoth := make(chan struct{})
	releaseFirst := make(chan struct{})

	slow := tool.MustNew(tool.Config[echoInput, string]{
		ID: "slow",
		Execute: func(ctx context.Context, in echoInput) (string, error) {
			entered <- in.Value
			select {
			case <-releaseBoth:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			// Force "first" to finish AFTER "second" to verify result ordering.
			if in.Value == "first" {
				select {
				case <-releaseFirst:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "out:" + in.Value, nil
		},
	})

	model := &scriptModel{steps: []step{
		toolCallStep(
			llm.ToolCall{CallID: "c1", Name: "slow", Input: json.RawMessage(`{"value":"first"}`)},
			llm.ToolCall{CallID: "c2", Name: "slow", Input: json.RawMessage(`{"value":"second"}`)},
		),
		finalText("done"),
	}}
	a := mustAgent(t, agent.Config{Name: "par", Model: model, Tools: []tool.Tool{slow}})
	store := &recordingStore{}

	// Unsynchronized sink validates sinkMu serialization under -race.
	var observed []agent.Event
	unsyncSink := agent.SinkFunc(func(ev agent.Event) {
		observed = append(observed, ev)
		if end, ok := ev.(agent.ToolEnd); ok && end.Call.ID == "c2" {
			close(releaseFirst)
		}
	})

	type runOut struct {
		resp *agent.Response
		err  error
	}
	done := make(chan runOut, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	go func() {
		resp, err := a.GenerateWith(ctx, "go", agent.RunOptions{
			Store:   store,
			Session: &session.Session{ID: "s"},
			Sink:    unsyncSink,
		})
		done <- runOut{resp: resp, err: err}
	}()

	seen := make([]string, 0, 2)
	for range 2 {
		select {
		case v := <-entered:
			seen = append(seen, v)
		case <-ctx.Done():
			t.Fatal("timed out waiting for both parallel tools to enter concurrently")
		}
	}
	close(releaseBoth)

	out := <-done
	if out.err != nil {
		t.Fatalf("GenerateWith: %v", out.err)
	}
	if out.resp.Text != "done" || out.resp.Steps != 2 || out.resp.RunID == "" {
		t.Fatalf("unexpected response: %+v", out.resp)
	}
	if len(seen) != 2 {
		t.Fatalf("entered = %v, want 2 concurrent calls", seen)
	}

	messages := store.Messages()
	results := messages[2].ToolResults()
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	if results[0].CallID != "c1" || results[0].Text() != "out:first" {
		t.Errorf("result[0] = %+v, want c1/out:first", results[0])
	}
	if results[1].CallID != "c2" || results[1].Text() != "out:second" {
		t.Errorf("result[1] = %+v, want c2/out:second", results[1])
	}
	if len(observed) == 0 {
		t.Fatal("expected events in unsyncSink")
	}
	assertNoDanglingToolCalls(t, messages)
}

func TestAgent_MaxParallelToolsBoundsConcurrencyAndSequentialFallback(t *testing.T) {
	runBounded := func(limit int) (maxConcurrent int32, order []string) {
		var inFlight atomic.Int32
		var maxSeen atomic.Int32
		var mu sync.Mutex
		entered := make(chan struct{}, 4)
		gate := make(chan struct{})

		work := tool.MustNew(tool.Config[echoInput, string]{
			ID: "work",
			Execute: func(ctx context.Context, in echoInput) (string, error) {
				cur := inFlight.Add(1)
				defer inFlight.Add(-1)
				for {
					prev := maxSeen.Load()
					if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
						break
					}
				}
				mu.Lock()
				order = append(order, in.Value)
				mu.Unlock()
				if limit != 1 {
					entered <- struct{}{}
					select {
					case <-gate:
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				return in.Value, nil
			},
		})

		model := &scriptModel{steps: []step{
			toolCallStep(
				llm.ToolCall{CallID: "1", Name: "work", Input: json.RawMessage(`{"value":"a"}`)},
				llm.ToolCall{CallID: "2", Name: "work", Input: json.RawMessage(`{"value":"b"}`)},
				llm.ToolCall{CallID: "3", Name: "work", Input: json.RawMessage(`{"value":"c"}`)},
				llm.ToolCall{CallID: "4", Name: "work", Input: json.RawMessage(`{"value":"d"}`)},
			),
			finalText("ok"),
		}}
		a := mustAgent(t, agent.Config{Name: "bounded", Model: model, Tools: []tool.Tool{work}})

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := a.Generate(ctx, "go", agent.WithMaxParallelTools(limit))
			errCh <- err
		}()

		if limit != 1 {
			expectedWave := limit
			if expectedWave <= 0 {
				expectedWave = 4
			}
			for range expectedWave {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatalf("limit=%d: timed out waiting for initial wave", limit)
				}
			}
			if limit > 0 {
				// Ensure no extra tool snuck past the semaphore while limit are held.
				select {
				case <-entered:
					t.Fatalf("limit=%d: more than %d tools entered concurrently", limit, limit)
				default:
				}
			}
			close(gate)
		}

		if err := <-errCh; err != nil {
			t.Fatalf("Generate(limit=%d): %v", limit, err)
		}
		return maxSeen.Load(), order
	}

	if maxSeen, _ := runBounded(2); maxSeen != 2 {
		t.Errorf("limit=2 max concurrent = %d, want 2", maxSeen)
	}
	if maxSeen, order := runBounded(1); maxSeen != 1 || !slices.Equal(order, []string{"a", "b", "c", "d"}) {
		t.Errorf("limit=1 max=%d order=%v, want max=1 order=[a b c d]", maxSeen, order)
	}
	if maxSeen, _ := runBounded(-3); maxSeen < 2 {
		t.Errorf("negative limit should fall back to DefaultMaxParallelTools, got max=%d", maxSeen)
	}
}

func TestAgent_SequentialToolActsAsBarrier(t *testing.T) {
	var mu sync.Mutex
	var events []string
	record := func(label string) {
		mu.Lock()
		events = append(events, label)
		mu.Unlock()
	}

	batch1Entered := make(chan struct{}, 2)
	batch1Release := make(chan struct{})
	batch2Entered := make(chan struct{}, 2)
	batch2Release := make(chan struct{})

	parTool := tool.MustNew(tool.Config[echoInput, string]{
		ID:            "par",
		ExecutionMode: tool.ExecutionParallel,
		Execute: func(ctx context.Context, in echoInput) (string, error) {
			record("start:" + in.Value)
			switch in.Value {
			case "p1", "p2":
				batch1Entered <- struct{}{}
				select {
				case <-batch1Release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			case "p3", "p4":
				batch2Entered <- struct{}{}
				select {
				case <-batch2Release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			record("end:" + in.Value)
			return in.Value, nil
		},
	})

	seqTool := tool.MustNew(tool.Config[echoInput, string]{
		ID:            "seq",
		ExecutionMode: tool.ExecutionSequential,
		Execute: func(_ context.Context, in echoInput) (string, error) {
			record("start:" + in.Value)
			record("end:" + in.Value)
			return in.Value, nil
		},
	})

	model := &scriptModel{steps: []step{
		toolCallStep(
			llm.ToolCall{CallID: "1", Name: "par", Input: json.RawMessage(`{"value":"p1"}`)},
			llm.ToolCall{CallID: "2", Name: "par", Input: json.RawMessage(`{"value":"p2"}`)},
			llm.ToolCall{CallID: "3", Name: "seq", Input: json.RawMessage(`{"value":"s"}`)},
			llm.ToolCall{CallID: "4", Name: "par", Input: json.RawMessage(`{"value":"p3"}`)},
			llm.ToolCall{CallID: "5", Name: "par", Input: json.RawMessage(`{"value":"p4"}`)},
		),
		finalText("done"),
	}}
	a := mustAgent(t, agent.Config{Name: "barrier", Model: model, Tools: []tool.Tool{parTool, seqTool}})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	respCh := make(chan *agent.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := a.Generate(ctx, "go")
		respCh <- resp
		errCh <- err
	}()

	for range 2 {
		select {
		case <-batch1Entered:
		case <-ctx.Done():
			t.Fatal("batch 1 did not overlap")
		}
	}
	close(batch1Release)

	for range 2 {
		select {
		case <-batch2Entered:
		case <-ctx.Done():
			t.Fatal("batch 2 did not overlap")
		}
	}
	close(batch2Release)

	if err := <-errCh; err != nil {
		t.Fatalf("Generate: %v", err)
	}
	resp := <-respCh
	results := resp.Messages[len(resp.Messages)-2].ToolResults()
	if len(results) != 5 {
		t.Fatalf("results = %d, want 5", len(results))
	}
	for i, want := range []string{"p1", "p2", "s", "p3", "p4"} {
		if results[i].Text() != want {
			t.Errorf("result[%d] = %q, want %q", i, results[i].Text(), want)
		}
	}

	seqStart := slices.Index(events, "start:s")
	seqEnd := slices.Index(events, "end:s")
	if seqStart == -1 || seqEnd != seqStart+1 {
		t.Fatalf("sequential barrier was interleaved: %v", events)
	}
	for _, before := range []string{"end:p1", "end:p2"} {
		if idx := slices.Index(events, before); idx == -1 || idx > seqStart {
			t.Fatalf("%s did not complete before barrier: %v", before, events)
		}
	}
	for _, after := range []string{"start:p3", "start:p4"} {
		if idx := slices.Index(events, after); idx == -1 || idx < seqEnd {
			t.Fatalf("%s started before barrier completed: %v", after, events)
		}
	}
}

func TestAgent_ParallelBatchCancelsSiblingsAndPairsEventsOnFatalPolicy(t *testing.T) {
	siblingStarted := make(chan struct{})
	siblingCanceled := make(chan struct{})
	barrierRan := atomic.Bool{}

	slow := tool.MustNew(tool.Config[struct{}, string]{
		ID: "slow",
		Execute: func(ctx context.Context, _ struct{}) (string, error) {
			close(siblingStarted)
			<-ctx.Done()
			close(siblingCanceled)
			return "", ctx.Err()
		},
	})
	killer := tool.MustNew(tool.Config[struct{}, string]{
		ID: "killer",
		Execute: func(context.Context, struct{}) (string, error) {
			return "unreachable", nil
		},
	})
	barrier := tool.MustNew(tool.Config[struct{}, string]{
		ID:            "barrier",
		ExecutionMode: tool.ExecutionSequential,
		Execute: func(context.Context, struct{}) (string, error) {
			barrierRan.Store(true)
			return "should not run", nil
		},
	})

	model := &scriptModel{steps: []step{
		toolCallStep(
			llm.ToolCall{CallID: "c1", Name: "slow", Input: json.RawMessage(`{}`)},
			llm.ToolCall{CallID: "c2", Name: "killer", Input: json.RawMessage(`{}`)},
			llm.ToolCall{CallID: "c3", Name: "barrier", Input: json.RawMessage(`{}`)},
		),
	}}
	a := mustAgent(t, agent.Config{Name: "fatal", Model: model, Tools: []tool.Tool{slow, killer, barrier}})

	policy := agent.Hooks{
		OnBeforeTool: func(ctx context.Context, req *agent.ToolRequest) (agent.Decision, error) {
			if req.Call.Name == "killer" {
				select {
				case <-siblingStarted:
				case <-ctx.Done():
					return agent.Deny, ctx.Err()
				}
				return agent.Terminate, nil
			}
			return agent.Allow, nil
		},
	}
	sink := &eventRecorder{}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err := a.Generate(ctx, "go", agent.WithPolicy(policy), agent.WithSink(sink))
	if !errors.Is(err, agent.ErrTerminated) {
		t.Fatalf("err = %v, want ErrTerminated", err)
	}
	select {
	case <-siblingCanceled:
	case <-ctx.Done():
		t.Fatal("in-flight sibling was not canceled")
	}
	if barrierRan.Load() {
		t.Fatal("following sequential barrier ran after fatal error")
	}

	starts := map[string]int{}
	ends := map[string]int{}
	for _, ev := range sink.Events() {
		switch typed := ev.(type) {
		case agent.ToolStart:
			starts[typed.Call.ID]++
		case agent.ToolEnd:
			ends[typed.Call.ID]++
		}
	}
	if len(starts) == 0 {
		t.Fatal("expected ToolStart events")
	}
	for id, count := range starts {
		if ends[id] != count {
			t.Errorf("call %s has %d starts and %d ends", id, count, ends[id])
		}
	}
}

func TestAgent_ParallelBatchReturnsEarliestFatalErrorInCallOrder(t *testing.T) {
	firstErr := errors.New("first fatal")
	secondErr := errors.New("second fatal")

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	unlockFirst := func() {
		releaseOnce.Do(func() {
			close(releaseFirst)
		})
	}
	t.Cleanup(unlockFirst)

	tTool := tool.MustNew(tool.Config[echoInput, string]{
		ID: "fail",
		Execute: func(ctx context.Context, in echoInput) (string, error) {
			if in.Value == "first" {
				enterOnce.Do(func() { close(firstEntered) })
				<-releaseFirst
			} else {
				select {
				case <-firstEntered:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return in.Value, nil
		},
	})

	model := &scriptModel{steps: []step{
		toolCallStep(
			llm.ToolCall{CallID: "c1", Name: "fail", Input: json.RawMessage(`{"value":"first"}`)},
			llm.ToolCall{CallID: "c2", Name: "fail", Input: json.RawMessage(`{"value":"second"}`)},
		),
	}}

	policy := afterToolFuncPolicy{
		afterTool: func(_ context.Context, res *agent.ToolResult) error {
			if res.Call.ID == "c2" {
				unlockFirst()
				return secondErr
			}
			return firstErr
		},
	}

	a := mustAgent(t, agent.Config{Name: "order", Model: model, Tools: []tool.Tool{tTool}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := a.Generate(ctx, "go", agent.WithPolicy(policy))
	if !errors.Is(err, firstErr) {
		t.Fatalf("err = %v, want firstErr (%v)", err, firstErr)
	}
}

type afterToolFuncPolicy struct {
	afterTool func(context.Context, *agent.ToolResult) error
}

func (afterToolFuncPolicy) BeforeModel(context.Context, *agent.ModelRequest) error { return nil }
func (afterToolFuncPolicy) AfterModel(context.Context, *agent.ModelResult) error   { return nil }
func (afterToolFuncPolicy) BeforeTool(context.Context, *agent.ToolRequest) (agent.Decision, error) {
	return agent.Allow, nil
}
func (p afterToolFuncPolicy) AfterTool(ctx context.Context, res *agent.ToolResult) error {
	return p.afterTool(ctx, res)
}

func TestAgent_ParallelToolsAtomicBudgetEnforcement(t *testing.T) {
	var executed atomic.Int32
	echo := tool.MustNew(tool.Config[echoInput, string]{
		ID: "echo",
		Execute: func(_ context.Context, in echoInput) (string, error) {
			executed.Add(1)
			return in.Value, nil
		},
	})
	model := &scriptModel{steps: []step{
		toolCallStep(
			llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{"value":"1"}`)},
			llm.ToolCall{CallID: "c2", Name: "echo", Input: json.RawMessage(`{"value":"2"}`)},
			llm.ToolCall{CallID: "c3", Name: "echo", Input: json.RawMessage(`{"value":"3"}`)},
		),
		finalText("never"),
	}}
	a := mustAgent(t, agent.Config{Name: "budget", Model: model, Tools: []tool.Tool{echo}})

	resp, err := a.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxToolCalls: 2}))
	if !errors.Is(err, agent.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if executed.Load() != 2 {
		t.Fatalf("executed = %d, want 2", executed.Load())
	}
	results := resp.Messages[len(resp.Messages)-1].ToolResults()
	if len(results) != 3 {
		t.Fatalf("results = %d, want 3", len(results))
	}
}
