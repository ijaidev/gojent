package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

type limitedScriptModel struct {
	*scriptModel
	id     string
	limits llm.Limits
}

func (m *limitedScriptModel) ModelID() string {
	if m.id != "" {
		return m.id
	}
	return m.scriptModel.ModelID()
}

func (m *limitedScriptModel) Info() llm.Info {
	info := m.scriptModel.Info()
	info.Model = m.ModelID()
	info.Limits = m.limits
	return info
}

func TestAgent_Compact_S1_OptInOverridesAndSubagentIsolation(t *testing.T) {
	t.Run("unset compactor preserves Generate and Stream without compaction events", func(t *testing.T) {
		echo := newEchoTool(t, "echo", nil)
		genModel := &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{"value":"one"}`)}),
			finalText("done"),
		}}
		a := mustAgent(t, agent.Config{Name: "plain", Model: genModel, Tools: []tool.Tool{echo}})
		sink := &eventRecorder{}

		resp, err := a.GenerateWith(context.Background(), "hello", agent.RunOptions{Sink: sink})
		if err != nil {
			t.Fatalf("GenerateWith: %v", err)
		}
		if resp.Text != "done" {
			t.Fatalf("Text = %q, want done", resp.Text)
		}
		for _, ev := range sink.Events() {
			switch ev.(type) {
			case agent.CompactionStart, agent.CompactionEnd:
				t.Fatalf("unexpected compaction event when compactor is nil: %#v", ev)
			}
		}

		streamModel := &scriptedStreamModel{steps: []scriptedStreamStep{{
			events: []llm.StreamEvent{
				llm.MessageStart{ID: "m1", Model: "stream-retry"},
				llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
				llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "streamed"},
				llm.PartEnd{Index: 0},
				llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
			},
		}}}
		streamAgent := mustAgent(t, agent.Config{Name: "plain-stream", Model: streamModel})
		run, err := streamAgent.Stream(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		var streamEvents []agent.Event
		for ev := range run.Events() {
			streamEvents = append(streamEvents, ev)
		}
		streamResp, err := run.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if streamResp.Text != "streamed" {
			t.Fatalf("stream Text = %q, want streamed", streamResp.Text)
		}
		for _, ev := range streamEvents {
			switch ev.(type) {
			case agent.CompactionStart, agent.CompactionEnd:
				t.Fatalf("unexpected stream compaction event when compactor is nil: %#v", ev)
			}
		}
	})

	t.Run("agent default and per-run override without leaking across runs", func(t *testing.T) {
		var order []string
		agentCompactor := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			order = append(order, "agent")
			return agent.CompactionResult{}, nil
		})
		runCompactor := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			order = append(order, "run-with")
			return agent.CompactionResult{}, nil
		})
		optsCompactor := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			order = append(order, "run-opts")
			return agent.CompactionResult{}, nil
		})

		model := &scriptModel{steps: []step{
			finalText("r1"),
			finalText("r2"),
			finalText("r3"),
			finalText("r4"),
		}}
		a := mustAgent(t, agent.Config{
			Name:      "layered",
			Model:     model,
			Compactor: agentCompactor,
		})

		if _, err := a.Generate(context.Background(), "1"); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if _, err := a.Generate(context.Background(), "2", agent.WithCompactor(runCompactor)); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if _, err := a.GenerateWith(context.Background(), "3", agent.RunOptions{Compactor: optsCompactor}); err != nil {
			t.Fatalf("run 3: %v", err)
		}
		if _, err := a.Generate(context.Background(), "4"); err != nil {
			t.Fatalf("run 4: %v", err)
		}

		want := []string{"agent", "run-with", "run-opts", "agent"}
		if len(order) != len(want) {
			t.Fatalf("compactor calls = %v, want %v", order, want)
		}
		for i := range want {
			if order[i] != want[i] {
				t.Errorf("call[%d] = %q, want %q (full=%v)", i, order[i], want[i], order)
			}
		}
	})

	t.Run("subagents via AsTool and AsTypedTool never implicitly inherit parent Compactor", func(t *testing.T) {
		type typedIn struct {
			Query string `json:"query"`
		}
		type typedOut struct {
			Answer string `json:"answer"`
		}

		var mu sync.Mutex
		var invocations []string
		record := func(label string) {
			mu.Lock()
			defer mu.Unlock()
			invocations = append(invocations, label)
		}

		parentConfigCompactor := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			record("parent-config")
			return agent.CompactionResult{}, nil
		})
		parentRunCompactor := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			record("parent-run")
			return agent.CompactionResult{}, nil
		})
		explicitChildCompactor := agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
			record("explicit-child")
			return agent.CompactionResult{}, nil
		})

		plainChild := mustAgent(t, agent.Config{
			Name:  "plain_child",
			Model: &scriptModel{steps: []step{finalText("plain-ok")}},
		})
		typedChild := mustAgent(t, agent.Config{
			Name:  "typed_child",
			Model: &scriptModel{steps: []step{finalText(`{"answer":"typed-ok"}`)}},
		})
		typedTool, err := agent.AsTypedTool[typedIn, typedOut](typedChild, agent.TypedSubagentConfig[typedIn, typedOut]{})
		if err != nil {
			t.Fatalf("AsTypedTool: %v", err)
		}
		explicitChild := mustAgent(t, agent.Config{
			Name:  "explicit_child",
			Model: &scriptModel{steps: []step{finalText("explicit-ok")}},
		})

		parentModel := &scriptModel{steps: []step{
			toolCallStep(
				llm.ToolCall{CallID: "tc1", Name: "plain_child", Input: json.RawMessage(`{"prompt":"hi"}`)},
				llm.ToolCall{CallID: "tc2", Name: "typed_child", Input: json.RawMessage(`{"query":"hi"}`)},
				llm.ToolCall{CallID: "tc3", Name: "explicit_child", Input: json.RawMessage(`{"prompt":"hi"}`)},
			),
			finalText("parent-done"),
		}}
		parent := mustAgent(t, agent.Config{
			Name:      "parent",
			Model:     parentModel,
			Compactor: parentConfigCompactor,
			Tools: []tool.Tool{
				plainChild.AsTool(),
				typedTool,
				explicitChild.AsToolWith(agent.AsToolConfig{
					Options: agent.RunOptions{Compactor: explicitChildCompactor},
				}),
			},
		})

		sink := &eventRecorder{}
		resp, err := parent.Generate(context.Background(), "go", agent.WithCompactor(parentRunCompactor), agent.WithSink(sink))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "parent-done" {
			t.Fatalf("Text = %q, want parent-done", resp.Text)
		}

		// Parent runs 2 steps -> "parent-run" twice, explicit child runs 1 step -> "explicit-child" once.
		// plain_child and typed_child must never trigger compaction.
		mu.Lock()
		gotCalls := append([]string(nil), invocations...)
		mu.Unlock()
		wantCounts := map[string]int{"parent-run": 2, "explicit-child": 1}
		if len(gotCalls) != 3 {
			t.Fatalf("compactor calls = %v, want 2 parent-run + 1 explicit-child", gotCalls)
		}
		counts := make(map[string]int)
		for _, c := range gotCalls {
			counts[c]++
		}
		for k, want := range wantCounts {
			if counts[k] != want {
				t.Errorf("count[%q] = %d, want %d (all=%v)", k, counts[k], want, gotCalls)
			}
		}

		// Verify child compaction events only came from explicit_child, never plain_child/typed_child.
		var forwardedCompactions []string
		for _, ev := range sink.Events() {
			sub, ok := ev.(agent.SubagentEvent)
			if !ok {
				continue
			}
			if _, ok := sub.Event.(agent.CompactionStart); ok {
				forwardedCompactions = append(forwardedCompactions, sub.Agent)
			}
		}
		if len(forwardedCompactions) != 1 || forwardedCompactions[0] != "explicit_child" {
			t.Fatalf("forwarded child compaction agents = %v, want [explicit_child]", forwardedCompactions)
		}
	})
}

func TestAgent_Compact_S2_ProactivePrefixStabilityAndStorePreservation(t *testing.T) {
	store := &recordingStore{}
	sess := &session.Session{ID: "sess-1", ResourceID: "tenant-1"}
	seeded := []llm.Message{
		llm.UserMessage("old user 0"),
		llm.AssistantMessage("old assistant 0"),
		llm.UserMessage("old user 1"),
		llm.AssistantMessage("old assistant 1"),
	}
	if err := store.Append(context.Background(), *sess, seeded...); err != nil {
		t.Fatalf("seed store: %v", err)
	}

	limits := llm.Limits{ContextWindow: 8192, MaxOutput: 1024}
	model := &limitedScriptModel{
		id:     "compacting-model",
		limits: limits,
		scriptModel: &scriptModel{steps: []step{
			{response: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewToolCallPart(llm.ToolCall{CallID: "call-1", Name: "echo", Input: json.RawMessage(`{"value":"ping"}`)}),
				),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 42, CompletionTokens: 8, TotalTokens: 50},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("final answer"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 30, CompletionTokens: 10, TotalTokens: 40},
			}},
		}},
	}

	var requests []agent.CompactionRequest
	compactor := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
		requests = append(requests, req)
		if req.Step == 0 {
			// Replace the four pre-existing messages with one summary while preserving new prompt.
			compacted := []llm.Message{
				llm.UserMessage("summary(old turns 0..1)"),
				req.Messages[len(req.Messages)-1],
			}
			return agent.CompactionResult{
				Messages:  compacted,
				Compacted: true,
			}, nil
		}
		return agent.CompactionResult{Compacted: false}, nil
	})

	a := mustAgent(t, agent.Config{
		Name:         "assistant",
		Instructions: "static system prompt",
		Model:        model,
		Tools:        []tool.Tool{newEchoTool(t, "echo", nil)},
		Store:        store,
		Compactor:    compactor,
	})

	resp, err := a.Generate(
		context.Background(),
		"new question",
		agent.WithSession(sess.ID, sess.ResourceID),
	)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Text != "final answer" {
		t.Fatalf("Text = %q, want final answer", resp.Text)
	}

	if len(requests) != 2 {
		t.Fatalf("compaction calls = %d, want 2", len(requests))
	}
	// Step 0 request checks.
	req0 := requests[0]
	if req0.Step != 0 || req0.Trigger != agent.CompactionProactive {
		t.Errorf("req0 step/trigger = %d/%q, want 0/proactive", req0.Step, req0.Trigger)
	}
	if req0.Model != "compacting-model" || req0.Limits != limits {
		t.Errorf("req0 model/limits = %q/%+v, want compacting-model/%+v", req0.Model, req0.Limits, limits)
	}
	if req0.LastUsage != (llm.Usage{}) {
		t.Errorf("req0 LastUsage = %+v, want zero", req0.LastUsage)
	}
	if req0.Session == nil || req0.Session.ID != "sess-1" || req0.Session.ResourceID != "tenant-1" {
		t.Errorf("req0 Session = %+v, want sess-1/tenant-1", req0.Session)
	}
	if len(req0.Messages) != 5 {
		t.Fatalf("req0 Messages len = %d, want 5 (4 seeded + 1 input, no instructions)", len(req0.Messages))
	}

	// Step 1 request starts from the compacted prefix + step 0 assistant/tool result.
	req1 := requests[1]
	if req1.Step != 1 || req1.Trigger != agent.CompactionProactive {
		t.Errorf("req1 step/trigger = %d/%q, want 1/proactive", req1.Step, req1.Trigger)
	}
	wantStep0Usage := llm.Usage{PromptTokens: 42, CompletionTokens: 8, TotalTokens: 50}
	if req1.LastUsage != wantStep0Usage {
		t.Errorf("req1 LastUsage = %+v, want %+v", req1.LastUsage, wantStep0Usage)
	}
	if len(req1.Messages) != 4 {
		t.Fatalf("req1 Messages len = %d, want 4 ([summary, new question, tool call, tool result])", len(req1.Messages))
	}
	if req1.Messages[0].Text() != "summary(old turns 0..1)" || req1.Messages[1].Text() != "new question" {
		t.Errorf("req1 prefix = [%q, %q], want compacted prefix", req1.Messages[0].Text(), req1.Messages[1].Text())
	}

	// Model calls see static instructions prepended + active compacted conversation.
	modelCalls := model.Calls()
	if len(modelCalls) != 2 {
		t.Fatalf("model calls = %d, want 2", len(modelCalls))
	}
	if modelCalls[0].Messages[0].Role != llm.RoleSystem || modelCalls[0].Messages[0].Text() != "static system prompt" {
		t.Errorf("model call 0 missing system instructions: %+v", modelCalls[0].Messages[0])
	}
	if len(modelCalls[0].Messages) != 3 || modelCalls[0].Messages[1].Text() != "summary(old turns 0..1)" {
		t.Errorf("model call 0 messages unexpected: %+v", modelCalls[0].Messages)
	}
	if len(modelCalls[1].Messages) != 5 || modelCalls[1].Messages[1].Text() != "summary(old turns 0..1)" {
		t.Errorf("model call 1 prefix drifted: %+v", modelCalls[1].Messages)
	}

	// Response.Messages reflects compacted conversation (system + 4 + final assistant = 6).
	if len(resp.Messages) != 6 {
		t.Fatalf("resp.Messages len = %d, want 6", len(resp.Messages))
	}
	if resp.Messages[1].Text() != "summary(old turns 0..1)" {
		t.Errorf("resp.Messages[1] = %q, want summary", resp.Messages[1].Text())
	}

	// Store preserves all raw historical messages + new raw appends untouched.
	stored := store.Messages()
	if len(stored) != 8 {
		t.Fatalf("stored messages len = %d, want 8 (4 seeded + input + assistant tool call + tool result + final)", len(stored))
	}
	if stored[0].Text() != "old user 0" || stored[3].Text() != "old assistant 1" || stored[4].Text() != "new question" {
		t.Errorf("stored raw transcript mutated: %+v", stored[:5])
	}
	assertNoDanglingToolCalls(t, stored)
}

func TestAgent_Compact_S3_ReactiveContextOverflowRecovery(t *testing.T) {
	overflowErr := &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("prompt too long")}

	t.Run("non-streaming overflow invokes reactive compaction once, runs policy hooks, and keeps compacted prefix", func(t *testing.T) {
		model := &scriptModel{steps: []step{
			{err: overflowErr},
			toolCallStep(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{"value":"v"}`)}),
			finalText("recovered"),
		}}

		var triggers []agent.CompactionTrigger
		var reactiveStepSeen int
		compactor := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			triggers = append(triggers, req.Trigger)
			if req.Trigger == agent.CompactionReactive {
				reactiveStepSeen = req.Step
				return agent.CompactionResult{
					Messages:  []llm.Message{llm.UserMessage("compact:" + req.Messages[0].Text())},
					Compacted: true,
					Usage:     llm.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
				}, nil
			}
			return agent.CompactionResult{Compacted: false}, nil
		})

		var beforeModelMsgs []string
		afterErrCount := 0
		policy := agent.Hooks{
			OnBeforeModel: func(_ context.Context, req *agent.ModelRequest) error {
				beforeModelMsgs = append(beforeModelMsgs, req.Request.Messages[len(req.Request.Messages)-1].Text())
				return nil
			},
			OnAfterModel: func(_ context.Context, res *agent.ModelResult) {
				if res.Err != nil {
					afterErrCount++
				}
			},
		}

		sink := &eventRecorder{}
		a := mustAgent(t, agent.Config{
			Name:      "reactive",
			Model:     model,
			Tools:     []tool.Tool{newEchoTool(t, "echo", nil)},
			Compactor: compactor,
			Policy:    policy,
		})

		resp, err := a.GenerateWith(context.Background(), "huge input", agent.RunOptions{Sink: sink})
		if err != nil {
			t.Fatalf("GenerateWith: %v", err)
		}
		if resp.Text != "recovered" || resp.Steps != 2 {
			t.Fatalf("resp = Text:%q Steps:%d, want recovered / 2", resp.Text, resp.Steps)
		}
		if reactiveStepSeen != 0 {
			t.Errorf("reactive step = %d, want 0", reactiveStepSeen)
		}
		wantTriggers := []agent.CompactionTrigger{
			agent.CompactionProactive,
			agent.CompactionReactive,
			agent.CompactionProactive,
		}
		if len(triggers) != len(wantTriggers) {
			t.Fatalf("triggers = %v, want %v", triggers, wantTriggers)
		}
		for i := range wantTriggers {
			if triggers[i] != wantTriggers[i] {
				t.Errorf("triggers[%d] = %q, want %q", i, triggers[i], wantTriggers[i])
			}
		}
		// BeforeModel saw: "huge input" -> retry "compact:huge input" -> step 1 tool result "v".
		if len(beforeModelMsgs) != 3 || beforeModelMsgs[0] != "huge input" || beforeModelMsgs[1] != "compact:huge input" {
			t.Errorf("BeforeModel saw %v, want retry on compacted input", beforeModelMsgs)
		}
		if afterErrCount != 1 {
			t.Errorf("AfterModel error count = %d, want 1", afterErrCount)
		}
		// Ensure compacted prefix persisted into step 1 model call.
		if got := model.Calls()[2].Messages[0].Text(); got != "compact:huge input" {
			t.Errorf("step 1 message[0] = %q, want compact:huge input", got)
		}
		// Single StepStart{0} / StepEnd{0} despite reactive retry.
		var stepStarts, stepEnds int
		for _, ev := range sink.Events() {
			switch e := ev.(type) {
			case agent.StepStart:
				if e.Step == 0 {
					stepStarts++
				}
			case agent.StepEnd:
				if e.Step == 0 {
					stepEnds++
				}
			}
		}
		if stepStarts != 1 || stepEnds != 1 {
			t.Errorf("step 0 brackets = %d starts / %d ends, want 1/1", stepStarts, stepEnds)
		}
	})

	t.Run("streaming overflow before visible deltas retries via Stream open and Recv", func(t *testing.T) {
		cases := []struct {
			name      string
			firstStep scriptedStreamStep
		}{
			{
				name:      "error on Stream open",
				firstStep: scriptedStreamStep{openErr: overflowErr},
			},
			{
				name: "error after MessageStart and empty PartStart before visible deltas",
				firstStep: scriptedStreamStep{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "m1", Model: "stream-retry"},
						llm.ProviderEvent{Provider: "test", Raw: json.RawMessage(`{"meta":true}`)},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
					},
					recvErr: overflowErr,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				model := &scriptedStreamModel{
					steps: []scriptedStreamStep{
						tc.firstStep,
						{
							events: []llm.StreamEvent{
								llm.MessageStart{ID: "m2", Model: "stream-retry"},
								llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
								llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "ok-after-compact"},
								llm.PartEnd{Index: 0},
								llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
							},
						},
					},
				}
				reactiveCalls := 0
				compactor := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
					if req.Trigger == agent.CompactionReactive {
						reactiveCalls++
						return agent.CompactionResult{
							Messages:  []llm.Message{llm.UserMessage("short")},
							Compacted: true,
						}, nil
					}
					return agent.CompactionResult{Compacted: false}, nil
				})
				a := mustAgent(t, agent.Config{Name: "stream-reactive", Model: model, Compactor: compactor})
				run, err := a.Stream(context.Background(), "long prompt")
				if err != nil {
					t.Fatalf("Stream: %v", err)
				}
				for range run.Events() {
				}
				resp, err := run.Wait(context.Background())
				if err != nil {
					t.Fatalf("Wait: %v", err)
				}
				if resp.Text != "ok-after-compact" {
					t.Errorf("Text = %q, want ok-after-compact", resp.Text)
				}
				if reactiveCalls != 1 || model.CallCount() != 2 {
					t.Errorf("reactiveCalls=%d modelCalls=%d, want 1 and 2", reactiveCalls, model.CallCount())
				}
			})
		}
	})

	t.Run("streaming overflow after visible deltas fails immediately even with nil Sink", func(t *testing.T) {
		visibleCases := []struct {
			name   string
			events []llm.StreamEvent
		}{
			{
				name: "after TextDelta",
				events: []llm.StreamEvent{
					llm.MessageStart{ID: "m1", Model: "stream-retry"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
					llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial"},
				},
			},
			{
				name: "after ThinkingDelta",
				events: []llm.StreamEvent{
					llm.MessageStart{ID: "m1", Model: "stream-retry"},
					llm.PartStart{Index: 0, Part: llm.NewReasoningPart("")},
					llm.PartDelta{Index: 0, Kind: llm.PartTypeReasoning, Text: "thought"},
				},
			},
			{
				name: "after ToolCallDelta",
				events: []llm.StreamEvent{
					llm.MessageStart{ID: "m1", Model: "stream-retry"},
					llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{})},
					llm.PartDelta{Index: 0, Kind: llm.PartTypeToolCall, Call: &llm.ToolCallDelta{
						CallID: "c1", Name: "echo", InputFragment: "{",
					}},
				},
			},
		}

		for _, tc := range visibleCases {
			for _, useStream := range []bool{false, true} {
				mode := "GenerateWith-nil-sink"
				if useStream {
					mode = "Stream"
				}
				t.Run(tc.name+"/"+mode, func(t *testing.T) {
					model := &scriptedStreamModel{
						steps: []scriptedStreamStep{
							{events: tc.events, recvErr: overflowErr},
							{events: []llm.StreamEvent{llm.PartStart{Index: 0, Part: llm.NewTextPart("must-not-retry")}}},
						},
					}
					reactiveCalls := 0
					compactor := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
						if req.Trigger == agent.CompactionReactive {
							reactiveCalls++
							return agent.CompactionResult{
								Messages:  []llm.Message{llm.UserMessage("shorter")},
								Compacted: true,
							}, nil
						}
						return agent.CompactionResult{Compacted: false}, nil
					})
					a := mustAgent(t, agent.Config{Name: "no-reactive-after-delta", Model: model, Compactor: compactor})

					var err error
					if useStream {
						run, startErr := a.Stream(context.Background(), "go")
						if startErr != nil {
							t.Fatalf("Stream: %v", startErr)
						}
						for range run.Events() {
						}
						_, err = run.Wait(context.Background())
					} else {
						_, err = a.Generate(context.Background(), "go")
					}
					if !errors.Is(err, overflowErr) {
						t.Fatalf("err = %v, want %v", err, overflowErr)
					}
					if reactiveCalls != 0 {
						t.Errorf("reactiveCalls = %d, want 0 after visible deltas", reactiveCalls)
					}
					if model.CallCount() != 1 {
						t.Errorf("model CallCount = %d, want 1", model.CallCount())
					}
				})
			}
		}
	})

	t.Run("compacted false or second overflow does not retry again or loop", func(t *testing.T) {
		// Case 1: reactive returns Compacted: false.
		model1 := &scriptModel{steps: []step{
			{err: overflowErr},
			finalText("unused"),
		}}
		reactive1 := 0
		compactor1 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if req.Trigger == agent.CompactionReactive {
				reactive1++
			}
			return agent.CompactionResult{Compacted: false}, nil
		})
		a1 := mustAgent(t, agent.Config{Name: "noop-reactive", Model: model1, Compactor: compactor1})
		if _, err := a1.Generate(context.Background(), "go"); !errors.Is(err, overflowErr) {
			t.Fatalf("case 1 err = %v, want overflowErr", err)
		}
		if reactive1 != 1 || model1.CallCount() != 1 {
			t.Errorf("case 1 reactive=%d calls=%d, want 1 and 1", reactive1, model1.CallCount())
		}

		// Case 2: second overflow on retry fails without second reactive compaction.
		secondOverflow := &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("still too long")}
		model2 := &scriptModel{steps: []step{
			{err: overflowErr},
			{err: secondOverflow},
			finalText("unused"),
		}}
		reactive2 := 0
		compactor2 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if req.Trigger == agent.CompactionReactive {
				reactive2++
				return agent.CompactionResult{
					Messages:  []llm.Message{llm.UserMessage("smaller")},
					Compacted: true,
				}, nil
			}
			return agent.CompactionResult{Compacted: false}, nil
		})
		a2 := mustAgent(t, agent.Config{Name: "double-overflow", Model: model2, Compactor: compactor2})
		if _, err := a2.Generate(context.Background(), "go"); !errors.Is(err, secondOverflow) {
			t.Fatalf("case 2 err = %v, want secondOverflow", err)
		}
		if reactive2 != 1 || model2.CallCount() != 2 {
			t.Errorf("case 2 reactive=%d calls=%d, want 1 and 2", reactive2, model2.CallCount())
		}
	})

	t.Run("non-overflow error never invokes reactive compaction; retry after reactive works with RetryPolicy; wrapped overflow error works", func(t *testing.T) {
		wrappedModel := &scriptModel{steps: []step{
			{err: errors.Join(errors.New("adapter"), overflowErr)},
			finalText("wrapped-ok"),
		}}
		wrappedReactive := 0
		aWrapped := mustAgent(t, agent.Config{
			Name:  "wrapped-overflow",
			Model: wrappedModel,
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					wrappedReactive++
					return agent.CompactionResult{
						Messages:  []llm.Message{llm.UserMessage("compact")},
						Compacted: true,
					}, nil
				}
				return agent.CompactionResult{}, nil
			}),
		})
		wrappedResp, err := aWrapped.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("wrapped Generate: %v", err)
		}
		if wrappedResp.Text != "wrapped-ok" || wrappedReactive != 1 || wrappedModel.CallCount() != 2 {
			t.Fatalf("wrapped Text=%q reactive=%d calls=%d, want wrapped-ok / 1 / 2", wrappedResp.Text, wrappedReactive, wrappedModel.CallCount())
		}

		rateErr := &llm.Error{Kind: llm.KindRateLimit, RetryAfter: time.Millisecond}
		// Non-overflow failure alone does not call reactive compaction.
		invalidModel := &scriptModel{steps: []step{{err: &llm.Error{Kind: llm.KindInvalid}}}}
		reactiveNonOverflow := 0
		aInvalid := mustAgent(t, agent.Config{
			Name:  "non-overflow",
			Model: invalidModel,
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					reactiveNonOverflow++
				}
				return agent.CompactionResult{}, nil
			}),
		})
		if _, err := aInvalid.Generate(context.Background(), "go"); err == nil || reactiveNonOverflow != 0 {
			t.Fatalf("non-overflow reactiveCalls = %d, want 0 (err=%v)", reactiveNonOverflow, err)
		}

		// Overflow -> reactive compact -> retry hits transient RateLimit -> RetryPolicy recovers.
		model := &scriptModel{steps: []step{
			{err: overflowErr},
			{err: rateErr},
			finalText("ok"),
		}}
		reactiveCount := 0
		a := mustAgent(t, agent.Config{
			Name:  "reactive-then-transient",
			Model: model,
			Retry: agent.RetryPolicy{MaxAttempts: 2, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					reactiveCount++
					return agent.CompactionResult{
						Messages:  []llm.Message{llm.UserMessage("compact")},
						Compacted: true,
					}, nil
				}
				return agent.CompactionResult{Compacted: false}, nil
			}),
		})
		resp, err := a.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "ok" || reactiveCount != 1 || model.CallCount() != 3 {
			t.Fatalf("Text=%q reactive=%d calls=%d, want ok / 1 / 3", resp.Text, reactiveCount, model.CallCount())
		}
	})
}

func TestAgent_Compact_S4_FailClosedValidationIsolationAndPanics(t *testing.T) {
	t.Run("mutation of input or returned slice never corrupts runner conversation or session or store", func(t *testing.T) {
		store := &recordingStore{}
		sess := &session.Session{ID: "orig-sess", ResourceID: "orig-tenant"}

		// 1. Mutate req.Messages and req.Session, return Compacted: false.
		var modelSession session.Session
		var hasModelSession bool
		model1 := &scriptModel{steps: []step{{
			run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
				modelSession, hasModelSession = session.FromContext(ctx)
				return &llm.Response{
					Message:      llm.AssistantMessage("done-1"),
					FinishReason: llm.FinishReasonStop,
				}, nil
			},
		}}}
		noopMutator := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			req.Session.ID = "mutated-sess"
			req.Session.ResourceID = "mutated-tenant"
			req.Messages[0].Role = llm.RoleAssistant
			req.Messages[0].Content[0].(*llm.TextPart).Text = "mutated"
			return agent.CompactionResult{Compacted: false}, nil
		})
		a1 := mustAgent(t, agent.Config{Name: "iso1", Model: model1, Store: store, Compactor: noopMutator})
		resp1, err := a1.Generate(context.Background(), "original", agent.WithSession(sess.ID, sess.ResourceID))
		if err != nil {
			t.Fatalf("Generate 1: %v", err)
		}
		if got := model1.Calls()[0].Messages[0]; got.Role != llm.RoleUser || got.Text() != "original" {
			t.Errorf("model saw mutated message: %+v", got)
		}
		if !hasModelSession || modelSession != *sess {
			t.Errorf("model context session = (%+v, %v), want (%+v, true)", modelSession, hasModelSession, *sess)
		}
		if resp1.Messages[0].Text() != "original" {
			t.Errorf("resp1 saw mutated message: %+v", resp1.Messages[0])
		}
		if store.Messages()[0].Text() != "original" {
			t.Errorf("store saw mutated message: %+v", store.Messages()[0])
		}
		recordedSessions := store.Sessions()
		if len(recordedSessions) != 2 {
			t.Fatalf("store recorded %d append sessions, want 2", len(recordedSessions))
		}
		for i, gotSess := range recordedSessions {
			if gotSess != *sess {
				t.Errorf("append[%d] session = %+v, want %+v", i, gotSess, *sess)
			}
		}

		// 2. Return Compacted: true with caller-owned slice/parts, then mutate them before step 1.
		returnedPart := llm.NewTextPart("compacted-msg")
		returnedSlice := []llm.Message{{Role: llm.RoleUser, Content: []llm.Part{returnedPart}}}
		mutatingTool := tool.MustNew(tool.Config[struct{}, string]{
			ID: "mutate",
			Execute: func(context.Context, struct{}) (string, error) {
				returnedPart.Text = "POST-RETURN-CORRUPTED"
				returnedSlice[0] = llm.AssistantMessage("replaced")
				return "ok", nil
			},
		})
		model2 := &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "c1", Name: "mutate", Input: json.RawMessage(`{}`)}),
			finalText("done-2"),
		}}
		compactor2 := agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			if req.Step == 0 {
				return agent.CompactionResult{Messages: returnedSlice, Compacted: true}, nil
			}
			// On step 1, verify runner's conversation still holds uncorrupted compacted message.
			if req.Messages[0].Text() != "compacted-msg" {
				t.Errorf("step 1 conversation was mutated post-return: %+v", req.Messages[0])
			}
			return agent.CompactionResult{Compacted: false}, nil
		})
		a2 := mustAgent(t, agent.Config{Name: "iso2", Model: model2, Tools: []tool.Tool{mutatingTool}, Compactor: compactor2})
		resp2, err := a2.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate 2: %v", err)
		}
		if resp2.Messages[0].Text() != "compacted-msg" {
			t.Errorf("resp2[0] = %q, want compacted-msg", resp2.Messages[0].Text())
		}
	})

	t.Run("compactor error aborts fail-closed proactively and reactively with paired events", func(t *testing.T) {
		compactBoom := errors.New("compactor failed")

		// Proactive error -> 0 model calls.
		m1 := &scriptModel{steps: []step{finalText("unused")}}
		s1 := &eventRecorder{}
		a1 := mustAgent(t, agent.Config{
			Name:  "err-proactive",
			Model: m1,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				return agent.CompactionResult{}, compactBoom
			}),
		})
		_, err := a1.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: s1})
		if !errors.Is(err, compactBoom) {
			t.Fatalf("proactive err = %v, want compactBoom", err)
		}
		if m1.CallCount() != 0 {
			t.Errorf("proactive model calls = %d, want 0", m1.CallCount())
		}
		assertCompactionEndError(t, s1.Events(), agent.CompactionProactive, compactBoom)

		// Reactive error -> 1 model call, 0 retries.
		m2 := &scriptModel{steps: []step{
			{err: &llm.Error{Kind: llm.KindContextOverflow}},
			finalText("unused"),
		}}
		s2 := &eventRecorder{}
		a2 := mustAgent(t, agent.Config{
			Name:  "err-reactive",
			Model: m2,
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					return agent.CompactionResult{}, compactBoom
				}
				return agent.CompactionResult{}, nil
			}),
		})
		_, err = a2.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: s2})
		if !errors.Is(err, compactBoom) {
			t.Fatalf("reactive err = %v, want compactBoom", err)
		}
		if m2.CallCount() != 1 {
			t.Errorf("reactive model calls = %d, want 1", m2.CallCount())
		}
		assertCompactionEndError(t, s2.Events(), agent.CompactionReactive, compactBoom)
	})

	t.Run("compactor panic and nil CompactorFunc recover cleanly as PanicError", func(t *testing.T) {
		// Proactive panic in Generate.
		m1 := &scriptModel{steps: []step{finalText("unused")}}
		s1 := &eventRecorder{}
		a1 := mustAgent(t, agent.Config{
			Name:  "panic-pro",
			Model: m1,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				panic("compactor boom")
			}),
		})
		_, err := a1.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: s1})
		var panicErr *agent.PanicError
		if !errors.As(err, &panicErr) || !strings.Contains(panicErr.Error(), "compactor boom") {
			t.Fatalf("err = %T %v, want *agent.PanicError(compactor boom)", err, err)
		}
		if m1.CallCount() != 0 {
			t.Errorf("model calls = %d, want 0", m1.CallCount())
		}
		assertCompactionEndPanic(t, s1.Events(), agent.CompactionProactive)

		// CompactorFunc(nil) also fails closed with *PanicError and 0 model calls.
		mNil := &scriptModel{steps: []step{finalText("unused")}}
		aNil := mustAgent(t, agent.Config{
			Name:      "panic-nil-func",
			Model:     mNil,
			Compactor: agent.CompactorFunc(nil),
		})
		_, err = aNil.Generate(context.Background(), "go")
		if !errors.As(err, &panicErr) {
			t.Fatalf("nil CompactorFunc err = %T %v, want *agent.PanicError", err, err)
		}
		if mNil.CallCount() != 0 {
			t.Errorf("nil CompactorFunc model calls = %d, want 0", mNil.CallCount())
		}

		// Proactive panic on Stream completes RunEnd cleanly.
		mStream := &scriptModel{steps: []step{finalText("unused")}}
		aStream := mustAgent(t, agent.Config{
			Name:  "panic-stream",
			Model: mStream,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				panic("stream compactor boom")
			}),
		})
		run, err := aStream.Stream(context.Background(), "go")
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		var streamEvents []agent.Event
		for ev := range run.Events() {
			streamEvents = append(streamEvents, ev)
		}
		_, err = run.Wait(context.Background())
		if !errors.As(err, &panicErr) {
			t.Fatalf("stream wait err = %T %v, want *agent.PanicError", err, err)
		}
		assertCompactionEndPanic(t, streamEvents, agent.CompactionProactive)

		// Reactive panic -> 1 model call, 0 retries.
		mReact := &scriptModel{steps: []step{
			{err: &llm.Error{Kind: llm.KindContextOverflow}},
			finalText("unused"),
		}}
		sReact := &eventRecorder{}
		aReact := mustAgent(t, agent.Config{
			Name:  "panic-react",
			Model: mReact,
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					panic("reactive boom")
				}
				return agent.CompactionResult{}, nil
			}),
		})
		_, err = aReact.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: sReact})
		if !errors.As(err, &panicErr) || !strings.Contains(panicErr.Error(), "reactive boom") {
			t.Fatalf("reactive panic err = %T %v, want *agent.PanicError(reactive boom)", err, err)
		}
		if mReact.CallCount() != 1 {
			t.Errorf("reactive panic model calls = %d, want 1", mReact.CallCount())
		}
		assertCompactionEndPanic(t, sReact.Events(), agent.CompactionReactive)

		// ModelID() or Info() panic during request construction must still emit paired CompactionEnd.
		for _, mode := range []string{"model_id", "info"} {
			t.Run("model_"+mode+"_panic_pairs_events", func(t *testing.T) {
				panicModel := &panickingMetaModel{panicIn: mode}
				sMeta := &eventRecorder{}
				aMeta := mustAgent(t, agent.Config{
					Name:  "panic-meta-" + mode,
					Model: panicModel,
					Compactor: agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
						return agent.CompactionResult{}, nil
					}),
				})
				_, err := aMeta.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: sMeta})
				var pErr *agent.PanicError
				if !errors.As(err, &pErr) || !strings.Contains(pErr.Error(), mode+" boom") {
					t.Fatalf("%s panic err = %T %v, want *agent.PanicError(%s boom)", mode, err, err, mode)
				}
				assertCompactionEndPanic(t, sMeta.Events(), agent.CompactionProactive)
			})
		}
	})

	t.Run("invalid compacted transcripts fail closed before model call", func(t *testing.T) {
		var typedNilText *llm.TextPart
		invalidTranscripts := []struct {
			name     string
			messages []llm.Message
			wantErr  error
		}{
			{
				name:     "nil messages",
				messages: nil,
				wantErr:  llm.ErrInvalidMessage,
			},
			{
				name:     "empty messages",
				messages: []llm.Message{},
				wantErr:  llm.ErrInvalidMessage,
			},
			{
				name: "orphaned tool result without preceding call",
				messages: []llm.Message{
					llm.ToolResultsMessage(llm.ToolResult{CallID: "orphan", Name: "echo", Status: llm.ToolStatusCompleted, Content: []llm.Part{llm.NewTextPart("ok")}}),
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "assistant tool call followed by user text without result",
				messages: []llm.Message{
					llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)})),
					llm.UserMessage("forgot tool result"),
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "trailing unresolved local tool call",
				messages: []llm.Message{
					llm.UserMessage("hi"),
					llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)})),
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "empty message content",
				messages: []llm.Message{
					llm.UserMessage(""),
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "empty text part",
				messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.Part{llm.NewTextPart("")}},
				},
				wantErr: llm.ErrInvalidPart,
			},
			{
				name: "nil part interface",
				messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.Part{nil}},
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "typed nil part pointer",
				messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.Part{typedNilText}},
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "typed nil nested part inside tool result",
				messages: []llm.Message{
					llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)})),
					llm.ToolResultsMessage(llm.ToolResult{CallID: "c1", Name: "echo", Status: llm.ToolStatusCompleted, Content: []llm.Part{typedNilText}}),
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "invalid role",
				messages: []llm.Message{
					{Role: llm.Role("bogus"), Content: []llm.Part{llm.NewTextPart("hi")}},
				},
				wantErr: llm.ErrInvalidMessage,
			},
			{
				name: "tool call part inside user message",
				messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.Part{llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)})}},
				},
				wantErr: llm.ErrInvalidPart,
			},
		}

		for _, tc := range invalidTranscripts {
			t.Run("proactive/"+tc.name, func(t *testing.T) {
				m := &scriptModel{steps: []step{finalText("must-not-run")}}
				sink := &eventRecorder{}
				a := mustAgent(t, agent.Config{
					Name:  "invalid-proactive",
					Model: m,
					Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
						return agent.CompactionResult{Messages: tc.messages, Compacted: true}, nil
					}),
				})
				_, err := a.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: sink})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if m.CallCount() != 0 {
					t.Errorf("model calls = %d, want 0", m.CallCount())
				}
				assertCompactionEndError(t, sink.Events(), agent.CompactionProactive, tc.wantErr)
			})

			t.Run("reactive/"+tc.name, func(t *testing.T) {
				m := &scriptModel{steps: []step{
					{err: &llm.Error{Kind: llm.KindContextOverflow}},
					finalText("must-not-retry"),
				}}
				sink := &eventRecorder{}
				a := mustAgent(t, agent.Config{
					Name:  "invalid-reactive",
					Model: m,
					Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
						if req.Trigger == agent.CompactionReactive {
							return agent.CompactionResult{Messages: tc.messages, Compacted: true}, nil
						}
						return agent.CompactionResult{Compacted: false}, nil
					}),
				})
				_, err := a.GenerateWith(context.Background(), "go", agent.RunOptions{Sink: sink})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if m.CallCount() != 1 {
					t.Errorf("model calls = %d, want 1 (no retry with invalid transcript)", m.CallCount())
				}
				assertCompactionEndError(t, sink.Events(), agent.CompactionReactive, tc.wantErr)
			})
		}
	})
}

func TestAgent_Compact_S5_EventsAndBudgetRollup(t *testing.T) {
	t.Run("paired CompactionStart and CompactionEnd order and fields across Generate and Stream", func(t *testing.T) {
		uPro := llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10, CachedTokens: 2}
		uReact := llm.Usage{PromptTokens: 11, CompletionTokens: 4, TotalTokens: 15, ReasoningTokens: 1}
		uModel := llm.Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25}

		makeModel := func() *scriptModel {
			return &scriptModel{steps: []step{
				{err: &llm.Error{Kind: llm.KindContextOverflow}},
				{response: &llm.Response{
					Message:      llm.AssistantMessage("ok"),
					FinishReason: llm.FinishReasonStop,
					Usage:        uModel,
				}},
			}}
		}
		makeCompactor := func() agent.Compactor {
			return agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionProactive {
					return agent.CompactionResult{Compacted: false, Usage: uPro}, nil
				}
				return agent.CompactionResult{
					Messages:  []llm.Message{llm.UserMessage("compact")},
					Compacted: true,
					Usage:     uReact,
				}, nil
			})
		}

		for _, useStream := range []bool{false, true} {
			name := "GenerateWith"
			if useStream {
				name = "Stream"
			}
			t.Run(name, func(t *testing.T) {
				model := makeModel()
				a := mustAgent(t, agent.Config{Name: "events", Model: model, Compactor: makeCompactor()})
				var events []agent.Event
				var resp *agent.Response
				var err error
				input := []llm.Message{llm.UserMessage("m1"), llm.AssistantMessage("m2"), llm.UserMessage("m3")}

				if useStream {
					run, startErr := a.StreamMessages(context.Background(), input)
					if startErr != nil {
						t.Fatalf("StreamMessages: %v", startErr)
					}
					for ev := range run.Events() {
						events = append(events, ev)
					}
					resp, err = run.Wait(context.Background())
				} else {
					sink := &eventRecorder{}
					resp, err = a.GenerateMessagesWith(context.Background(), input, agent.RunOptions{Sink: sink})
					events = sink.Events()
				}
				if err != nil {
					t.Fatalf("run failed: %v", err)
				}

				// Expected combined usage: uPro + uReact + uModel.
				wantUsage := llm.Usage{
					PromptTokens:     38,
					CompletionTokens: 12,
					TotalTokens:      50,
					CachedTokens:     2,
					ReasoningTokens:  1,
				}
				if resp.Usage != wantUsage {
					t.Fatalf("resp.Usage = %+v, want %+v", resp.Usage, wantUsage)
				}

				// Inspect exact event pairing & ordering.
				var compactSeq []string
				var starts []agent.CompactionStart
				var ends []agent.CompactionEnd
				for _, ev := range events {
					switch e := ev.(type) {
					case agent.StepStart:
						compactSeq = append(compactSeq, "StepStart")
					case agent.CompactionStart:
						starts = append(starts, e)
						compactSeq = append(compactSeq, "CompactionStart:"+string(e.Trigger))
					case agent.CompactionEnd:
						ends = append(ends, e)
						compactSeq = append(compactSeq, "CompactionEnd:"+string(e.Trigger))
					case agent.StepEnd:
						compactSeq = append(compactSeq, "StepEnd")
					}
				}
				wantSeq := []string{
					"StepStart",
					"CompactionStart:proactive",
					"CompactionEnd:proactive",
					"CompactionStart:reactive",
					"CompactionEnd:reactive",
					"StepEnd",
				}
				if len(compactSeq) != len(wantSeq) {
					t.Fatalf("event sequence = %v, want %v", compactSeq, wantSeq)
				}
				for i := range wantSeq {
					if compactSeq[i] != wantSeq[i] {
						t.Errorf("seq[%d] = %q, want %q (all=%v)", i, compactSeq[i], wantSeq[i], compactSeq)
					}
				}
				if len(starts) != 2 || len(ends) != 2 {
					t.Fatalf("starts=%d ends=%d, want 2/2", len(starts), len(ends))
				}
				if starts[0] != (agent.CompactionStart{Step: 0, Trigger: agent.CompactionProactive, MessagesBefore: 3}) {
					t.Errorf("start[0] = %+v", starts[0])
				}
				if ends[0] != (agent.CompactionEnd{
					Step: 0, Trigger: agent.CompactionProactive, MessagesBefore: 3, MessagesAfter: 3,
					Compacted: false, Usage: uPro, Err: nil,
				}) {
					t.Errorf("end[0] = %+v", ends[0])
				}
				if starts[1] != (agent.CompactionStart{Step: 0, Trigger: agent.CompactionReactive, MessagesBefore: 3}) {
					t.Errorf("start[1] = %+v", starts[1])
				}
				if ends[1] != (agent.CompactionEnd{
					Step: 0, Trigger: agent.CompactionReactive, MessagesBefore: 3, MessagesAfter: 1,
					Compacted: true, Usage: uReact, Err: nil,
				}) {
					t.Errorf("end[1] = %+v", ends[1])
				}
			})
		}
	})

	t.Run("MaxTotalTokens exceeded by proactive or reactive compaction halts execution", func(t *testing.T) {
		// Proactive budget exhaustion stops before model call.
		mPro := &scriptModel{steps: []step{finalText("unused")}}
		sPro := &eventRecorder{}
		aPro := mustAgent(t, agent.Config{
			Name:  "budget-pro",
			Model: mPro,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				return agent.CompactionResult{
					Messages:  []llm.Message{llm.UserMessage("compact")},
					Compacted: true,
					Usage:     llm.Usage{PromptTokens: 60, CompletionTokens: 40, TotalTokens: 100},
				}, nil
			}),
		})
		respPro, err := aPro.GenerateWith(context.Background(), "go", agent.RunOptions{
			Sink:   sPro,
			Budget: agent.Budget{MaxTotalTokens: 50},
		})
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("proactive budget err = %v, want ErrBudgetExceeded", err)
		}
		if mPro.CallCount() != 0 {
			t.Errorf("proactive budget model calls = %d, want 0", mPro.CallCount())
		}
		if respPro == nil || respPro.Usage.TotalTokens != 100 {
			t.Errorf("proactive partial resp = %+v, want TotalTokens=100", respPro)
		}

		// Reactive budget exhaustion stops before retry model call.
		mReact := &scriptModel{steps: []step{
			{err: &llm.Error{Kind: llm.KindContextOverflow}},
			finalText("unused-retry"),
		}}
		sReact := &eventRecorder{}
		aReact := mustAgent(t, agent.Config{
			Name:  "budget-react",
			Model: mReact,
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					return agent.CompactionResult{
						Messages:  []llm.Message{llm.UserMessage("compact")},
						Compacted: true,
						Usage:     llm.Usage{TotalTokens: 100},
					}, nil
				}
				return agent.CompactionResult{Compacted: false}, nil
			}),
		})
		respReact, err := aReact.GenerateWith(context.Background(), "go", agent.RunOptions{
			Sink:   sReact,
			Budget: agent.Budget{MaxTotalTokens: 50},
		})
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("reactive budget err = %v, want ErrBudgetExceeded", err)
		}
		if mReact.CallCount() != 1 {
			t.Errorf("reactive budget model calls = %d, want 1", mReact.CallCount())
		}
		if respReact == nil || respReact.Usage.TotalTokens != 100 {
			t.Errorf("reactive partial resp = %+v, want TotalTokens=100", respReact)
		}
		if len(respReact.Messages) == 0 || respReact.Messages[0].Text() != "compact" {
			t.Errorf("reactive partial resp Messages = %+v, want compacted transcript", respReact.Messages)
		}
	})

	t.Run("shared parent-child budget aggregates child compaction usage and enforces ceiling", func(t *testing.T) {
		// 1. Roll-up under budget succeeds and sums all usages without double counting.
		childModel := &scriptModel{steps: []step{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("child-ok"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
			},
		}}}
		child := mustAgent(t, agent.Config{
			Name:  "child",
			Model: childModel,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				return agent.CompactionResult{
					Compacted: false,
					Usage:     llm.Usage{PromptTokens: 12, CompletionTokens: 3, TotalTokens: 15},
				}, nil
			}),
		})
		parentModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)})),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("parent-ok"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
			}},
		}}
		parent := mustAgent(t, agent.Config{
			Name:  "parent",
			Model: parentModel,
			Tools: []tool.Tool{child.AsTool()},
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Step == 0 {
					return agent.CompactionResult{Usage: llm.Usage{PromptTokens: 4, CompletionTokens: 1, TotalTokens: 5}}, nil
				}
				return agent.CompactionResult{}, nil
			}),
		})

		resp, err := parent.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxTotalTokens: 100}))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		// Total: parent compact (5) + parent step0 (10) + child compact (15) + child model (20) + parent step1 (10) = 60.
		if resp.Usage.TotalTokens != 60 || resp.Usage.PromptTokens != 36 || resp.Usage.CompletionTokens != 24 {
			t.Fatalf("Usage = %+v, want Total=60 Prompt=36 Completion=24", resp.Usage)
		}

		// 2. Child compaction usage exceeding parent's shared budget aborts child before child model call.
		mChildBlocked := &scriptModel{steps: []step{finalText("should-not-run")}}
		childOver := mustAgent(t, agent.Config{
			Name:  "child_over",
			Model: mChildBlocked,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				return agent.CompactionResult{Usage: llm.Usage{TotalTokens: 35}}, nil
			}),
		})
		parent2 := mustAgent(t, agent.Config{
			Name: "parent2",
			Model: &scriptModel{steps: []step{
				{response: &llm.Response{
					Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "child_over", Input: json.RawMessage(`{"prompt":"go"}`)})),
					FinishReason: llm.FinishReasonTool,
					Usage:        llm.Usage{TotalTokens: 10},
				}},
				finalText("unused"),
			}},
			Tools: []tool.Tool{childOver.AsTool()},
		})
		sink := &eventRecorder{}
		_, err = parent2.GenerateWith(context.Background(), "go", agent.RunOptions{
			Sink:   sink,
			Budget: agent.Budget{MaxTotalTokens: 40},
		})
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("shared budget err = %v, want ErrBudgetExceeded", err)
		}
		if mChildBlocked.CallCount() != 0 {
			t.Errorf("child model calls = %d, want 0 after compaction exceeded shared budget", mChildBlocked.CallCount())
		}

		// 3. IsolateBudget prevents child compaction usage from hitting parent budget or rolling up.
		mChildIso := &scriptModel{steps: []step{finalText("iso-ok")}}
		childIso := mustAgent(t, agent.Config{
			Name:  "child_iso",
			Model: mChildIso,
			Compactor: agent.CompactorFunc(func(context.Context, agent.CompactionRequest) (agent.CompactionResult, error) {
				return agent.CompactionResult{Usage: llm.Usage{TotalTokens: 500}}, nil
			}),
		})
		parentIso := mustAgent(t, agent.Config{
			Name: "parent_iso",
			Model: &scriptModel{steps: []step{
				{response: &llm.Response{
					Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "child_iso", Input: json.RawMessage(`{"prompt":"go"}`)})),
					FinishReason: llm.FinishReasonTool,
					Usage:        llm.Usage{TotalTokens: 10},
				}},
				{response: &llm.Response{
					Message:      llm.AssistantMessage("done"),
					FinishReason: llm.FinishReasonStop,
					Usage:        llm.Usage{TotalTokens: 10},
				}},
			}},
			Tools: []tool.Tool{childIso.AsToolWith(agent.AsToolConfig{IsolateBudget: true})},
		})
		respIso, err := parentIso.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxTotalTokens: 40}))
		if err != nil {
			t.Fatalf("isolated Generate: %v", err)
		}
		if respIso.Usage.TotalTokens != 20 {
			t.Fatalf("isolated Usage.TotalTokens = %d, want 20", respIso.Usage.TotalTokens)
		}
	})

	t.Run("context cancellation and duration budget during compaction abort cleanly", func(t *testing.T) {
		// Caller cancellation cause inside compactor.
		stopCause := errors.New("caller aborted compaction")
		ctx, cancel := context.WithCancelCause(context.Background())
		mCancel := &scriptModel{steps: []step{finalText("unused")}}
		sCancel := &eventRecorder{}
		aCancel := mustAgent(t, agent.Config{
			Name:  "cancel-compact",
			Model: mCancel,
			Compactor: agent.CompactorFunc(func(ctx context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
				cancel(stopCause)
				return agent.CompactionResult{}, ctx.Err()
			}),
		})
		_, err := aCancel.GenerateWith(ctx, "go", agent.RunOptions{Sink: sCancel})
		if !errors.Is(err, stopCause) {
			t.Fatalf("cancel err = %v, want stopCause", err)
		}
		if errors.Is(err, agent.ErrBudgetExceeded) {
			t.Errorf("caller cancel misreported as ErrBudgetExceeded: %v", err)
		}
		if mCancel.CallCount() != 0 {
			t.Errorf("model calls = %d, want 0", mCancel.CallCount())
		}
		assertCompactionEndError(t, sCancel.Events(), agent.CompactionProactive, stopCause)

		// Duration budget expires while waiting inside compactor -> ErrBudgetExceeded.
		mDur := &scriptModel{steps: []step{finalText("unused")}}
		sDur := &eventRecorder{}
		var durEntered bool
		aDur := mustAgent(t, agent.Config{
			Name:  "duration-compact",
			Model: mDur,
			Compactor: agent.CompactorFunc(func(ctx context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
				durEntered = true
				<-ctx.Done()
				return agent.CompactionResult{}, ctx.Err()
			}),
		})
		_, err = aDur.GenerateWith(context.Background(), "go", agent.RunOptions{
			Sink:   sDur,
			Budget: agent.Budget{MaxDuration: 50 * time.Millisecond},
		})
		if !durEntered {
			t.Fatal("duration budget expired before compactor callback was entered")
		}
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("duration err = %v, want ErrBudgetExceeded", err)
		}
		if mDur.CallCount() != 0 {
			t.Errorf("model calls = %d, want 0", mDur.CallCount())
		}
		assertCompactionEndError(t, sDur.Events(), agent.CompactionProactive, agent.ErrBudgetExceeded)

		// Compactor cancels context but returns Compacted: true with nil error -> fail closed as canceled.
		cancelNilCause := errors.New("canceled inside compactor returning nil")
		ctxNil, cancelNil := context.WithCancelCause(context.Background())
		mCancelNil := &scriptModel{steps: []step{finalText("unused")}}
		sCancelNil := &eventRecorder{}
		aCancelNil := mustAgent(t, agent.Config{
			Name:  "cancel-nil-err",
			Model: mCancelNil,
			Compactor: agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
				cancelNil(cancelNilCause)
				return agent.CompactionResult{
					Messages:  []llm.Message{llm.UserMessage("compacted")},
					Compacted: true,
					Usage:     llm.Usage{TotalTokens: 7},
				}, nil
			}),
		})
		_, err = aCancelNil.GenerateWith(ctxNil, "go", agent.RunOptions{Sink: sCancelNil})
		if !errors.Is(err, cancelNilCause) {
			t.Fatalf("cancel-nil err = %v, want cancelNilCause", err)
		}
		if mCancelNil.CallCount() != 0 {
			t.Errorf("model calls = %d, want 0", mCancelNil.CallCount())
		}
		assertCompactionEndError(t, sCancelNil.Events(), agent.CompactionProactive, cancelNilCause)
	})

	t.Run("nested summarizer agent usage is charged once without double-counting", func(t *testing.T) {
		for _, reportUsage := range []bool{true, false} {
			name := "explicit_usage"
			if !reportUsage {
				name = "implicit_nested_usage"
			}
			t.Run(name, func(t *testing.T) {
				summarizer := mustAgent(t, agent.Config{
					Name: "summarizer",
					Model: &scriptModel{steps: []step{{
						response: &llm.Response{
							Message:      llm.AssistantMessage("summary"),
							FinishReason: llm.FinishReasonStop,
							Usage:        llm.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
						},
					}}},
				})
				mainModel := &scriptModel{steps: []step{{
					response: &llm.Response{
						Message:      llm.AssistantMessage("done"),
						FinishReason: llm.FinishReasonStop,
						Usage:        llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
					},
				}}}
				sink := &eventRecorder{}
				a := mustAgent(t, agent.Config{
					Name:  "nested-budget",
					Model: mainModel,
					Compactor: agent.CompactorFunc(func(ctx context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
						sumResp, err := summarizer.Generate(ctx, "summarize")
						if err != nil {
							return agent.CompactionResult{}, err
						}
						res := agent.CompactionResult{
							Messages:  []llm.Message{llm.UserMessage(sumResp.Text)},
							Compacted: true,
						}
						if reportUsage {
							res.Usage = sumResp.Usage
						}
						return res, nil
					}),
				})
				resp, err := a.GenerateWith(context.Background(), "go", agent.RunOptions{
					Sink:   sink,
					Budget: agent.Budget{MaxTotalTokens: 50},
				})
				if err != nil {
					t.Fatalf("GenerateWith: %v", err)
				}
				// 30 (summarizer) + 15 (main) = 45 (<= 50; double-counting would hit 60 and fail).
				if resp.Usage.TotalTokens != 45 {
					t.Fatalf("TotalTokens = %d, want 45", resp.Usage.TotalTokens)
				}
			})
		}
	})

	t.Run("reserves tool call IDs from accepted compacted messages", func(t *testing.T) {
		echoTool := tool.MustNew(tool.Config[struct{}, string]{
			ID:      "echo",
			Execute: func(context.Context, struct{}) (string, error) { return "ok", nil },
		})
		model := &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)}),
			finalText("done"),
		}}
		a := mustAgent(t, agent.Config{
			Name:  "reserve-ids",
			Model: model,
			Tools: []tool.Tool{echoTool},
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Step != 0 {
					return agent.CompactionResult{}, nil
				}
				return agent.CompactionResult{
					Compacted: true,
					Messages: []llm.Message{
						llm.UserMessage("earlier"),
						llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)})),
						llm.ToolResultsMessage(llm.ToolResult{CallID: "c1", Name: "echo", Status: llm.ToolStatusCompleted, Content: []llm.Part{llm.NewTextPart("prior")}}),
					},
				}, nil
			}),
		})
		resp, err := a.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if err := llm.ValidateTranscript(resp.Messages); err != nil {
			t.Fatalf("final transcript invalid (duplicate tool call ID?): %v", err)
		}
		secondReq := model.Calls()[1]
		if err := secondReq.Validate(); err != nil {
			t.Fatalf("second model request invalid: %v", err)
		}
	})

	t.Run("rejects self-referential cyclic ToolResultPart without stack overflow", func(t *testing.T) {
		cyclic := llm.NewToolResultPart(llm.ToolResult{
			CallID: "c1",
			Name:   "echo",
			Status: llm.ToolStatusCompleted,
		})
		cyclic.Content = []llm.Part{cyclic}
		model := &scriptModel{steps: []step{finalText("unused")}}
		a := mustAgent(t, agent.Config{
			Name:  "cyclic-part",
			Model: model,
			Compactor: agent.CompactorFunc(func(_ context.Context, _ agent.CompactionRequest) (agent.CompactionResult, error) {
				return agent.CompactionResult{
					Compacted: true,
					Messages: []llm.Message{
						llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{}`)})),
						{Role: llm.RoleUser, Content: []llm.Part{cyclic}},
					},
				}, nil
			}),
		})
		_, err := a.Generate(context.Background(), "go")
		if !errors.Is(err, llm.ErrInvalidPart) && !errors.Is(err, llm.ErrInvalidToolResult) && !errors.Is(err, llm.ErrInvalidMessage) {
			t.Fatalf("cyclic part err = %v, want invalid part/message error", err)
		}
		if model.CallCount() != 0 {
			t.Errorf("model calls = %d, want 0", model.CallCount())
		}
	})

	t.Run("BeforeModel policy error wrapping KindContextOverflow does not trigger reactive compaction", func(t *testing.T) {
		model := &scriptModel{steps: []step{finalText("unused")}}
		var reactiveCalled bool
		policyErr := fmt.Errorf("policy denied: %w", &llm.Error{Kind: llm.KindContextOverflow})
		a := mustAgent(t, agent.Config{
			Name:  "policy-overflow",
			Model: model,
			Policy: agent.Hooks{
				OnBeforeModel: func(_ context.Context, _ *agent.ModelRequest) error {
					return policyErr
				},
			},
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					reactiveCalled = true
				}
				return agent.CompactionResult{}, nil
			}),
		})
		_, err := a.Generate(context.Background(), "go")
		if !errors.Is(err, policyErr) {
			t.Fatalf("err = %v, want policyErr", err)
		}
		if reactiveCalled {
			t.Fatal("reactive compaction must not run when BeforeModel aborts the step")
		}
		if model.CallCount() != 0 {
			t.Errorf("model calls = %d, want 0", model.CallCount())
		}
	})

	t.Run("produced visible delta on earlier retry attempt blocks reactive compaction with nil sink", func(t *testing.T) {
		model := &scriptedStreamModel{
			steps: []scriptedStreamStep{
				{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "m1", Model: "stream-retry"},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("")},
						llm.PartDelta{Index: 0, Kind: llm.PartTypeText, Text: "partial"},
					},
					recvErr: &llm.Error{Kind: llm.KindOverloaded},
				},
				{
					openErr: &llm.Error{Kind: llm.KindContextOverflow},
				},
			},
		}
		var reactiveCalled bool
		a := mustAgent(t, agent.Config{
			Name:  "retry-produced-visible",
			Model: model,
			Retry: agent.RetryPolicy{MaxAttempts: 2, InitialDelay: time.Nanosecond, MaxDelay: time.Nanosecond},
			Compactor: agent.CompactorFunc(func(_ context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
				if req.Trigger == agent.CompactionReactive {
					reactiveCalled = true
					return agent.CompactionResult{Messages: []llm.Message{llm.UserMessage("shrunk")}, Compacted: true}, nil
				}
				return agent.CompactionResult{}, nil
			}),
		})
		_, err := a.Generate(context.Background(), "go")
		if err == nil {
			t.Fatal("expected context overflow error")
		}
		if reactiveCalled {
			t.Fatal("reactive compaction must not run after an earlier attempt already produced visible output")
		}
		if model.CallCount() != 2 {
			t.Errorf("model calls = %d, want 2", model.CallCount())
		}
	})
}

func assertCompactionEndError(t *testing.T, events []agent.Event, wantTrigger agent.CompactionTrigger, wantErr error) {
	t.Helper()
	var starts int
	var ends []agent.CompactionEnd
	for _, ev := range events {
		switch e := ev.(type) {
		case agent.CompactionStart:
			if e.Trigger == wantTrigger {
				starts++
			}
		case agent.CompactionEnd:
			if e.Trigger == wantTrigger {
				ends = append(ends, e)
			}
		}
	}
	if starts == 0 || starts != len(ends) {
		t.Fatalf("CompactionStart/CompactionEnd count mismatch for %q: %d/%d", wantTrigger, starts, len(ends))
	}
	last := ends[len(ends)-1]
	if last.Compacted {
		t.Errorf("CompactionEnd.Compacted = true, want false on error")
	}
	if !errors.Is(last.Err, wantErr) {
		t.Errorf("CompactionEnd.Err = %v, want %v", last.Err, wantErr)
	}
}

func assertCompactionEndPanic(t *testing.T, events []agent.Event, wantTrigger agent.CompactionTrigger) {
	t.Helper()
	var starts int
	var ends []agent.CompactionEnd
	for _, ev := range events {
		switch e := ev.(type) {
		case agent.CompactionStart:
			if e.Trigger == wantTrigger {
				starts++
			}
		case agent.CompactionEnd:
			if e.Trigger == wantTrigger {
				ends = append(ends, e)
			}
		}
	}
	if starts == 0 || starts != len(ends) {
		t.Fatalf("CompactionStart/CompactionEnd count mismatch for %q: %d/%d", wantTrigger, starts, len(ends))
	}
	last := ends[len(ends)-1]
	var panicErr *agent.PanicError
	if !errors.As(last.Err, &panicErr) {
		t.Errorf("CompactionEnd.Err = %T %v, want *agent.PanicError", last.Err, last.Err)
	}
}

type panickingMetaModel struct {
	panicIn string
}

func (m *panickingMetaModel) ModelID() string {
	if m.panicIn == "model_id" {
		panic("model_id boom")
	}
	return "panicking-meta"
}

func (m *panickingMetaModel) Info() llm.Info {
	if m.panicIn == "info" {
		panic("info boom")
	}
	return llm.Info{Provider: "test", Model: "panicking-meta"}
}

func (m *panickingMetaModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return &llm.Response{Message: llm.AssistantMessage("unused"), FinishReason: llm.FinishReasonStop}, nil
}
