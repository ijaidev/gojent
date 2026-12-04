package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

func TestAgent_AsToolReturnsCompactSubagentResultWithoutTranscript(t *testing.T) {
	leaf := tool.MustNew(tool.Config[echoInput, string]{
		ID: "leaf",
		Execute: func(_ context.Context, in echoInput) (string, error) {
			return "secret_transcript_marker:" + in.Value, nil
		},
	})
	childModel := &scriptModel{steps: []step{
		{response: &llm.Response{
			Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "lc1", Name: "leaf", Input: json.RawMessage(`{"value":"x"}`)})),
			FinishReason: llm.FinishReasonTool,
			Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8},
		}},
		{response: &llm.Response{
			Message:      llm.AssistantMessage("child_final"),
			FinishReason: llm.FinishReasonStop,
			Usage:        llm.Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6},
		}},
	}}
	child := mustAgent(t, agent.Config{Name: "child", Model: childModel, Tools: []tool.Tool{leaf}})
	childTool := child.AsToolWith(agent.AsToolConfig{
		Options: agent.RunOptions{Session: &session.Session{ID: "child-sess"}},
	})

	parentModel := &scriptModel{steps: []step{
		toolCallStep(llm.ToolCall{CallID: "p1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}),
		finalText("parent_done"),
	}}
	parent := mustAgent(t, agent.Config{Name: "parent", Model: parentModel})
	resp, err := parent.Generate(context.Background(), "run", agent.WithTools(childTool))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Text != "parent_done" || resp.RunID == "" || resp.Steps != 2 {
		t.Fatalf("unexpected parent response: %+v", resp)
	}

	parentCalls := parentModel.Calls()
	toolMsg := parentCalls[1].Messages[len(parentCalls[1].Messages)-1]
	results := toolMsg.ToolResults()
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if results[0].Text() != "child_final" {
		t.Errorf("result text = %q, want child_final", results[0].Text())
	}
	structured := string(results[0].Structured)
	if strings.Contains(structured, `"messages"`) || strings.Contains(structured, "secret_transcript_marker") {
		t.Fatalf("AsTool leaked child transcript into parent structured result: %s", structured)
	}
	var summary agent.SubagentResult
	if err := json.Unmarshal(results[0].Structured, &summary); err != nil {
		t.Fatalf("unmarshal SubagentResult: %v", err)
	}
	if summary.Agent != "child" || summary.RunID == "" || summary.SessionID != "child-sess" ||
		summary.Steps != 2 || summary.ToolCalls != 1 || summary.Usage.TotalTokens != 14 {
		t.Fatalf("unexpected SubagentResult: %+v", summary)
	}
}

func TestAgent_AsToolCustomFormatResult(t *testing.T) {
	child := mustAgent(t, agent.Config{Name: "child", Model: &scriptModel{steps: []step{finalText("hi")}}})
	childTool := child.AsToolWith(agent.AsToolConfig{
		FormatResult: func(_ context.Context, resp *agent.Response, summary agent.SubagentResult) (tool.Result, error) {
			if len(resp.Messages) == 0 {
				return tool.Result{}, errors.New("expected full messages in FormatResult")
			}
			return tool.Result{
				Content: []llm.Part{llm.NewTextPart("formatted:" + summary.Text)},
				Data:    map[string]any{"steps": summary.Steps},
			}, nil
		},
	})
	parentModel := &scriptModel{steps: []step{
		toolCallStep(llm.ToolCall{CallID: "p1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}),
		finalText("done"),
	}}
	parent := mustAgent(t, agent.Config{Name: "parent", Model: parentModel, Tools: []tool.Tool{childTool}})
	resp, err := parent.Generate(context.Background(), "run")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	results := resp.Messages[len(resp.Messages)-2].ToolResults()
	if results[0].Text() != "formatted:hi" {
		t.Errorf("formatted text = %q, want formatted:hi", results[0].Text())
	}
}

type typedQuery struct {
	Topic string `json:"topic" description:"Topic to research"`
	Limit int    `json:"limit"`
}

func (q typedQuery) Validate() error {
	if q.Limit <= 0 {
		return errors.New("limit must be positive")
	}
	return nil
}

type typedAnswer struct {
	Summary string `json:"summary"`
	Count   int    `json:"count"`
}

func TestAgent_AsTypedToolValidatesInputEnforcesSchemaAndDecodesOutput(t *testing.T) {
	if _, err := agent.AsTypedTool[typedQuery, typedAnswer](nil, agent.TypedSubagentConfig[typedQuery, typedAnswer]{}); !errors.Is(err, agent.ErrAgentRequired) {
		t.Fatalf("nil agent err = %v, want ErrAgentRequired", err)
	}
	badAgent := mustAgent(t, agent.Config{Name: "bad", Model: &scriptModel{}})
	if _, err := agent.AsTypedTool[typedQuery, chan int](badAgent, agent.TypedSubagentConfig[typedQuery, chan int]{}); !errors.Is(err, agent.ErrOutputSchema) {
		t.Fatalf("unsupported out err = %v, want ErrOutputSchema", err)
	}

	t.Run("rejects invalid input before child runs", func(t *testing.T) {
		childModel := &scriptModel{steps: []step{finalText(`{"summary":"ok","count":1}`)}}
		child := mustAgent(t, agent.Config{Name: "researcher", Model: childModel})
		typedTool, err := agent.AsTypedTool(child, agent.TypedSubagentConfig[typedQuery, typedAnswer]{})
		if err != nil {
			t.Fatalf("AsTypedTool: %v", err)
		}

		// Fails schema (missing topic)
		_, err = typedTool.Execute(context.Background(), tool.Call{ID: "c1", Name: "researcher", Arguments: json.RawMessage(`{"limit":2}`)})
		if !errors.Is(err, tool.ErrInvalidInput) {
			t.Fatalf("missing field err = %v, want ErrInvalidInput", err)
		}
		// Fails Validator (limit <= 0)
		_, err = typedTool.Execute(context.Background(), tool.Call{ID: "c2", Name: "researcher", Arguments: json.RawMessage(`{"topic":"go","limit":0}`)})
		if !errors.Is(err, tool.ErrInvalidInput) {
			t.Fatalf("validator err = %v, want ErrInvalidInput", err)
		}
		if childModel.CallCount() != 0 {
			t.Fatalf("child model called %d times on invalid input, want 0", childModel.CallCount())
		}
	})

	t.Run("rejects child output failing Out schema", func(t *testing.T) {
		childModel := &scriptModel{steps: []step{finalText(`{"summary":"missing count"}`)}}
		child := mustAgent(t, agent.Config{Name: "researcher", Model: childModel})
		typedTool, err := agent.AsTypedTool(child, agent.TypedSubagentConfig[typedQuery, typedAnswer]{})
		if err != nil {
			t.Fatalf("AsTypedTool: %v", err)
		}

		_, err = typedTool.Execute(context.Background(), tool.Call{
			ID:        "c1",
			Name:      "researcher",
			Arguments: json.RawMessage(`{"topic":"go","limit":3}`),
		})
		if !errors.Is(err, tool.ErrInvalidInput) {
			t.Fatalf("invalid output err = %v, want ErrInvalidInput", err)
		}
	})

	t.Run("succeeds with custom prompt and strict schema", func(t *testing.T) {
		childModel := &scriptModel{steps: []step{finalText(`{"summary":"found","count":3}`)}}
		child := mustAgent(t, agent.Config{Name: "researcher", Model: childModel})
		typedTool, err := agent.AsTypedTool(child, agent.TypedSubagentConfig[typedQuery, typedAnswer]{
			Prompt: func(in typedQuery) (string, error) {
				return "topic=" + in.Topic, nil
			},
		})
		if err != nil {
			t.Fatalf("AsTypedTool: %v", err)
		}

		parentModel := &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "p1", Name: "researcher", Input: json.RawMessage(`{"topic":"agents","limit":3}`)}),
			finalText("done"),
		}}
		parent := mustAgent(t, agent.Config{Name: "parent", Model: parentModel, Tools: []tool.Tool{typedTool}})
		resp, err := parent.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "done" {
			t.Fatalf("Text = %q", resp.Text)
		}
		childReq := childModel.Calls()[0]
		if childReq.Messages[0].Text() != "topic=agents" {
			t.Errorf("child prompt = %q, want topic=agents", childReq.Messages[0].Text())
		}
		if childReq.ResponseFormat == nil || !childReq.ResponseFormat.Strict || childReq.ResponseFormat.Type != llm.ResponseFormatJSONSchema {
			t.Fatalf("child ResponseFormat = %+v, want strict JSON schema", childReq.ResponseFormat)
		}
		results := resp.Messages[len(resp.Messages)-2].ToolResults()
		var decoded typedAnswer
		if err := json.Unmarshal(results[0].Structured, &decoded); err != nil {
			t.Fatalf("unmarshal structured: %v", err)
		}
		if decoded != (typedAnswer{Summary: "found", Count: 3}) {
			t.Fatalf("decoded = %+v, want {Summary:found Count:3}", decoded)
		}
	})
}

func TestAgent_AncestryAndMaxDepthFailClosed(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]agent.RunAncestry)

	probe := tool.MustNew(tool.Config[struct{}, string]{
		ID: "probe",
		Execute: func(ctx context.Context, _ struct{}) (string, error) {
			anc, ok := agent.AncestryFromContext(ctx)
			if !ok {
				return "", errors.New("missing ancestry")
			}
			// Mutate returned AgentPath and re-read to confirm defensive cloning.
			anc.AgentPath[0] = "MUTATED"
			fresh, ok := agent.AncestryFromContext(ctx)
			if !ok {
				return "", errors.New("missing ancestry on re-read")
			}
			mu.Lock()
			seen[fresh.AgentPath[len(fresh.AgentPath)-1]] = fresh
			mu.Unlock()
			return "ok", nil
		},
	})

	grandchild := mustAgent(t, agent.Config{
		Name:             "grandchild",
		Model:            &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "gc_call", Name: "probe", Input: json.RawMessage(`{}`)}), finalText("gc")}},
		Tools:            []tool.Tool{probe},
		MaxSubagentDepth: 10, // Must NOT raise parent ceiling!
	})
	child := mustAgent(t, agent.Config{
		Name: "child",
		Model: &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "ch_probe", Name: "probe", Input: json.RawMessage(`{}`)}),
			toolCallStep(llm.ToolCall{CallID: "ch_gc", Name: "grandchild", Input: json.RawMessage(`{"prompt":"deeper"}`)}),
			finalText("ch"),
		}},
		Tools: []tool.Tool{probe, grandchild.AsTool()},
	})
	root := mustAgent(t, agent.Config{
		Name: "root",
		Model: &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "rt_probe", Name: "probe", Input: json.RawMessage(`{}`)}),
			toolCallStep(llm.ToolCall{CallID: "rt_ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}),
			finalText("rt"),
		}},
		Tools: []tool.Tool{probe, child.AsTool()},
	})

	resp, err := root.GenerateWith(context.Background(), "start", agent.RunOptions{
		Session: &session.Session{ID: "root-sess"},
	})
	if err != nil {
		t.Fatalf("root.GenerateWith: %v", err)
	}
	if resp.Text != "rt" {
		t.Fatalf("Text = %q", resp.Text)
	}

	// Verify defensive clone was not corrupted.
	if got := seen["root"].AgentPath; len(got) != 1 || got[0] != "root" {
		t.Errorf("root path = %v, want [root]", got)
	}
	childAnc := seen["child"]
	if childAnc.Depth != 1 || childAnc.ParentRunID != resp.RunID || childAnc.ParentCallID != "rt_ch" ||
		childAnc.ParentSessionID != "root-sess" || len(childAnc.AgentPath) != 2 ||
		childAnc.AgentPath[0] != "root" || childAnc.AgentPath[1] != "child" {
		t.Errorf("child ancestry = %+v", childAnc)
	}
	gcAnc := seen["grandchild"]
	if gcAnc.Depth != 2 || gcAnc.ParentRunID != childAnc.RunID || gcAnc.ParentCallID != "ch_gc" ||
		len(gcAnc.AgentPath) != 3 || gcAnc.AgentPath[2] != "grandchild" {
		t.Errorf("grandchild ancestry = %+v", gcAnc)
	}

	// Now enforce MaxSubagentDepth: 1 on root while child/grandchild try depth 2 with higher child limit.
	grandchild2 := mustAgent(t, agent.Config{
		Name:             "grandchild2",
		Model:            &scriptModel{steps: []step{finalText("unreachable")}},
		MaxSubagentDepth: 10,
	})
	child2 := mustAgent(t, agent.Config{
		Name: "child2",
		Model: &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "c_gc", Name: "grandchild2", Input: json.RawMessage(`{"prompt":"go"}`)}),
			finalText("handled"),
		}},
		Tools:            []tool.Tool{grandchild2.AsTool()},
		MaxSubagentDepth: 10,
	})
	root2 := mustAgent(t, agent.Config{
		Name: "root2",
		Model: &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "r_ch", Name: "child2", Input: json.RawMessage(`{"prompt":"go"}`)}),
			finalText("done"),
		}},
		Tools:            []tool.Tool{child2.AsTool()},
		MaxSubagentDepth: 1,
	})
	sink := &eventRecorder{}
	if _, err := root2.Generate(context.Background(), "start", agent.WithSink(sink)); err != nil {
		t.Fatalf("root2.Generate: %v", err)
	}

	var sawDepthErr bool
	for _, ev := range sink.Events() {
		sub, ok := ev.(agent.SubagentEvent)
		if !ok {
			continue
		}
		if inner, ok := sub.Event.(agent.ToolEnd); ok && inner.Call.Name == "grandchild2" && errors.Is(inner.Err, agent.ErrMaxDepthExceeded) {
			sawDepthErr = true
		}
	}
	if !sawDepthErr {
		t.Fatal("expected ErrMaxDepthExceeded when depth 2 > ceiling 1")
	}
}

func TestAgent_SharedUsageRollupAndBudgetEnforcement(t *testing.T) {
	t.Run("rolls up grandchild usage without double counting", func(t *testing.T) {
		gcModel := &scriptModel{steps: []step{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("gc"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
			},
		}}}
		gc := mustAgent(t, agent.Config{Name: "gc", Model: gcModel})

		chModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "gc", Input: json.RawMessage(`{"prompt":"go"}`)})),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("ch"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5},
			}},
		}}
		ch := mustAgent(t, agent.Config{Name: "ch", Model: chModel, Tools: []tool.Tool{gc.AsTool()}})

		rootModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "r1", Name: "ch", Input: json.RawMessage(`{"prompt":"go"}`)})),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("root"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{PromptTokens: 5, CompletionTokens: 5, TotalTokens: 10},
			}},
		}}
		root := mustAgent(t, agent.Config{Name: "root", Model: rootModel, Tools: []tool.Tool{ch.AsTool()}})

		resp, err := root.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		// 3 + 10 + 5 + 20 + 10 = 48 (no double counting!)
		if resp.Usage.TotalTokens != 48 || resp.Usage.PromptTokens != 22 || resp.Usage.CompletionTokens != 26 {
			t.Fatalf("Usage = %+v, want Total=48 Prompt=22 Completion=26", resp.Usage)
		}
	})

	t.Run("shared token and tool call budgets fail closed", func(t *testing.T) {
		chModel := &scriptModel{steps: []step{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("ch"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{TotalTokens: 15},
			},
		}}}
		ch := mustAgent(t, agent.Config{Name: "ch", Model: chModel})
		rootModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "r1", Name: "ch", Input: json.RawMessage(`{"prompt":"go"}`)})),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{TotalTokens: 10},
			}},
			finalText("never"),
		}}
		root := mustAgent(t, agent.Config{Name: "root", Model: rootModel, Tools: []tool.Tool{ch.AsTool()}})
		_, err := root.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxTotalTokens: 20}))
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("token budget err = %v, want ErrBudgetExceeded", err)
		}

		// Tool call budget across parent + child
		leaf := newEchoTool(t, "leaf", nil)
		chToolModel := &scriptModel{steps: []step{
			toolCallStep(
				llm.ToolCall{CallID: "l1", Name: "leaf", Input: json.RawMessage(`{"value":"1"}`)},
				llm.ToolCall{CallID: "l2", Name: "leaf", Input: json.RawMessage(`{"value":"2"}`)},
			),
			finalText("never"),
		}}
		ch2 := mustAgent(t, agent.Config{Name: "ch2", Model: chToolModel, Tools: []tool.Tool{leaf}})
		root2 := mustAgent(t, agent.Config{
			Name:  "root2",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "r1", Name: "ch2", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("never")}},
			Tools: []tool.Tool{ch2.AsTool()},
		})
		_, err = root2.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxToolCalls: 2}))
		if !errors.Is(err, agent.ErrBudgetExceeded) {
			t.Fatalf("tool call budget err = %v, want ErrBudgetExceeded", err)
		}
	})

	t.Run("isolate budget skips rollup and parent budget", func(t *testing.T) {
		chModel := &scriptModel{steps: []step{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("ok"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{TotalTokens: 500},
			},
		}}}
		ch := mustAgent(t, agent.Config{Name: "ch", Model: chModel})
		chTool := ch.AsToolWith(agent.AsToolConfig{IsolateBudget: true})
		rootModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "r1", Name: "ch", Input: json.RawMessage(`{"prompt":"go"}`)})),
				FinishReason: llm.FinishReasonTool,
				Usage:        llm.Usage{TotalTokens: 10},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("done"),
				FinishReason: llm.FinishReasonStop,
				Usage:        llm.Usage{TotalTokens: 10},
			}},
		}}
		root := mustAgent(t, agent.Config{Name: "root", Model: rootModel, Tools: []tool.Tool{chTool}})
		resp, err := root.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxTotalTokens: 50}))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Usage.TotalTokens != 20 {
			t.Fatalf("isolated parent Usage = %d, want 20", resp.Usage.TotalTokens)
		}
	})
}

func TestAgent_SubagentExemptFromParentPerToolTimeout(t *testing.T) {
	var seenChildDeadline bool
	var childDeadline time.Time
	childModel := &scriptModel{steps: []step{{
		run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			childDeadline, seenChildDeadline = ctx.Deadline()
			return &llm.Response{Message: llm.AssistantMessage("ok"), FinishReason: llm.FinishReasonStop}, nil
		},
	}}}
	child := mustAgent(t, agent.Config{Name: "child", Model: childModel})

	var normalToolSawDeadline bool
	normalTool := tool.MustNew(tool.Config[struct{}, string]{
		ID: "normal",
		Execute: func(ctx context.Context, _ struct{}) (string, error) {
			_, normalToolSawDeadline = ctx.Deadline()
			return "ok", nil
		},
	})

	parentModel := &scriptModel{steps: []step{
		toolCallStep(
			llm.ToolCall{CallID: "c1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)},
			llm.ToolCall{CallID: "c2", Name: "normal", Input: json.RawMessage(`{}`)},
		),
		finalText("done"),
	}}
	parent := mustAgent(t, agent.Config{
		Name:        "parent",
		Model:       parentModel,
		Tools:       []tool.Tool{child.AsTool(), normalTool},
		ToolTimeout: 20 * time.Millisecond,
	})

	if _, err := parent.Generate(context.Background(), "go"); err != nil {
		t.Fatalf("Generate without MaxDuration: %v", err)
	}
	if !normalToolSawDeadline {
		t.Fatal("normal tool should see parent ToolTimeout deadline")
	}
	if seenChildDeadline {
		t.Fatalf("subagent should be exempt from parent ToolTimeout, but saw deadline %v", childDeadline)
	}

	// Now verify parent Budget.MaxDuration DOES bound the child.
	blockingChildModel := &scriptModel{steps: []step{{
		run: func(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}}
	blockingChild := mustAgent(t, agent.Config{Name: "blocking", Model: blockingChildModel})
	parent2 := mustAgent(t, agent.Config{
		Name: "parent2",
		Model: &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "c1", Name: "blocking", Input: json.RawMessage(`{"prompt":"wait"}`)}),
			finalText("never"),
		}},
		Tools:       []tool.Tool{blockingChild.AsTool()},
		ToolTimeout: 5 * time.Second,
	})
	_, err := parent2.Generate(context.Background(), "go", agent.WithBudget(agent.Budget{MaxDuration: 25 * time.Millisecond}))
	if !errors.Is(err, agent.ErrBudgetExceeded) {
		t.Fatalf("parent MaxDuration err = %v, want ErrBudgetExceeded", err)
	}
}

func TestAgent_PolicyAndApproverInheritanceFailClosed(t *testing.T) {
	t.Run("parent Deny beats child Ask and Approver", func(t *testing.T) {
		var executed atomic.Bool
		risky := tool.MustNew(tool.Config[struct{}, string]{
			ID: "risky",
			Execute: func(context.Context, struct{}) (string, error) {
				executed.Store(true)
				return "ran", nil
			},
		})
		childPolicy := agent.Hooks{
			OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
				return agent.Ask, nil
			},
		}
		childApprover := agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
			return true, nil
		})
		child := mustAgent(t, agent.Config{
			Name:     "child",
			Model:    &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools:    []tool.Tool{risky},
			Policy:   childPolicy,
			Approver: childApprover,
		})
		parentPolicy := agent.Hooks{
			OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if req.Call.Name == "risky" {
					return agent.Deny, nil
				}
				return agent.Allow, nil
			},
		}
		parent := mustAgent(t, agent.Config{
			Name:   "parent",
			Model:  &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools:  []tool.Tool{child.AsTool()},
			Policy: parentPolicy,
		})
		if _, err := parent.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if executed.Load() {
			t.Fatal("child executed risky tool despite parent Deny")
		}
	})

	t.Run("inherits parent Approver and exposes child RunAncestry", func(t *testing.T) {
		var approvedPath []string
		var executed atomic.Bool
		risky := tool.MustNew(tool.Config[struct{}, string]{
			ID: "risky",
			Execute: func(context.Context, struct{}) (string, error) {
				executed.Store(true)
				return "ok", nil
			},
		})
		child := mustAgent(t, agent.Config{
			Name:  "child",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools: []tool.Tool{risky},
		})
		parentPolicy := agent.Hooks{
			OnBeforeTool: func(ctx context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if req.Call.Name == "risky" {
					return agent.Ask, nil
				}
				return agent.Allow, nil
			},
		}
		parentApprover := agent.ApproverFunc(func(ctx context.Context, req agent.ToolRequest) (bool, error) {
			anc, _ := agent.AncestryFromContext(ctx)
			approvedPath = anc.AgentPath
			return anc.Depth == 1, nil
		})
		parent := mustAgent(t, agent.Config{
			Name:     "parent",
			Model:    &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools:    []tool.Tool{child.AsTool()},
			Policy:   parentPolicy,
			Approver: parentApprover,
		})
		if _, err := parent.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !executed.Load() {
			t.Fatal("expected inherited approver to allow tool")
		}
		if len(approvedPath) != 2 || approvedPath[0] != "parent" || approvedPath[1] != "child" {
			t.Fatalf("approver saw AgentPath = %v, want [parent child]", approvedPath)
		}
	})

	t.Run("unresolved Ask denies and DisablePolicyInheritance opts out", func(t *testing.T) {
		var executed atomic.Bool
		risky := tool.MustNew(tool.Config[struct{}, string]{
			ID: "risky",
			Execute: func(context.Context, struct{}) (string, error) {
				executed.Store(true)
				return "ok", nil
			},
		})
		child := mustAgent(t, agent.Config{
			Name:  "child",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools: []tool.Tool{risky},
		})
		parentPolicy := agent.Hooks{
			OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if req.Call.Name == "risky" {
					return agent.Ask, nil
				}
				return agent.Allow, nil
			},
		}
		// Unresolved Ask (no approver)
		parent1 := mustAgent(t, agent.Config{
			Name:   "p1",
			Model:  &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools:  []tool.Tool{child.AsTool()},
			Policy: parentPolicy,
		})
		if _, err := parent1.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if executed.Load() {
			t.Fatal("unresolved Ask should deny fail-closed")
		}

		// Opt-out via DisablePolicyInheritance
		child2 := mustAgent(t, agent.Config{
			Name:  "child2",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools: []tool.Tool{risky},
		})
		parent2 := mustAgent(t, agent.Config{
			Name:   "p2",
			Model:  &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child2", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools:  []tool.Tool{child2.AsToolWith(agent.AsToolConfig{DisablePolicyInheritance: true})},
			Policy: parentPolicy,
		})
		if _, err := parent2.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !executed.Load() {
			t.Fatal("DisablePolicyInheritance should skip parent policy")
		}
	})
}

func TestAgent_HierarchicalSubagentEventForwarding(t *testing.T) {
	gc := mustAgent(t, agent.Config{
		Name:  "gc",
		Model: &scriptModel{steps: []step{finalText("gc_out")}},
	})
	child := mustAgent(t, agent.Config{
		Name: "child",
		Model: &scriptModel{steps: []step{
			toolCallStep(llm.ToolCall{CallID: "gc_call", Name: "gc", Input: json.RawMessage(`{"prompt":"hi"}`)}),
			finalText("child_out"),
		}},
		Tools: []tool.Tool{gc.AsTool()},
	})
	isolatedChild := mustAgent(t, agent.Config{
		Name:  "isolated",
		Model: &scriptModel{steps: []step{finalText("iso_out")}},
	})

	parent := mustAgent(t, agent.Config{
		Name: "root",
		Model: &scriptModel{steps: []step{
			toolCallStep(
				llm.ToolCall{CallID: "c_child", Name: "child", Input: json.RawMessage(`{"prompt":"one"}`)},
				llm.ToolCall{CallID: "c_iso", Name: "isolated", Input: json.RawMessage(`{"prompt":"two"}`)},
			),
			finalText("root_out"),
		}},
		Tools: []tool.Tool{
			child.AsToolWith(agent.AsToolConfig{Options: agent.RunOptions{Session: &session.Session{ID: "child-sess"}}}),
			isolatedChild.AsToolWith(agent.AsToolConfig{DisableEventForwarding: true}),
		},
	})

	sink := &eventRecorder{}
	resp, err := parent.Generate(context.Background(), "go", agent.WithSink(sink))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	var sawChildStart, sawGrandchildEnd, sawIsolated bool
	for _, ev := range sink.Events() {
		sub, ok := ev.(agent.SubagentEvent)
		if !ok {
			continue
		}
		if sub.Agent == "isolated" {
			sawIsolated = true
		}
		if sub.Agent == "child" && sub.ParentRunID == resp.RunID && sub.ParentCallID == "c_child" && sub.Depth == 1 {
			if sub.Session == nil || sub.Session.ID != "child-sess" {
				t.Errorf("unexpected child session in SubagentEvent: %+v", sub.Session)
			}
			if _, ok := sub.Event.(agent.RunStart); ok {
				sawChildStart = true
			}
			if nested, ok := sub.Event.(agent.SubagentEvent); ok && nested.Agent == "gc" && nested.Depth == 2 && nested.ParentCallID == "gc_call" {
				if _, ok := nested.Event.(agent.RunEnd); ok {
					sawGrandchildEnd = true
				}
			}
		}
	}
	if !sawChildStart {
		t.Fatal("missing forwarded child RunStart")
	}
	if !sawGrandchildEnd {
		t.Fatal("missing forwarded nested grandchild RunEnd")
	}
	if sawIsolated {
		t.Fatal("DisableEventForwarding child leaked events to parent sink")
	}
}

func TestAgent_DefaultMaxSubagentDepthAndOptions(t *testing.T) {
	if agent.DefaultMaxSubagentDepth != 4 {
		t.Fatalf("DefaultMaxSubagentDepth = %d, want 4", agent.DefaultMaxSubagentDepth)
	}

	// Build a chain of 6 agents (depths 0..5): depth 4 succeeds, depth 5 fails closed.
	var current *agent.Agent
	for depth := 5; depth >= 0; depth-- {
		name := "node_" + string(rune('0'+depth))
		if depth == 5 {
			current = mustAgent(t, agent.Config{
				Name:  name,
				Model: &scriptModel{steps: []step{finalText("leaf")}},
			})
			continue
		}
		nextName := "node_" + string(rune('0'+depth+1))
		steps := []step{
			toolCallStep(llm.ToolCall{CallID: "call_" + name, Name: nextName, Input: json.RawMessage(`{"prompt":"next"}`)}),
			finalText("ok"),
		}
		current = mustAgent(t, agent.Config{
			Name:  name,
			Model: &scriptModel{steps: steps},
			Tools: []tool.Tool{current.AsTool()},
		})
	}

	sink := &eventRecorder{}
	if _, err := current.Generate(context.Background(), "start", agent.WithSink(sink)); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	var sawDepth4Success, sawDepth5Error bool
	var walk func(ev agent.Event)
	walk = func(ev agent.Event) {
		sub, ok := ev.(agent.SubagentEvent)
		if !ok {
			return
		}
		if sub.Agent == "node_4" {
			if end, ok := sub.Event.(agent.RunEnd); ok && end.Err == nil {
				sawDepth4Success = true
			}
		}
		if sub.Agent == "node_5" {
			if end, ok := sub.Event.(agent.RunEnd); ok && errors.Is(end.Err, agent.ErrMaxDepthExceeded) {
				sawDepth5Error = true
			}
		}
		walk(sub.Event)
	}
	for _, ev := range sink.Events() {
		walk(ev)
	}
	if !sawDepth4Success {
		t.Fatal("expected depth 4 to succeed under DefaultMaxSubagentDepth=4")
	}
	if !sawDepth5Error {
		t.Fatal("expected depth 5 to fail closed with ErrMaxDepthExceeded")
	}

	// Check Option helpers and ApplyAgentOptions for MaxSubagentDepth.
	a := mustAgent(t, agent.Config{
		Name:             "opt-agent",
		Model:            &scriptModel{},
		MaxSubagentDepth: 2,
	})
	if got := a.ApplyAgentOptions(agent.RunOptions{}); got.MaxSubagentDepth != 2 {
		t.Fatalf("inherited MaxSubagentDepth = %d, want 2", got.MaxSubagentDepth)
	}
	var opts agent.RunOptions
	agent.WithMaxSubagentDepth(3)(&opts)
	agent.WithIsolateBudget(true)(&opts)
	agent.WithDisablePolicyInheritance(true)(&opts)
	agent.WithDisableEventForwarding(true)(&opts)
	if opts.MaxSubagentDepth != 3 || !opts.IsolateBudget || !opts.DisablePolicyInheritance || !opts.DisableEventForwarding {
		t.Fatalf("unexpected resolved options: %+v", opts)
	}
}

func TestAgent_WithoutDefaultToolTimeoutAndPolicyStrictness(t *testing.T) {
	if agent.WithoutDefaultToolTimeout(nil) != nil {
		t.Fatal("WithoutDefaultToolTimeout(nil) should return nil")
	}
	var sawDeadline bool
	custom := tool.MustNew(tool.Config[struct{}, string]{
		ID: "exempt",
		Execute: func(ctx context.Context, _ struct{}) (string, error) {
			_, sawDeadline = ctx.Deadline()
			return "ok", nil
		},
	})
	wrapped := agent.WithoutDefaultToolTimeout(agent.WithoutDefaultToolTimeout(custom))
	a := mustAgent(t, agent.Config{
		Name:        "exempt-host",
		Model:       &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "c1", Name: "exempt", Input: json.RawMessage(`{}`)}), finalText("done")}},
		Tools:       []tool.Tool{wrapped},
		ToolTimeout: 20 * time.Millisecond,
	})
	if _, err := a.Generate(context.Background(), "go"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if sawDeadline {
		t.Fatal("WithoutDefaultToolTimeout tool should not see parent ToolTimeout deadline")
	}

	// Parent DecisionUnknown beats child Ask; parent Terminate beats child Allow.
	var riskyRan atomic.Bool
	risky := tool.MustNew(tool.Config[struct{}, string]{
		ID: "risky",
		Execute: func(context.Context, struct{}) (string, error) {
			riskyRan.Store(true)
			return "ran", nil
		},
	})
	child := mustAgent(t, agent.Config{
		Name:     "child",
		Model:    &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "r1", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
		Tools:    []tool.Tool{risky},
		Policy:   agent.Hooks{OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) { return agent.Ask, nil }},
		Approver: agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) { return true, nil }),
	})
	parentUnknown := mustAgent(t, agent.Config{
		Name:  "p_unknown",
		Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "c1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
		Tools: []tool.Tool{child.AsTool()},
		Policy: agent.Hooks{OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
			if req.Call.Name == "risky" {
				return agent.DecisionUnknown, nil
			}
			return agent.Allow, nil
		}},
	})
	if _, err := parentUnknown.Generate(context.Background(), "go"); err != nil {
		t.Fatalf("parentUnknown.Generate: %v", err)
	}
	if riskyRan.Load() {
		t.Fatal("parent DecisionUnknown should deny even when child says Ask with approver")
	}

	// Terminate propagates from parent policy into child.
	childAllow := mustAgent(t, agent.Config{
		Name:   "child_allow",
		Model:  &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "r1", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("never")}},
		Tools:  []tool.Tool{risky},
		Policy: agent.Hooks{OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) { return agent.Allow, nil }},
	})
	parentTerm := mustAgent(t, agent.Config{
		Name:  "p_term",
		Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "c1", Name: "child_allow", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
		Tools: []tool.Tool{childAllow.AsTool()},
		Policy: agent.Hooks{OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
			if req.Call.Name == "risky" {
				return agent.Terminate, nil
			}
			return agent.Allow, nil
		}},
	})
	sink := &eventRecorder{}
	if _, err := parentTerm.Generate(context.Background(), "go", agent.WithSink(sink)); err != nil {
		t.Fatalf("parentTerm.Generate: %v", err)
	}
	var sawChildTerminated bool
	for _, ev := range sink.Events() {
		if sub, ok := ev.(agent.SubagentEvent); ok {
			if end, ok := sub.Event.(agent.RunEnd); ok && errors.Is(end.Err, agent.ErrTerminated) {
				sawChildTerminated = true
			}
		}
	}
	if !sawChildTerminated {
		t.Fatal("expected child to terminate with ErrTerminated when parent policy returns Terminate")
	}
}

func TestAgent_AsTypedToolCustomFormatAndMalformedOutput(t *testing.T) {
	childMalformed := mustAgent(t, agent.Config{
		Name:  "malformed",
		Model: &scriptModel{steps: []step{finalText("not json")}},
	})
	typedBad, err := agent.AsTypedTool(childMalformed, agent.TypedSubagentConfig[typedQuery, typedAnswer]{})
	if err != nil {
		t.Fatalf("AsTypedTool: %v", err)
	}
	if _, err := typedBad.Execute(context.Background(), tool.Call{
		ID:        "c1",
		Name:      "malformed",
		Arguments: json.RawMessage(`{"topic":"go","limit":1}`),
	}); !errors.Is(err, tool.ErrInvalidInput) {
		t.Fatalf("malformed output err = %v, want ErrInvalidInput", err)
	}

	childGood := mustAgent(t, agent.Config{
		Name:  "good",
		Model: &scriptModel{steps: []step{finalText(`{"summary":"ok","count":7}`)}},
	})
	typedGood, err := agent.AsTypedTool(childGood, agent.TypedSubagentConfig[typedQuery, typedAnswer]{
		FormatResult: func(_ context.Context, out typedAnswer, _ *agent.Response, summary agent.SubagentResult) (tool.Result, error) {
			return tool.Result{
				Content: []llm.Part{llm.NewTextPart(out.Summary + ":" + summary.Agent)},
				Data:    out,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("AsTypedTool: %v", err)
	}
	res, err := typedGood.Execute(context.Background(), tool.Call{
		ID:        "c2",
		Name:      "good",
		Arguments: json.RawMessage(`{"topic":"go","limit":1}`),
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Text() != "ok:good" {
		t.Fatalf("res.Text() = %q, want ok:good", res.Text())
	}
}

func TestAgent_StreamSubagentEventCorrelationParallel(t *testing.T) {
	c1 := mustAgent(t, agent.Config{Name: "worker1", Model: &scriptModel{steps: []step{finalText("one")}}})
	c2 := mustAgent(t, agent.Config{Name: "worker2", Model: &scriptModel{steps: []step{finalText("two")}}})

	parent := mustAgent(t, agent.Config{
		Name: "coordinator",
		Model: &scriptModel{steps: []step{
			toolCallStep(
				llm.ToolCall{CallID: "call_w1", Name: "worker1", Input: json.RawMessage(`{"prompt":"a"}`)},
				llm.ToolCall{CallID: "call_w2", Name: "worker2", Input: json.RawMessage(`{"prompt":"b"}`)},
			),
			finalText("all done"),
		}},
		Tools: []tool.Tool{c1.AsTool(), c2.AsTool()},
	})

	run, err := parent.Stream(context.Background(), "go")
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	byCall := map[string]int{}
	for ev := range run.Events() {
		if sub, ok := ev.(agent.SubagentEvent); ok {
			// Mutate slices/session in consumer to verify isolation.
			if len(sub.AgentPath) > 0 {
				sub.AgentPath[0] = "tampered"
			}
			byCall[sub.ParentCallID]++
		}
	}
	resp, err := run.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if resp.Text != "all done" {
		t.Fatalf("Text = %q", resp.Text)
	}
	if byCall["call_w1"] == 0 || byCall["call_w2"] == 0 {
		t.Fatalf("expected correlated events for both parallel subagents, got %+v", byCall)
	}
}

func TestAgent_ParentApproverAuthorityPreservedOnInheritedAsk(t *testing.T) {
	t.Run("parent Ask and denying parent Approver beats child Allow and allow-all Approver", func(t *testing.T) {
		var executed atomic.Bool
		var parentCalls, childCalls atomic.Int32
		risky := tool.MustNew(tool.Config[struct{}, string]{
			ID: "risky",
			Execute: func(context.Context, struct{}) (string, error) {
				executed.Store(true)
				return "ran", nil
			},
		})
		makeApprover := func(counter *atomic.Int32, allow bool) agent.Approver {
			return agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
				counter.Add(1)
				return allow, nil
			})
		}

		child := mustAgent(t, agent.Config{
			Name:     "child",
			Model:    &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools:    []tool.Tool{risky},
			Policy:   agent.Hooks{OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) { return agent.Allow, nil }},
			Approver: makeApprover(&childCalls, true),
		})
		parent := mustAgent(t, agent.Config{
			Name:  "parent",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools: []tool.Tool{child.AsTool()},
			Policy: agent.Hooks{OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if req.Call.Name == "risky" {
					return agent.Ask, nil
				}
				return agent.Allow, nil
			}},
			Approver: makeApprover(&parentCalls, false),
		})
		if _, err := parent.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if executed.Load() {
			t.Fatal("child executed risky tool despite denying parent Approver")
		}
		if parentCalls.Load() != 1 {
			t.Fatalf("parent approver calls = %d, want 1", parentCalls.Load())
		}
		if childCalls.Load() != 0 {
			t.Fatalf("child approver calls = %d, want 0", childCalls.Load())
		}
	})

	t.Run("parent Ask without parent Approver cannot be satisfied by child Approver", func(t *testing.T) {
		var executed atomic.Bool
		var childCalls atomic.Int32
		risky := tool.MustNew(tool.Config[struct{}, string]{
			ID: "risky",
			Execute: func(context.Context, struct{}) (string, error) {
				executed.Store(true)
				return "ran", nil
			},
		})
		child := mustAgent(t, agent.Config{
			Name:  "child",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools: []tool.Tool{risky},
			Policy: agent.Hooks{OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) {
				return agent.Allow, nil
			}},
			Approver: agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
				childCalls.Add(1)
				return true, nil
			}),
		})
		parent := mustAgent(t, agent.Config{
			Name:  "parent",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools: []tool.Tool{child.AsTool()},
			Policy: agent.Hooks{OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if req.Call.Name == "risky" {
					return agent.Ask, nil
				}
				return agent.Allow, nil
			}},
		})
		if _, err := parent.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if executed.Load() {
			t.Fatal("child executed risky tool despite missing parent Approver")
		}
		if childCalls.Load() != 0 {
			t.Fatalf("child approver calls = %d, want 0", childCalls.Load())
		}
	})

	t.Run("inherited parent Approver is prompted only once when both parent and child Ask", func(t *testing.T) {
		var executed atomic.Bool
		var parentCalls atomic.Int32
		risky := tool.MustNew(tool.Config[struct{}, string]{
			ID: "risky",
			Execute: func(context.Context, struct{}) (string, error) {
				executed.Store(true)
				return "ran", nil
			},
		})
		child := mustAgent(t, agent.Config{
			Name:   "child",
			Model:  &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "rk", Name: "risky", Input: json.RawMessage(`{}`)}), finalText("done")}},
			Tools:  []tool.Tool{risky},
			Policy: agent.Hooks{OnBeforeTool: func(context.Context, *agent.ToolRequest) (agent.Decision, error) { return agent.Ask, nil }},
		})
		parent := mustAgent(t, agent.Config{
			Name:  "parent",
			Model: &scriptModel{steps: []step{toolCallStep(llm.ToolCall{CallID: "ch", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}), finalText("done")}},
			Tools: []tool.Tool{child.AsTool()},
			Policy: agent.Hooks{OnBeforeTool: func(_ context.Context, req *agent.ToolRequest) (agent.Decision, error) {
				if req.Call.Name == "risky" {
					return agent.Ask, nil
				}
				return agent.Allow, nil
			}},
			Approver: agent.ApproverFunc(func(context.Context, agent.ToolRequest) (bool, error) {
				parentCalls.Add(1)
				return true, nil
			}),
		})
		if _, err := parent.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if !executed.Load() {
			t.Fatal("expected tool to run after inherited approval")
		}
		if parentCalls.Load() != 1 {
			t.Fatalf("inherited approver calls = %d, want 1 (no double prompting)", parentCalls.Load())
		}
	})
}

func TestAgent_AsToolExecutionModeFollowsSession(t *testing.T) {
	child := mustAgent(t, agent.Config{
		Name:  "worker",
		Model: &scriptModel{steps: []step{finalText("ok")}},
	})

	if got := child.AsTool().Spec().ExecutionMode; got != tool.ExecutionParallel {
		t.Fatalf("AsTool().Spec().ExecutionMode = %q, want %q", got, tool.ExecutionParallel)
	}
	if got := child.AsToolWith(agent.AsToolConfig{}).Spec().ExecutionMode; got != tool.ExecutionParallel {
		t.Fatalf("AsToolWith(no session).Spec().ExecutionMode = %q, want %q", got, tool.ExecutionParallel)
	}
	sessTool := child.AsToolWith(agent.AsToolConfig{
		Options: agent.RunOptions{Session: &session.Session{ID: "shared-sess"}},
	})
	if got := sessTool.Spec().ExecutionMode; got != tool.ExecutionSequential {
		t.Fatalf("AsToolWith(with session).Spec().ExecutionMode = %q, want %q", got, tool.ExecutionSequential)
	}

	typedNoSess, err := agent.AsTypedTool(child, agent.TypedSubagentConfig[typedQuery, typedAnswer]{})
	if err != nil {
		t.Fatalf("AsTypedTool(no session): %v", err)
	}
	if got := typedNoSess.Spec().ExecutionMode; got != tool.ExecutionParallel {
		t.Fatalf("AsTypedTool(no session).Spec().ExecutionMode = %q, want %q", got, tool.ExecutionParallel)
	}

	typedWithSess, err := agent.AsTypedTool(child, agent.TypedSubagentConfig[typedQuery, typedAnswer]{
		Options: agent.RunOptions{Session: &session.Session{ID: "shared-typed-sess"}},
	})
	if err != nil {
		t.Fatalf("AsTypedTool(with session): %v", err)
	}
	if got := typedWithSess.Spec().ExecutionMode; got != tool.ExecutionSequential {
		t.Fatalf("AsTypedTool(with session).Spec().ExecutionMode = %q, want %q", got, tool.ExecutionSequential)
	}
}
