package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

type traceKey string

const (
	traceKeyOuter traceKey = "outer"
	traceKeyRun   traceKey = "run"
	traceKeyModel traceKey = "model"
	traceKeyTool  traceKey = "tool"
)

type traceRecord struct {
	mu      sync.Mutex
	events  []string
	runs    []recordedRunTrace
	models  []recordedModelTrace
	tools   []recordedToolTrace
	onModel func(step, attempt int)
}

type recordedRunTrace struct {
	start      agent.RunTraceStart
	end        agent.RunTraceEnd
	parentTool any
	ended      bool
}

type recordedModelTrace struct {
	start agent.ModelTraceStart
	end   agent.ModelTraceEnd
	ended bool
}

type recordedToolTrace struct {
	start agent.ToolTraceStart
	end   agent.ToolTraceEnd
	ended bool
}

func newTraceRecord() *traceRecord {
	return &traceRecord{}
}

func (tr *traceRecord) StartRun(ctx context.Context, info agent.RunTraceStart) (traceCtx context.Context, end func(agent.RunTraceEnd)) {
	tr.mu.Lock()
	idx := len(tr.runs)
	tr.runs = append(tr.runs, recordedRunTrace{start: info, parentTool: ctx.Value(traceKeyTool)})
	tr.events = append(tr.events, "startRun:"+info.Agent)
	tr.mu.Unlock()

	runCtx := context.WithValue(ctx, traceKeyRun, info.RunID)
	return runCtx, func(end agent.RunTraceEnd) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.runs[idx].end = end
		tr.runs[idx].ended = true
		tr.events = append(tr.events, "endRun:"+info.Agent)
	}
}

func (tr *traceRecord) StartModel(ctx context.Context, info agent.ModelTraceStart) (traceCtx context.Context, end func(agent.ModelTraceEnd)) {
	tr.mu.Lock()
	idx := len(tr.models)
	tr.models = append(tr.models, recordedModelTrace{start: info})
	tr.events = append(tr.events, "startModel")
	cb := tr.onModel
	tr.mu.Unlock()
	if cb != nil {
		cb(info.Step, info.Attempt)
	}

	modelCtx := context.WithValue(ctx, traceKeyModel, info.Attempt)
	return modelCtx, func(end agent.ModelTraceEnd) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.models[idx].end = end
		tr.models[idx].ended = true
		tr.events = append(tr.events, "endModel")
	}
}

func (tr *traceRecord) StartTool(ctx context.Context, info agent.ToolTraceStart) (traceCtx context.Context, end func(agent.ToolTraceEnd)) {
	tr.mu.Lock()
	idx := len(tr.tools)
	tr.tools = append(tr.tools, recordedToolTrace{start: info})
	tr.events = append(tr.events, "startTool:"+info.Call.Name)
	tr.mu.Unlock()

	toolCtx := context.WithValue(ctx, traceKeyTool, info.Call.ID)
	return toolCtx, func(end agent.ToolTraceEnd) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.tools[idx].end = end
		tr.tools[idx].ended = true
		tr.events = append(tr.events, "endTool:"+info.Call.Name)
	}
}

func (tr *traceRecord) Events() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.events)
}

func (tr *traceRecord) Runs() []recordedRunTrace {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.runs)
}

func (tr *traceRecord) Models() []recordedModelTrace {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.models)
}

func (tr *traceRecord) Tools() []recordedToolTrace {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.tools)
}

type contextStore struct {
	recordingStore
	mu         sync.Mutex
	loadRun    []any
	appendRun  []any
	loadSess   []string
	appendSess []string
}

func (s *contextStore) Load(ctx context.Context, sess session.Session) ([]llm.Message, error) {
	s.mu.Lock()
	s.loadRun = append(s.loadRun, ctx.Value(traceKeyRun))
	if sc, ok := session.FromContext(ctx); ok {
		s.loadSess = append(s.loadSess, sc.ID)
	}
	s.mu.Unlock()
	return s.recordingStore.Load(ctx, sess)
}

func (s *contextStore) Append(ctx context.Context, sess session.Session, messages ...llm.Message) error {
	s.mu.Lock()
	s.appendRun = append(s.appendRun, ctx.Value(traceKeyRun))
	if sc, ok := session.FromContext(ctx); ok {
		s.appendSess = append(s.appendSess, sc.ID)
	}
	s.mu.Unlock()
	return s.recordingStore.Append(ctx, sess, messages...)
}

func TestTracer_GenerateAndStreamPropagationAndOrder(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "Generate"
		if streaming {
			name = "Stream"
		}
		t.Run(name, func(t *testing.T) {
			tracer := newTraceRecord()
			store := &contextStore{}

			var sawToolCtx struct {
				outer any
				run   any
				tool  any
				call  string
			}
			pingTool := tool.MustNew(tool.Config[echoInput, string]{
				ID:          "ping",
				Description: "Ping tool",
				Execute: func(ctx context.Context, in echoInput) (string, error) {
					sawToolCtx.outer = ctx.Value(traceKeyOuter)
					sawToolCtx.run = ctx.Value(traceKeyRun)
					sawToolCtx.tool = ctx.Value(traceKeyTool)
					sawToolCtx.call, _ = agent.CallIDFromContext(ctx)
					return "pong:" + in.Value, nil
				},
			})

			var sawModelCtx []struct {
				outer any
				run   any
				model any
			}

			var model llm.Model
			if !streaming {
				model = &scriptModel{steps: []step{
					{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
						sawModelCtx = append(sawModelCtx, struct {
							outer any
							run   any
							model any
						}{ctx.Value(traceKeyOuter), ctx.Value(traceKeyRun), ctx.Value(traceKeyModel)})
						return toolCallStep(llm.ToolCall{CallID: "c1", Name: "ping", Input: json.RawMessage(`{"value":"hi"}`)}).response, nil
					}},
					{run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
						sawModelCtx = append(sawModelCtx, struct {
							outer any
							run   any
							model any
						}{ctx.Value(traceKeyOuter), ctx.Value(traceKeyRun), ctx.Value(traceKeyModel)})
						return finalText("done").response, nil
					}},
				}}
			} else {
				model = &hookedStreamModel{
					onStream: func(ctx context.Context, _ *llm.Request, callIdx int) llm.Stream {
						sawModelCtx = append(sawModelCtx, struct {
							outer any
							run   any
							model any
						}{ctx.Value(traceKeyOuter), ctx.Value(traceKeyRun), ctx.Value(traceKeyModel)})
						if callIdx == 0 {
							return llm.NewSliceStream(ctx, []llm.StreamEvent{
								llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "ping", Input: json.RawMessage(`{"value":"hi"}`)})},
								llm.PartEnd{Index: 0},
								llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonTool, Usage: llm.Usage{TotalTokens: 10}},
							})
						}
						return llm.NewSliceStream(ctx, []llm.StreamEvent{
							llm.PartStart{Index: 0, Part: llm.NewTextPart("done")},
							llm.PartEnd{Index: 0},
							llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop, Usage: llm.Usage{TotalTokens: 5}},
						})
					},
				}
			}

			a := mustAgent(t, agent.Config{
				Name:         "worker",
				Description:  "handles ping",
				Instructions: "be concise",
				Model:        model,
				Tools:        []tool.Tool{pingTool},
				Store:        store,
			})

			ctx := context.WithValue(context.Background(), traceKeyOuter, "root")
			opts := []agent.Option{
				agent.WithSession("sess-1", "res-1"),
				agent.WithTracer(tracer),
			}

			var resp *agent.Response
			var err error
			if !streaming {
				resp, err = a.Generate(ctx, "hello", opts...)
			} else {
				var run *agent.Run
				run, err = a.Stream(ctx, "hello", opts...)
				if err != nil {
					t.Fatalf("Stream: %v", err)
				}
				for range run.Events() {
				}
				resp, err = run.Wait(context.Background())
			}
			if err != nil {
				t.Fatalf("run failed: %v", err)
			}
			if resp.Text != "done" {
				t.Fatalf("resp.Text = %q, want done", resp.Text)
			}

			wantEvents := []string{
				"startRun:worker",
				"startModel", "endModel",
				"startTool:ping", "endTool:ping",
				"startModel", "endModel",
				"endRun:worker",
			}
			if got := tracer.Events(); !slices.Equal(got, wantEvents) {
				t.Fatalf("events = %v, want %v", got, wantEvents)
			}

			runs := tracer.Runs()
			if len(runs) != 1 || !runs[0].ended {
				t.Fatalf("runs = %+v, want 1 ended run", runs)
			}
			rs := runs[0].start
			if rs.RunID != resp.RunID || rs.Agent != "worker" || rs.Description != "handles ping" || rs.Instructions != "be concise" {
				t.Errorf("unexpected RunTraceStart metadata: %+v", rs)
			}
			if rs.Model != model.ModelID() || rs.Provider != "test" {
				t.Errorf("RunTraceStart model/provider = %q/%q, want %q/test", rs.Model, rs.Provider, model.ModelID())
			}
			if rs.Session == nil || rs.Session.ID != "sess-1" || rs.Session.ResourceID != "res-1" {
				t.Errorf("RunTraceStart session = %+v", rs.Session)
			}
			if len(rs.Input) != 1 || rs.Input[0].Text() != "hello" {
				t.Errorf("RunTraceStart input = %+v", rs.Input)
			}
			if rs.StartedAt.IsZero() {
				t.Error("RunTraceStart.StartedAt is zero")
			}
			if runs[0].end.Err != nil || runs[0].end.Response == nil || runs[0].end.Response == resp || !reflect.DeepEqual(runs[0].end.Response, resp) {
				t.Errorf("RunTraceEnd = %+v, want defensive copy equal to resp with nil err", runs[0].end)
			}

			if len(store.loadRun) != 1 || store.loadRun[0] != resp.RunID {
				t.Errorf("store.Load run ctx = %v, want [%q]", store.loadRun, resp.RunID)
			}
			if len(store.appendRun) < 3 {
				t.Errorf("store.Append calls = %d (%v), want at least 3 (input, tool batch, final)", len(store.appendRun), store.appendRun)
			}
			for i, gotRun := range store.appendRun {
				if gotRun != resp.RunID {
					t.Errorf("store.Append[%d] run ctx = %q, want %q", i, gotRun, resp.RunID)
				}
			}

			if len(sawModelCtx) != 2 {
				t.Fatalf("model calls = %d, want 2", len(sawModelCtx))
			}
			for i, mc := range sawModelCtx {
				if mc.outer != "root" || mc.run != resp.RunID || mc.model != 1 {
					t.Errorf("model call %d ctx = %+v", i, mc)
				}
			}

			if sawToolCtx.outer != "root" || sawToolCtx.run != resp.RunID || sawToolCtx.tool != "c1" || sawToolCtx.call != "c1" {
				t.Errorf("tool ctx = %+v", sawToolCtx)
			}

			models := tracer.Models()
			if len(models) != 2 {
				t.Fatalf("model traces = %d, want 2", len(models))
			}
			if models[0].start.Streaming != streaming {
				t.Errorf("Streaming = %v, want %v", models[0].start.Streaming, streaming)
			}
			if streaming {
				if models[0].end.FirstTokenAt.IsZero() || models[1].end.FirstTokenAt.IsZero() {
					t.Errorf("expected non-zero FirstTokenAt for streaming models: %+v", models)
				}
			} else {
				if !models[0].end.FirstTokenAt.IsZero() || !models[1].end.FirstTokenAt.IsZero() {
					t.Errorf("expected zero FirstTokenAt for non-streaming models: %+v", models)
				}
			}

			tools := tracer.Tools()
			if len(tools) != 1 || !tools[0].ended || tools[0].end.Outcome != agent.ToolOutcomeCompleted || tools[0].end.Err != nil {
				t.Errorf("tool traces = %+v", tools)
			}
		})
	}
}

type hookedStreamModel struct {
	mu       sync.Mutex
	next     int
	onStream func(ctx context.Context, req *llm.Request, callIdx int) llm.Stream
}

func (m *hookedStreamModel) ModelID() string { return "stream-hooked" }
func (m *hookedStreamModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "stream-hooked",
		Features: llm.Features{Streaming: true, Tools: true},
	}
}
func (m *hookedStreamModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, errors.New("unexpected Generate")
}
func (m *hookedStreamModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	m.mu.Lock()
	idx := m.next
	m.next++
	m.mu.Unlock()
	return m.onStream(ctx, req, idx), nil
}

type scriptedStreamsModel struct {
	mu    sync.Mutex
	next  int
	build func(ctx context.Context, callIdx int) (llm.Stream, error)
}

func (m *scriptedStreamsModel) ModelID() string { return "stream-scripted" }
func (m *scriptedStreamsModel) Info() llm.Info {
	return llm.Info{
		Provider: "test",
		Model:    "stream-scripted",
		Features: llm.Features{Streaming: true, Tools: true},
	}
}
func (m *scriptedStreamsModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return nil, errors.New("unexpected Generate")
}
func (m *scriptedStreamsModel) Stream(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
	m.mu.Lock()
	idx := m.next
	m.next++
	m.mu.Unlock()
	return m.build(ctx, idx)
}

type observingStream struct {
	inner  llm.Stream
	onRecv func(event llm.StreamEvent, err error)
}

func (s *observingStream) Recv() (llm.StreamEvent, error) {
	ev, err := s.inner.Recv()
	if s.onRecv != nil {
		s.onRecv(ev, err)
	}
	return ev, err
}

func (s *observingStream) Close() error {
	return s.inner.Close()
}

func TestTracer_StreamingTTFTAndStreamSpanClosureAndRetries(t *testing.T) {
	t.Run("TTFT works without Sink and span closes only after stream finishes", func(t *testing.T) {
		tracer := newTraceRecord()
		var endedDuringRecv bool
		var beforeFirstVisible time.Time
		var afterFirstVisible time.Time

		model := &scriptedStreamsModel{
			build: func(ctx context.Context, callIdx int) (llm.Stream, error) {
				if callIdx == 0 {
					return nil, &llm.Error{Kind: llm.KindRateLimit, Err: errors.New("retry me")}
				}
				inner := llm.NewSliceStream(ctx, []llm.StreamEvent{
					llm.MessageStart{ID: "m1"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("hi")},
					llm.PartEnd{Index: 0},
					llm.MessageEnd{
						Status:       llm.MessageStatusCompleted,
						FinishReason: llm.FinishReasonStop,
						Usage:        llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10},
					},
				})
				return &observingStream{
					inner: inner,
					onRecv: func(ev llm.StreamEvent, err error) {
						if ps, ok := ev.(llm.PartStart); ok && ps.Index == 0 && beforeFirstVisible.IsZero() {
							beforeFirstVisible = time.Now()
						}
						if pe, ok := ev.(llm.PartEnd); ok && pe.Index == 0 && afterFirstVisible.IsZero() {
							afterFirstVisible = time.Now()
						}
						if errors.Is(err, io.EOF) {
							models := tracer.Models()
							if len(models) == 2 && models[1].ended {
								endedDuringRecv = true
							}
						}
					},
				}, nil
			},
		}

		a := mustAgent(t, agent.Config{
			Name:  "streamer",
			Model: model,
			Retry: agent.RetryPolicy{MaxAttempts: 2, InitialDelay: time.Microsecond, MaxDelay: time.Microsecond},
		})

		// Explicitly no WithSink here: Sink is nil.
		resp, err := a.Generate(context.Background(), "hi", agent.WithTracer(tracer))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "hi" {
			t.Fatalf("Text = %q, want hi", resp.Text)
		}
		if endedDuringRecv {
			t.Fatal("model span ended before stream finished and assembler completed")
		}

		models := tracer.Models()
		if len(models) != 2 {
			t.Fatalf("model attempts = %d, want 2", len(models))
		}
		if models[0].start.Attempt != 1 || models[0].end.Err == nil || !models[0].end.FirstTokenAt.IsZero() {
			t.Errorf("attempt 1 = %+v", models[0])
		}
		if models[1].start.Attempt != 2 || models[1].end.Err != nil {
			t.Fatalf("attempt 2 = %+v", models[1])
		}
		if models[1].end.FirstTokenAt.IsZero() {
			t.Error("attempt 2 FirstTokenAt is zero despite streamed visible delta with Sink == nil")
		}
		if models[1].end.FirstTokenAt.Before(beforeFirstVisible) || models[1].end.FirstTokenAt.After(afterFirstVisible) {
			t.Errorf("FirstTokenAt=%v outside first-visible window [%v, %v]", models[1].end.FirstTokenAt, beforeFirstVisible, afterFirstVisible)
		}
		if models[1].end.Response == nil || models[1].end.Response.Usage.TotalTokens != 10 {
			t.Errorf("attempt 2 response usage = %+v, want TotalTokens 10", models[1].end.Response)
		}
	})

	t.Run("FirstTokenAt stays zero when stream opens but emits no visible delta", func(t *testing.T) {
		tracer := newTraceRecord()
		model := &scriptedStreamsModel{
			build: func(_ context.Context, _ int) (llm.Stream, error) {
				return &failingMidStream{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "m-empty"},
					},
					err: errors.New("stream died before first token"),
				}, nil
			},
		}
		a := mustAgent(t, agent.Config{Name: "streamer", Model: model})
		if _, err := a.Generate(context.Background(), "hi", agent.WithTracer(tracer)); err == nil {
			t.Fatal("expected error from stream")
		}
		models := tracer.Models()
		if len(models) != 1 {
			t.Fatalf("models = %d, want 1", len(models))
		}
		if !models[0].end.FirstTokenAt.IsZero() {
			t.Errorf("FirstTokenAt = %v, want zero when no visible delta arrived", models[0].end.FirstTokenAt)
		}
	})

	t.Run("retries still happen when Sink is nil and stream fails after visible delta", func(t *testing.T) {
		tracer := newTraceRecord()
		model := &scriptedStreamsModel{
			build: func(ctx context.Context, callIdx int) (llm.Stream, error) {
				if callIdx == 0 {
					return &failingMidStream{
						events: []llm.StreamEvent{
							llm.PartStart{Index: 0, Part: llm.NewTextPart("partial")},
						},
						err: &llm.Error{Kind: llm.KindTimeout, Err: errors.New("transient")},
					}, nil
				}
				return llm.NewSliceStream(ctx, []llm.StreamEvent{
					llm.PartStart{Index: 0, Part: llm.NewTextPart("recovered")},
					llm.PartEnd{Index: 0},
					llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
				}), nil
			},
		}

		a := mustAgent(t, agent.Config{
			Name:  "streamer",
			Model: model,
			Retry: agent.RetryPolicy{MaxAttempts: 2, InitialDelay: time.Microsecond, MaxDelay: time.Microsecond},
		})

		resp, err := a.Generate(context.Background(), "hi", agent.WithTracer(tracer))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "recovered" {
			t.Fatalf("Text = %q, want recovered", resp.Text)
		}
		models := tracer.Models()
		if len(models) != 2 {
			t.Fatalf("model attempts = %d, want 2", len(models))
		}
		if models[0].end.FirstTokenAt.IsZero() || models[0].end.Err == nil {
			t.Errorf("attempt 1 should record FirstTokenAt and Err: %+v", models[0].end)
		}
	})
}

type failingMidStream struct {
	events []llm.StreamEvent
	idx    int
	err    error
}

func (s *failingMidStream) Recv() (llm.StreamEvent, error) {
	if s.idx < len(s.events) {
		ev := s.events[s.idx]
		s.idx++
		return ev, nil
	}
	return nil, s.err
}

func (s *failingMidStream) Close() error { return nil }

func TestTracer_SubagentInheritanceOverrideAndDisable(t *testing.T) {
	t.Run("AsTool inherits tracer and nests child Run under parent Tool", func(t *testing.T) {
		tracer := newTraceRecord()
		var childSawParentTool any

		childTool := tool.MustNew(tool.Config[echoInput, string]{
			ID: "leaf",
			Execute: func(ctx context.Context, in echoInput) (string, error) {
				childSawParentTool = ctx.Value(traceKeyTool)
				return in.Value, nil
			},
		})
		child := mustAgent(t, agent.Config{
			Name: "child",
			Model: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "leaf-1", Name: "leaf", Input: json.RawMessage(`{"value":"ok"}`)}),
				finalText("child-done"),
			}},
			Tools: []tool.Tool{childTool},
		})
		parent := mustAgent(t, agent.Config{
			Name: "parent",
			Model: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "sub-1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}),
				finalText("parent-done"),
			}},
			Tools: []tool.Tool{child.AsTool()},
		})

		resp, err := parent.Generate(context.Background(), "start", agent.WithTracer(tracer))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "parent-done" {
			t.Fatalf("Text = %q, want parent-done", resp.Text)
		}

		// childTool receives child's StartTool context (which overwrites traceKeyTool to leaf-1),
		// while child's StartRun receives parent's StartTool context (traceKeyTool == "sub-1").
		if childSawParentTool != "leaf-1" {
			t.Errorf("leaf tool ctx tool key = %v, want leaf-1", childSawParentTool)
		}
		runs := tracer.Runs()
		if len(runs) != 2 {
			t.Fatalf("runs = %d, want 2", len(runs))
		}
		if runs[1].parentTool != "sub-1" {
			t.Errorf("child StartRun incoming traceKeyTool = %v, want sub-1", runs[1].parentTool)
		}
		if runs[1].start.Agent != "child" || runs[1].start.Ancestry.ParentCallID != "sub-1" || runs[1].start.Ancestry.Depth != 1 {
			t.Errorf("child ancestry = %+v", runs[1].start.Ancestry)
		}
		wantOrder := []string{
			"startRun:parent",
			"startModel", "endModel",
			"startTool:child",
			"startRun:child",
			"startModel", "endModel",
			"startTool:leaf", "endTool:leaf",
			"startModel", "endModel",
			"endRun:child",
			"endTool:child",
			"startModel", "endModel",
			"endRun:parent",
		}
		if got := tracer.Events(); !slices.Equal(got, wantOrder) {
			t.Fatalf("events = %v, want %v", got, wantOrder)
		}
	})

	t.Run("AsTypedTool inherits and supports DisableTracerInheritance and override", func(t *testing.T) {
		parentTracer := newTraceRecord()
		overrideTracer := newTraceRecord()

		type inArgs struct {
			Topic string `json:"topic"`
		}
		type outData struct {
			Answer string `json:"answer"`
		}

		inheritedChild := mustAgent(t, agent.Config{
			Name:  "typed_inherited",
			Model: &scriptModel{steps: []step{finalText(`{"answer":"a"}`)}},
		})
		disabledChild := mustAgent(t, agent.Config{
			Name:  "typed_disabled",
			Model: &scriptModel{steps: []step{finalText(`{"answer":"b"}`)}},
		})
		overrideChild := mustAgent(t, agent.Config{
			Name:  "typed_override",
			Model: &scriptModel{steps: []step{finalText(`{"answer":"c"}`)}},
		})

		tInherited, err := agent.AsTypedTool[inArgs, outData](inheritedChild, agent.TypedSubagentConfig[inArgs, outData]{})
		if err != nil {
			t.Fatalf("AsTypedTool inherited: %v", err)
		}
		tDisabled, err := agent.AsTypedTool[inArgs, outData](disabledChild, agent.TypedSubagentConfig[inArgs, outData]{
			DisableTracerInheritance: true,
		})
		if err != nil {
			t.Fatalf("AsTypedTool disabled: %v", err)
		}
		tOverride, err := agent.AsTypedTool[inArgs, outData](overrideChild, agent.TypedSubagentConfig[inArgs, outData]{
			Options: agent.RunOptions{Tracer: overrideTracer},
		})
		if err != nil {
			t.Fatalf("AsTypedTool override: %v", err)
		}

		parent := mustAgent(t, agent.Config{
			Name: "parent",
			Model: &scriptModel{steps: []step{
				toolCallStep(
					llm.ToolCall{CallID: "c1", Name: "typed_inherited", Input: json.RawMessage(`{"topic":"1"}`)},
					llm.ToolCall{CallID: "c2", Name: "typed_disabled", Input: json.RawMessage(`{"topic":"2"}`)},
					llm.ToolCall{CallID: "c3", Name: "typed_override", Input: json.RawMessage(`{"topic":"3"}`)},
				),
				finalText("all-done"),
			}},
			Tools: []tool.Tool{tInherited, tDisabled, tOverride},
		})

		if _, err := parent.Generate(context.Background(), "go", agent.WithTracer(parentTracer)); err != nil {
			t.Fatalf("Generate: %v", err)
		}

		// parentTracer sees parent + typed_inherited (2 runs), NOT typed_disabled or typed_override.
		if got := len(parentTracer.Runs()); got != 2 {
			t.Errorf("parentTracer runs = %d, want 2", got)
		}
		if got := len(overrideTracer.Runs()); got != 1 || overrideTracer.Runs()[0].start.Agent != "typed_override" {
			t.Errorf("overrideTracer runs = %+v, want 1 typed_override run", overrideTracer.Runs())
		}
	})

	t.Run("AsToolConfig DisableTracerInheritance and WithDisableTracerInheritance suppress tracing", func(t *testing.T) {
		tracer := newTraceRecord()
		child := mustAgent(t, agent.Config{
			Name:  "child",
			Model: &scriptModel{steps: []step{finalText("ok")}},
		})
		parent := mustAgent(t, agent.Config{
			Name: "parent",
			Model: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "c1", Name: "child", Input: json.RawMessage(`{"prompt":"hi"}`)}),
				finalText("done"),
			}},
			Tools: []tool.Tool{child.AsToolWith(agent.AsToolConfig{DisableTracerInheritance: true})},
		})

		if _, err := parent.Generate(context.Background(), "go", agent.WithTracer(tracer)); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if len(tracer.Runs()) != 1 {
			t.Fatalf("runs = %d, want 1 (child suppressed)", len(tracer.Runs()))
		}

		// Also verify WithDisableTracerInheritance option helper sets the flag on RunOptions.
		var opts agent.RunOptions
		agent.WithDisableTracerInheritance(true)(&opts)
		if !opts.DisableTracerInheritance {
			t.Error("WithDisableTracerInheritance did not set DisableTracerInheritance")
		}
	})
}

func TestTracer_PanicAndNilContextIsolation(t *testing.T) {
	t.Run("panics in Start* and end closures do not fail run or drop RunEnd", func(t *testing.T) {
		panickingTracer := agent.TracerHooks{
			OnStartRun: func(ctx context.Context, _ agent.RunTraceStart) (context.Context, func(agent.RunTraceEnd)) {
				panic("start run boom")
			},
			OnStartModel: func(ctx context.Context, _ agent.ModelTraceStart) (context.Context, func(agent.ModelTraceEnd)) {
				panic("start model boom")
			},
			OnStartTool: func(ctx context.Context, _ agent.ToolTraceStart) (context.Context, func(agent.ToolTraceEnd)) {
				panic("start tool boom")
			},
		}

		pingTool := tool.MustNew(tool.Config[echoInput, string]{
			ID: "ping",
			Execute: func(ctx context.Context, in echoInput) (string, error) {
				if ctx.Value(traceKeyOuter) != "keep" {
					return "", errors.New("lost outer ctx")
				}
				return in.Value, nil
			},
		})

		a := mustAgent(t, agent.Config{
			Name: "resilient",
			Model: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "c1", Name: "ping", Input: json.RawMessage(`{"value":"v"}`)}),
				finalText("ok"),
			}},
			Tools: []tool.Tool{pingTool},
		})

		ctx := context.WithValue(context.Background(), traceKeyOuter, "keep")
		sink := &eventRecorder{}
		run, err := a.Stream(ctx, "hi", agent.WithTracer(panickingTracer), agent.WithSink(sink))
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for range run.Events() {
		}
		resp, err := run.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if resp.Text != "ok" {
			t.Fatalf("Text = %q, want ok", resp.Text)
		}
		events := sink.Events()
		if len(events) == 0 {
			t.Fatal("expected events")
		}
		if _, ok := events[len(events)-1].(agent.RunEnd); !ok {
			t.Fatalf("last event = %T, want RunEnd", events[len(events)-1])
		}
	})

	t.Run("panicking end closures and nil contexts recover cleanly", func(t *testing.T) {
		var endRunCalled, endModelCalled, endToolCalled bool
		tracer := agent.TracerHooks{
			OnStartRun: func(ctx context.Context, _ agent.RunTraceStart) (context.Context, func(agent.RunTraceEnd)) {
				// Return nil context deliberately.
				return nil, func(agent.RunTraceEnd) {
					endRunCalled = true
					panic("end run boom")
				}
			},
			OnStartModel: func(ctx context.Context, _ agent.ModelTraceStart) (context.Context, func(agent.ModelTraceEnd)) {
				return nil, func(agent.ModelTraceEnd) {
					endModelCalled = true
					panic("end model boom")
				}
			},
			OnStartTool: func(ctx context.Context, _ agent.ToolTraceStart) (context.Context, func(agent.ToolTraceEnd)) {
				return nil, func(agent.ToolTraceEnd) {
					endToolCalled = true
					panic("end tool boom")
				}
			},
		}

		pingTool := tool.MustNew(tool.Config[echoInput, string]{
			ID: "ping",
			Execute: func(ctx context.Context, in echoInput) (string, error) {
				if ctx == nil || ctx.Value(traceKeyOuter) != "keep" {
					return "", errors.New("lost outer ctx after nil tracer return")
				}
				return in.Value, nil
			},
		})
		a := mustAgent(t, agent.Config{
			Name: "resilient",
			Model: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "c1", Name: "ping", Input: json.RawMessage(`{"value":"v"}`)}),
				finalText("ok"),
			}},
			Tools: []tool.Tool{pingTool},
		})

		ctx := context.WithValue(context.Background(), traceKeyOuter, "keep")
		sink := &eventRecorder{}
		resp, err := a.Generate(ctx, "hi", agent.WithTracer(tracer), agent.WithSink(sink))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "ok" {
			t.Fatalf("Text = %q, want ok", resp.Text)
		}
		if !endRunCalled || !endModelCalled || !endToolCalled {
			t.Errorf("end hooks called = run:%v model:%v tool:%v, want all true", endRunCalled, endModelCalled, endToolCalled)
		}
		events := sink.Events()
		if _, ok := events[len(events)-1].(agent.RunEnd); !ok {
			t.Fatalf("last event = %T, want RunEnd", events[len(events)-1])
		}
	})

	t.Run("run panic is observed by RunTraceEnd as PanicError", func(t *testing.T) {
		tracer := newTraceRecord()
		a := mustAgent(t, agent.Config{
			Name: "panicker",
			Model: &scriptModel{steps: []step{{
				run: func(context.Context, *llm.Request) (*llm.Response, error) {
					panic("model boom")
				},
			}}},
		})

		_, err := a.Generate(context.Background(), "hi", agent.WithTracer(tracer))
		var panicErr *agent.PanicError
		if !errors.As(err, &panicErr) {
			t.Fatalf("err = %v, want *agent.PanicError", err)
		}
		runs := tracer.Runs()
		if len(runs) != 1 || !runs[0].ended || !errors.As(runs[0].end.Err, &panicErr) {
			t.Fatalf("RunTraceEnd = %+v, want PanicError", runs)
		}
	})

	t.Run("zero-value TracerHooks works cleanly", func(t *testing.T) {
		a := mustAgent(t, agent.Config{
			Name:  "empty-hooks",
			Model: &scriptModel{steps: []step{finalText("ok")}},
		})
		resp, err := a.Generate(context.Background(), "hi", agent.WithTracer(agent.TracerHooks{}))
		if err != nil || resp.Text != "ok" {
			t.Fatalf("Generate = (%+v, %v)", resp, err)
		}
	})
}

func TestTracer_ToolOutcomesParallelAndTimeoutExemption(t *testing.T) {
	t.Run("all tool outcomes", func(t *testing.T) {
		errToolBoom := errors.New("tool boom")
		errPolicyBoom := errors.New("policy boom")

		okTool := tool.MustNew(tool.Config[echoInput, string]{
			ID: "ok_tool",
			Execute: func(_ context.Context, in echoInput) (string, error) {
				return in.Value, nil
			},
		})
		failTool := tool.MustNew(tool.Config[echoInput, string]{
			ID: "fail_tool",
			Execute: func(context.Context, echoInput) (string, error) {
				return "", errToolBoom
			},
		})

		type caseSpec struct {
			name        string
			calls       []llm.ToolCall
			policy      agent.Policy
			approver    agent.Approver
			budget      agent.Budget
			wantOutcome []agent.ToolTraceOutcome
		}

		cases := []caseSpec{
			{
				name: "completed, error, not_found, denied",
				calls: []llm.ToolCall{
					{CallID: "c1", Name: "ok_tool", Input: json.RawMessage(`{"value":"a"}`)},
					{CallID: "c2", Name: "fail_tool", Input: json.RawMessage(`{"value":"b"}`)},
					{CallID: "c3", Name: "missing_tool", Input: json.RawMessage(`{}`)},
					{CallID: "c4", Name: "denied_tool", Input: json.RawMessage(`{}`)},
				},
				policy: agent.Hooks{
					OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
						if req.Call.Name == "denied_tool" {
							return agent.Deny, nil
						}
						return agent.Allow, nil
					},
				},
				wantOutcome: []agent.ToolTraceOutcome{
					agent.ToolOutcomeCompleted,
					agent.ToolOutcomeError,
					agent.ToolOutcomeNotFound,
					agent.ToolOutcomeDenied,
				},
			},
			{
				name: "approval rejected",
				calls: []llm.ToolCall{
					{CallID: "c1", Name: "ok_tool", Input: json.RawMessage(`{"value":"a"}`)},
				},
				policy: agent.Hooks{
					OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
						return agent.Ask, nil
					},
				},
				approver: agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
					return false, nil
				}),
				wantOutcome: []agent.ToolTraceOutcome{agent.ToolOutcomeDenied},
			},
			{
				name: "terminated",
				calls: []llm.ToolCall{
					{CallID: "c1", Name: "ok_tool", Input: json.RawMessage(`{"value":"a"}`)},
				},
				policy: agent.Hooks{
					OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
						return agent.Terminate, nil
					},
				},
				wantOutcome: []agent.ToolTraceOutcome{agent.ToolOutcomeTerminated},
			},
			{
				name: "policy error",
				calls: []llm.ToolCall{
					{CallID: "c1", Name: "ok_tool", Input: json.RawMessage(`{"value":"a"}`)},
				},
				policy: agent.Hooks{
					OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
						return agent.Deny, errPolicyBoom
					},
				},
				wantOutcome: []agent.ToolTraceOutcome{agent.ToolOutcomeError},
			},
			{
				name: "budget exceeded",
				calls: []llm.ToolCall{
					{CallID: "c1", Name: "ok_tool", Input: json.RawMessage(`{"value":"a"}`)},
					{CallID: "c2", Name: "ok_tool", Input: json.RawMessage(`{"value":"b"}`)},
				},
				budget:      agent.Budget{MaxToolCalls: 1},
				wantOutcome: []agent.ToolTraceOutcome{agent.ToolOutcomeCompleted, agent.ToolOutcomeBudgetExceeded},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tracer := newTraceRecord()
				a := mustAgent(t, agent.Config{
					Name: "tools",
					Model: &scriptModel{steps: []step{
						toolCallStep(tc.calls...),
						finalText("done"),
					}},
					Tools: []tool.Tool{okTool, failTool},
				})

				_, _ = a.Generate(
					context.Background(),
					"go",
					agent.WithMaxParallelTools(1), // deterministic order for multi-call outcome check
					agent.WithPolicy(tc.policy),
					agent.WithApprover(tc.approver),
					agent.WithBudget(tc.budget),
					agent.WithTracer(tracer),
				)

				tools := tracer.Tools()
				if len(tools) != len(tc.wantOutcome) {
					t.Fatalf("tool traces = %d, want %d (%+v)", len(tools), len(tc.wantOutcome), tools)
				}
				for i, want := range tc.wantOutcome {
					if !tools[i].ended || tools[i].end.Outcome != want {
						t.Errorf("tool[%d] = (ended=%v, outcome=%q, err=%v), want %q",
							i, tools[i].ended, tools[i].end.Outcome, tools[i].end.Err, want)
					}
				}
			})
		}
	})

	t.Run("parallel tool batch context propagation", func(t *testing.T) {
		tracer := newTraceRecord()
		var mu sync.Mutex
		seen := map[string]any{}

		parallelTool := tool.MustNew(tool.Config[echoInput, string]{
			ID: "par",
			Execute: func(ctx context.Context, in echoInput) (string, error) {
				callID, _ := agent.CallIDFromContext(ctx)
				mu.Lock()
				seen[callID] = ctx.Value(traceKeyTool)
				mu.Unlock()
				return in.Value, nil
			},
		})
		a := mustAgent(t, agent.Config{
			Name: "parallel",
			Model: &scriptModel{steps: []step{
				toolCallStep(
					llm.ToolCall{CallID: "p1", Name: "par", Input: json.RawMessage(`{"value":"1"}`)},
					llm.ToolCall{CallID: "p2", Name: "par", Input: json.RawMessage(`{"value":"2"}`)},
					llm.ToolCall{CallID: "p3", Name: "par", Input: json.RawMessage(`{"value":"3"}`)},
				),
				finalText("ok"),
			}},
			Tools: []tool.Tool{parallelTool},
		})

		resp, err := a.Generate(context.Background(), "go", agent.WithTracer(tracer))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "ok" {
			t.Fatalf("Text = %q, want ok", resp.Text)
		}
		want := map[string]any{"p1": "p1", "p2": "p2", "p3": "p3"}
		if !reflect.DeepEqual(seen, want) {
			t.Fatalf("seen ctx tool IDs = %v, want %v", seen, want)
		}
	})

	t.Run("WithoutDefaultToolTimeout exemption preserved with Tracer", func(t *testing.T) {
		tracer := newTraceRecord()
		var hasDeadline bool
		exempt := agent.WithoutDefaultToolTimeout(tool.MustNew(tool.Config[echoInput, string]{
			ID: "exempt",
			Execute: func(ctx context.Context, in echoInput) (string, error) {
				_, hasDeadline = ctx.Deadline()
				return in.Value, nil
			},
		}))

		a := mustAgent(t, agent.Config{
			Name:        "timeout",
			ToolTimeout: 20 * time.Millisecond,
			Model: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "c1", Name: "exempt", Input: json.RawMessage(`{"value":"x"}`)}),
				finalText("ok"),
			}},
			Tools: []tool.Tool{exempt},
		})

		if _, err := a.Generate(context.Background(), "go", agent.WithTracer(tracer)); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if hasDeadline {
			t.Fatal("WithoutDefaultToolTimeout tool observed a ToolTimeout deadline when traced")
		}
	})
}

func TestTracer_AgentConfigAndDefensiveCloning(t *testing.T) {
	agentTracer := newTraceRecord()
	runTracer := newTraceRecord()

	a := mustAgent(t, agent.Config{
		Name:   "cfg-agent",
		Model:  &scriptModel{steps: []step{finalText("one"), finalText("two")}},
		Tracer: agentTracer,
	})

	got := a.ApplyAgentOptions(agent.RunOptions{})
	if got.Tracer != agentTracer {
		t.Fatalf("ApplyAgentOptions did not inherit agent Tracer")
	}
	gotOverride := a.ApplyAgentOptions(agent.RunOptions{Tracer: runTracer})
	if gotOverride.Tracer != runTracer {
		t.Fatalf("ApplyAgentOptions did not keep run Tracer override")
	}

	if _, err := a.Generate(context.Background(), "first"); err != nil {
		t.Fatalf("first Generate: %v", err)
	}
	if len(agentTracer.Runs()) != 1 {
		t.Fatalf("agentTracer runs = %d, want 1", len(agentTracer.Runs()))
	}

	if _, err := a.Generate(context.Background(), "second", agent.WithTracer(runTracer)); err != nil {
		t.Fatalf("second Generate: %v", err)
	}
	if len(agentTracer.Runs()) != 1 || len(runTracer.Runs()) != 1 {
		t.Fatalf("runs = agent:%d run:%d, want 1/1", len(agentTracer.Runs()), len(runTracer.Runs()))
	}

	// Defensive cloning: mutating tracer inputs does not corrupt execution.
	var seenArgs string
	var seenAncestry []string
	argTool := tool.MustNew(tool.Config[struct {
		Msg string `json:"msg"`
	}, string]{
		ID:          "echo_arg",
		Description: "Echoes input argument",
		Execute: func(ctx context.Context, in struct {
			Msg string `json:"msg"`
		}) (string, error) {
			seenArgs = in.Msg
			if anc, ok := agent.AncestryFromContext(ctx); ok {
				seenAncestry = anc.AgentPath
			}
			return in.Msg, nil
		},
	})
	mutatingModel := &scriptModel{steps: []step{
		toolCallStep(llm.ToolCall{CallID: "c-mut", Name: "echo_arg", Input: []byte(`{"msg":"keep"}`)}),
		finalText("safe"),
	}}
	mutatingTracer := agent.TracerHooks{
		OnStartRun: func(ctx context.Context, info agent.RunTraceStart) (context.Context, func(agent.RunTraceEnd)) {
			info.Input[0] = llm.UserMessage("corrupted")
			info.Session.ID = "corrupted-session"
			info.Ancestry.AgentPath[0] = "corrupted-agent"
			return ctx, nil
		},
		OnStartModel: func(ctx context.Context, info agent.ModelTraceStart) (context.Context, func(agent.ModelTraceEnd)) {
			info.Request.Messages[0] = llm.UserMessage("corrupted-model")
			return ctx, nil
		},
		OnStartTool: func(ctx context.Context, info agent.ToolTraceStart) (context.Context, func(agent.ToolTraceEnd)) {
			for i := range info.Call.Arguments {
				info.Call.Arguments[i] = 'X'
			}
			return ctx, nil
		},
	}
	store := &recordingStore{}
	a2 := mustAgent(t, agent.Config{
		Name:  "mut-check",
		Model: mutatingModel,
		Tools: []tool.Tool{argTool},
		Store: store,
	})
	if _, err := a2.Generate(
		context.Background(),
		"original",
		agent.WithStore(store),
		agent.WithSession("sess-real", ""),
		agent.WithTracer(mutatingTracer),
	); err != nil {
		t.Fatalf("mutating tracer Generate: %v", err)
	}
	if got := mutatingModel.Calls()[0].Messages[0].Text(); got != "original" {
		t.Errorf("model saw %q, want original", got)
	}
	if got := store.Messages()[0].Text(); got != "original" {
		t.Errorf("store saw %q, want original", got)
	}
	if seenArgs != "keep" {
		t.Errorf("tool saw arg %q, want keep", seenArgs)
	}
	if len(seenAncestry) != 1 || seenAncestry[0] != "mut-check" {
		t.Errorf("tool saw ancestry %v, want [mut-check]", seenAncestry)
	}
}

func TestTracer_AdditionalToolErrorOutcomesAndMultiLevelInheritance(t *testing.T) {
	t.Run("tool timeout, panic, nil approver, approver error, afterTool error, encode error", func(t *testing.T) {
		cases := []struct {
			name        string
			tools       []tool.Tool
			callName    string
			policy      agent.Policy
			approver    agent.Approver
			toolTimeout time.Duration
			wantOutcome agent.ToolTraceOutcome
			wantRunErr  bool
		}{
			{
				name: "tool timeout",
				tools: []tool.Tool{tool.MustNew(tool.Config[struct{}, string]{
					ID:          "hang",
					Description: "Blocks until ctx canceled",
					Execute: func(ctx context.Context, _ struct{}) (string, error) {
						<-ctx.Done()
						return "", ctx.Err()
					},
				})},
				callName:    "hang",
				toolTimeout: 10 * time.Millisecond,
				wantOutcome: agent.ToolOutcomeError,
			},
			{
				name: "tool panic",
				tools: []tool.Tool{tool.MustNew(tool.Config[struct{}, string]{
					ID:          "boom",
					Description: "Panics",
					Execute: func(context.Context, struct{}) (string, error) {
						panic("kaboom")
					},
				})},
				callName:    "boom",
				wantOutcome: agent.ToolOutcomeError,
			},
			{
				name: "ask with nil approver fails closed as denied",
				tools: []tool.Tool{tool.MustNew(tool.Config[struct{}, string]{
					ID:          "gated",
					Description: "Gated tool",
					Execute: func(context.Context, struct{}) (string, error) {
						return "ok", nil
					},
				})},
				callName: "gated",
				policy: agent.Hooks{
					OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
						return agent.Ask, nil
					},
				},
				wantOutcome: agent.ToolOutcomeDenied,
			},
			{
				name: "ask approver error",
				tools: []tool.Tool{tool.MustNew(tool.Config[struct{}, string]{
					ID:          "gated",
					Description: "Gated tool",
					Execute: func(context.Context, struct{}) (string, error) {
						return "ok", nil
					},
				})},
				callName: "gated",
				policy: agent.Hooks{
					OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
						return agent.Ask, nil
					},
				},
				approver: agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
					return false, errors.New("approver failed")
				}),
				wantOutcome: agent.ToolOutcomeError,
				wantRunErr:  true,
			},
			{
				name: "afterTool error",
				tools: []tool.Tool{tool.MustNew(tool.Config[struct{}, string]{
					ID:          "ok_tool",
					Description: "Succeeds",
					Execute: func(context.Context, struct{}) (string, error) {
						return "ok", nil
					},
				})},
				callName: "ok_tool",
				policy: &afterToolErrPolicy{
					err: errors.New("after tool failed"),
				},
				wantOutcome: agent.ToolOutcomeError,
				wantRunErr:  true,
			},
			{
				name: "encode error on unmarshalable Data",
				tools: []tool.Tool{tool.MustNew(tool.Config[struct{}, tool.Result]{
					ID:          "bad_encode",
					Description: "Returns unmarshalable Data",
					Execute: func(context.Context, struct{}) (tool.Result, error) {
						return tool.Result{Data: make(chan int)}, nil
					},
				})},
				callName:    "bad_encode",
				wantOutcome: agent.ToolOutcomeError,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tracer := newTraceRecord()
				model := &scriptModel{steps: []step{
					toolCallStep(llm.ToolCall{CallID: "c1", Name: tc.callName, Input: []byte(`{}`)}),
					finalText("done"),
				}}
				a := mustAgent(t, agent.Config{
					Name:        "edge-agent",
					Model:       model,
					Tools:       tc.tools,
					Policy:      tc.policy,
					Approver:    tc.approver,
					ToolTimeout: tc.toolTimeout,
				})
				_, err := a.Generate(context.Background(), "go", agent.WithTracer(tracer))
				if tc.wantRunErr && err == nil {
					t.Fatalf("expected run error, got nil")
				}
				if !tc.wantRunErr && err != nil {
					t.Fatalf("unexpected run error: %v", err)
				}
				tools := tracer.Tools()
				if len(tools) != 1 {
					t.Fatalf("traced tools = %d, want 1", len(tools))
				}
				if tools[0].end.Outcome != tc.wantOutcome {
					t.Errorf("outcome = %q, want %q", tools[0].end.Outcome, tc.wantOutcome)
				}
				if tools[0].end.Err == nil {
					t.Errorf("expected non-nil tool end Err")
				}
			})
		}
	})

	t.Run("child Config.Tracer overrides parent and grandchild respects DisableTracerInheritance", func(t *testing.T) {
		parentTracer := newTraceRecord()
		childConfigTracer := newTraceRecord()

		grandchild := mustAgent(t, agent.Config{
			Name:  "grandchild",
			Model: &scriptModel{steps: []step{finalText("gc-done")}},
		})
		disabledMid := mustAgent(t, agent.Config{
			Name:  "disabled-mid",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "c-gc", Name: "grandchild", Input: []byte(`{"prompt":"hi"}`)}), finalText("mid-done")}},
			Tools: []tool.Tool{grandchild.AsTool()},
		})
		overrideChild := mustAgent(t, agent.Config{
			Name:   "override-child",
			Model:  &scriptModel{steps: []step{finalText("override-done")}},
			Tracer: childConfigTracer,
		})
		root := mustAgent(t, agent.Config{
			Name: "root",
			Model: &scriptModel{steps: []step{
				toolCallStep(
					llm.ToolCall{CallID: "c-ov", Name: "override-child", Input: []byte(`{"prompt":"ov"}`)},
					llm.ToolCall{CallID: "c-dm", Name: "disabled-mid", Input: []byte(`{"prompt":"dm"}`)},
				),
				finalText("root-done"),
			}},
			Tools: []tool.Tool{
				overrideChild.AsTool(),
				disabledMid.AsToolWith(agent.AsToolConfig{DisableTracerInheritance: true}),
			},
		})

		if _, err := root.Generate(context.Background(), "go", agent.WithTracer(parentTracer)); err != nil {
			t.Fatalf("root Generate: %v", err)
		}
		if len(parentTracer.Runs()) != 1 || parentTracer.Runs()[0].start.Agent != "root" {
			t.Fatalf("parentTracer saw %d runs, want only root", len(parentTracer.Runs()))
		}
		if len(childConfigTracer.Runs()) != 1 || childConfigTracer.Runs()[0].start.Agent != "override-child" {
			t.Fatalf("childConfigTracer saw %d runs, want override-child", len(childConfigTracer.Runs()))
		}
	})
}

type afterToolErrPolicy struct {
	err error
}

func (p *afterToolErrPolicy) BeforeModel(context.Context, *agent.ModelRequest) error { return nil }
func (p *afterToolErrPolicy) AfterModel(context.Context, *agent.ModelResult) error   { return nil }
func (p *afterToolErrPolicy) BeforeTool(context.Context, *agent.ToolRequest) (agent.Decision, error) {
	return agent.Allow, nil
}
func (p *afterToolErrPolicy) AfterTool(context.Context, *agent.ToolResult) error { return p.err }

type panicMetaModel struct{}

func (panicMetaModel) ModelID() string { panic("meta boom") }
func (panicMetaModel) Info() llm.Info  { panic("info boom") }
func (panicMetaModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return &llm.Response{Message: llm.AssistantMessage("never"), FinishReason: llm.FinishReasonStop}, nil
}

func TestTracer_IsolationMetadataPanicAndBudgetDeadline(t *testing.T) {
	t.Run("end hooks and StartTool schema mutations do not alter live results or policy input", func(t *testing.T) {
		var policySawProp string
		toolImpl := tool.MustNew(tool.Config[struct {
			Msg string `json:"msg"`
		}, tool.Result]{
			ID:          "mut_tool",
			Description: "Returns content and map data",
			Execute: func(_ context.Context, in struct {
				Msg string `json:"msg"`
			}) (tool.Result, error) {
				return tool.Result{
					Data:    map[string]any{"key": in.Msg},
					Content: []llm.Part{llm.NewTextPart("tool-original")},
				}, nil
			},
		})
		policy := agent.Hooks{
			OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if props, ok := req.Spec.InputSchema["properties"].(map[string]any); ok {
					if _, exists := props["msg"]; exists {
						policySawProp = "msg"
					}
				}
				return agent.Allow, nil
			},
		}
		tracer := agent.TracerHooks{
			OnStartRun: func(ctx context.Context, _ agent.RunTraceStart) (context.Context, func(agent.RunTraceEnd)) {
				return ctx, func(end agent.RunTraceEnd) {
					if end.Response != nil {
						end.Response.Text = "corrupted-run"
						if len(end.Response.Messages) > 0 {
							end.Response.Messages[0] = llm.UserMessage("corrupted-msg")
						}
					}
				}
			},
			OnStartModel: func(ctx context.Context, _ agent.ModelTraceStart) (context.Context, func(agent.ModelTraceEnd)) {
				return ctx, func(end agent.ModelTraceEnd) {
					if end.Response != nil {
						end.Response.Message = llm.AssistantMessage("corrupted-model-resp")
					}
				}
			},
			OnStartTool: func(ctx context.Context, info agent.ToolTraceStart) (context.Context, func(agent.ToolTraceEnd)) {
				if props, ok := info.Spec.InputSchema["properties"].(map[string]any); ok {
					delete(props, "msg")
				}
				return ctx, func(end agent.ToolTraceEnd) {
					if end.Result != nil {
						if len(end.Result.Content) > 0 {
							end.Result.Content[0] = llm.NewTextPart("corrupted-tool-content")
						}
						if m, ok := end.Result.Data.(map[string]any); ok {
							m["key"] = "corrupted-data"
						}
					}
				}
			},
		}

		store := &recordingStore{}
		model := &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "c1", Name: "mut_tool", Input: json.RawMessage(`{"msg":"keep"}`)}),
			finalText("clean-final"),
		}}
		a := mustAgent(t, agent.Config{
			Name:   "iso",
			Model:  model,
			Tools:  []tool.Tool{toolImpl},
			Policy: policy,
			Store:  store,
		})
		resp, err := a.Generate(
			context.Background(),
			"start",
			agent.WithSession("s-iso", ""),
			agent.WithTracer(tracer),
		)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if policySawProp != "msg" {
			t.Errorf("policy saw schema prop %q, want msg (StartTool mutated shared InputSchema)", policySawProp)
		}
		if resp.Text != "clean-final" {
			t.Errorf("resp.Text = %q, want clean-final", resp.Text)
		}
		if len(resp.Messages) == 0 || resp.Messages[0].Text() != "start" {
			t.Errorf("resp.Messages[0] = %+v, want start", resp.Messages)
		}
		foundCleanTool := false
		for _, msg := range store.Messages() {
			if toolResultText(msg) == "tool-original" {
				foundCleanTool = true
			}
		}
		if !foundCleanTool {
			t.Errorf("persisted session messages did not contain uncorrupted tool-original: %+v", store.Messages())
		}
	})

	t.Run("model metadata panic during startRunTrace is recovered as PanicError", func(t *testing.T) {
		a := mustAgent(t, agent.Config{
			Name:  "panic-meta",
			Model: panicMetaModel{},
		})
		var sawRunEnd agent.RunEnd
		_, err := a.Generate(
			context.Background(),
			"hi",
			agent.WithTracer(newTraceRecord()),
			agent.WithSink(agent.SinkFunc(func(ev agent.Event) {
				if re, ok := ev.(agent.RunEnd); ok {
					sawRunEnd = re
				}
			})),
		)
		var panicErr *agent.PanicError
		if !errors.As(err, &panicErr) {
			t.Fatalf("err = %v, want *agent.PanicError", err)
		}
		if !errors.As(sawRunEnd.Err, &panicErr) {
			t.Fatalf("RunEnd.Err = %v, want *agent.PanicError", sawRunEnd.Err)
		}
	})

	t.Run("StartRun receives Budget.MaxDuration deadline context", func(t *testing.T) {
		var hasDeadline bool
		tracer := agent.TracerHooks{
			OnStartRun: func(ctx context.Context, _ agent.RunTraceStart) (context.Context, func(agent.RunTraceEnd)) {
				_, hasDeadline = ctx.Deadline()
				<-ctx.Done()
				return ctx, nil
			},
		}
		a := mustAgent(t, agent.Config{
			Name:   "deadline-agent",
			Model:  &scriptModel{steps: []step{finalText("late")}},
			Budget: agent.Budget{MaxDuration: 15 * time.Millisecond},
		})
		_, err := a.Generate(context.Background(), "hi", agent.WithTracer(tracer))
		if !hasDeadline {
			t.Fatal("StartRun ctx had no deadline despite Budget.MaxDuration")
		}
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("err = %v, want ErrBudgetExceeded", err)
		}
	})
}
