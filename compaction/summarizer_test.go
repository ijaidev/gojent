package compaction_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/tool"
)

type summarizerModelStub struct {
	mu      sync.Mutex
	modelID string
	limits  llm.Limits
	calls   []llm.Request
	handler func(ctx context.Context, req *llm.Request) (*llm.Response, error)
}

var _ llm.Model = (*summarizerModelStub)(nil)

func (m *summarizerModelStub) ModelID() string {
	if m.modelID != "" {
		return m.modelID
	}
	return "summarizer-stub"
}

func (m *summarizerModelStub) Info() llm.Info {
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

func (m *summarizerModelStub) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	m.mu.Lock()
	m.calls = append(m.calls, *req.Clone())
	handler := m.handler
	m.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if handler != nil {
		return handler(ctx, req)
	}
	return &llm.Response{
		Message:      llm.AssistantMessage("Concise summary of earlier turns."),
		Status:       llm.MessageStatusCompleted,
		FinishReason: llm.FinishReasonStop,
		Usage: llm.Usage{
			PromptTokens:     25,
			CompletionTokens: 10,
			TotalTokens:      35,
		},
	}, nil
}

func (m *summarizerModelStub) Calls() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]llm.Request, len(m.calls))
	for i := range m.calls {
		out[i] = *m.calls[i].Clone()
	}
	return out
}

func (m *summarizerModelStub) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func makeRichTurn(t *testing.T, label, toolPayload string) []llm.Message {
	t.Helper()

	reason := llm.NewReasoningPart("private thought " + label)
	reason.Summary = []string{"hidden summary " + label}
	if err := reason.Set("google", map[string]string{"signature": "sig-secret-" + label}); err != nil {
		t.Fatalf("reason.Set: %v", err)
	}

	call1 := llm.NewToolCallPart(llm.ToolCall{
		CallID: "call-a-" + label,
		Name:   "read_file",
		Kind:   llm.ToolKindFunction,
		Input:  json.RawMessage(`{"path":"` + label + `.go"}`),
	})
	if err := call1.Set("google", map[string]string{"sig": "call-sig-" + label}); err != nil {
		t.Fatalf("call1.Set: %v", err)
	}
	call2 := llm.NewToolCallPart(llm.ToolCall{
		CallID: "call-b-" + label,
		Name:   "grep",
		Kind:   llm.ToolKindMCP,
		Input:  json.RawMessage(`{"pattern":"` + label + `"}`),
	})

	assistantCall := llm.AssistantMessageWithParts(reason, call1, call2)
	assistantCall.ItemID = "item-" + label
	assistantCall.Phase = "commentary"
	assistantCall.Provider = make(llm.ProviderData)
	if err := assistantCall.Provider.Set("openai", map[string]string{"item_id": "msg-" + label}); err != nil {
		t.Fatalf("assistantCall.Provider.Set: %v", err)
	}

	res1 := llm.NewToolResultPart(llm.ToolResult{
		CallID:  "call-a-" + label,
		Name:    "read_file",
		Kind:    llm.ToolKindFunction,
		Status:  llm.ToolStatusCompleted,
		Content: []llm.Part{llm.NewTextPart(toolPayload)},
	})
	if err := res1.Set("anthropic", map[string]string{"tag": "res-meta-" + label}); err != nil {
		t.Fatalf("res1.Set: %v", err)
	}
	res2 := llm.NewToolResultPart(llm.ToolResult{
		CallID:     "call-b-" + label,
		Name:       "grep",
		Kind:       llm.ToolKindMCP,
		Status:     llm.ToolStatusCompleted,
		Structured: json.RawMessage(`{"matches":2}`),
	})

	return []llm.Message{
		llm.UserMessage("user turn " + label),
		assistantCall,
		llm.UserMessageWithParts(res1, res2),
		llm.AssistantMessage("answer " + label),
	}
}

func TestNewSummarizer_Validation(t *testing.T) {
	t.Parallel()

	var typedNilModel *summarizerModelStub
	validModel := &summarizerModelStub{}

	bad := []compaction.SummarizerConfig{
		{},
		{Model: typedNilModel},
		{Model: validModel, TriggerTokens: -1},
		{Model: validModel, TriggerFraction: -0.05},
		{Model: validModel, TriggerFraction: 1.05},
		{Model: validModel, TriggerFraction: math.NaN()},
		{Model: validModel, TriggerFraction: math.Inf(1)},
		{Model: validModel, ProtectRecentTurns: -1},
		{Model: validModel, MaxOutputTokens: -1},
		{Model: validModel, PartByteLimit: -1},
	}
	for i, cfg := range bad {
		if _, err := compaction.NewSummarizer(cfg); !errors.Is(err, compaction.ErrInvalidConfig) {
			t.Errorf("case %d (%+v): err = %v, want ErrInvalidConfig", i, cfg, err)
		}
	}

	var nilSummarizer *compaction.Summarizer
	if _, err := nilSummarizer.Compact(context.Background(), agent.CompactionRequest{}); !errors.Is(err, compaction.ErrNilCompactor) {
		t.Errorf("nil receiver Compact err = %v, want ErrNilCompactor", err)
	}
}

func TestSummarizer_S9_NoOpConditions(t *testing.T) {
	t.Parallel()

	t.Run("empty, system-only, and single-turn transcripts never call model", func(t *testing.T) {
		t.Parallel()

		model := &summarizerModelStub{limits: llm.Limits{ContextWindow: 100}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         model,
			TriggerTokens: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		cases := []struct {
			name    string
			trigger agent.CompactionTrigger
			msgs    []llm.Message
		}{
			{name: "empty", trigger: agent.CompactionProactive},
			{
				name:    "system_only",
				trigger: agent.CompactionProactive,
				msgs:    []llm.Message{llm.SystemMessage("sys"), llm.DeveloperMessage("dev")},
			},
			{
				name:    "single_turn_proactive",
				trigger: agent.CompactionProactive,
				msgs:    append([]llm.Message{llm.SystemMessage("sys")}, makeRichTurn(t, "only", "data")...),
			},
			{
				name:    "single_turn_reactive",
				trigger: agent.CompactionReactive,
				msgs:    makeRichTurn(t, "only", "data"),
			},
		}

		for _, tc := range cases {
			res, err := s.Compact(context.Background(), agent.CompactionRequest{
				Trigger:  tc.trigger,
				Messages: tc.msgs,
				Limits:   llm.Limits{ContextWindow: 10},
			})
			if err != nil {
				t.Fatalf("%s: Compact err = %v", tc.name, err)
			}
			if res.Compacted {
				t.Fatalf("%s: Compacted = true, want false", tc.name)
			}
		}
		if model.CallCount() != 0 {
			t.Fatalf("model calls = %d, want 0", model.CallCount())
		}
	})

	t.Run("below threshold or unknown window on proactive skips model call", func(t *testing.T) {
		t.Parallel()

		model := &summarizerModelStub{limits: llm.Limits{ContextWindow: 10_000}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              model,
			ProtectRecentTurns: 2,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		msgs := append(
			[]llm.Message{llm.UserMessage("u0"), llm.AssistantMessage("a0")},
			[]llm.Message{llm.UserMessage("u1"), llm.AssistantMessage("a1")}...,
		)
		msgs = append(msgs, llm.UserMessage("u2"), llm.AssistantMessage("a2"))

		// Below default 0.80 * 10000 = 8000 tokens.
		res, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 10_000},
		})
		if err != nil || res.Compacted {
			t.Fatalf("below threshold = (%+v, %v), want Compacted=false", res, err)
		}

		// Unknown ContextWindow with no explicit TriggerTokens.
		res, err = s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || res.Compacted {
			t.Fatalf("unknown window = (%+v, %v), want Compacted=false", res, err)
		}

		// Insufficient older turns relative to ProtectRecentTurns=2.
		twoTurns := msgs[:4]
		sLowThresh, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              model,
			TriggerTokens:      1,
			ProtectRecentTurns: 2,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}
		res, err = sLowThresh.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: twoTurns,
		})
		if err != nil || res.Compacted {
			t.Fatalf("proactive len(turns)<=ProtectRecentTurns = (%+v, %v), want Compacted=false", res, err)
		}

		if model.CallCount() != 0 {
			t.Fatalf("model calls = %d, want 0", model.CallCount())
		}
	})
}

func TestSummarizer_S9_SummarizationTailProtectionAndFlattening(t *testing.T) {
	t.Parallel()

	t.Run("preserves prefix and recent tail verbatim, skips reasoning/signatures, and reports usage", func(t *testing.T) {
		t.Parallel()

		wantUsage := llm.Usage{
			PromptTokens:     120,
			CompletionTokens: 45,
			TotalTokens:      165,
			ReasoningTokens:  12,
		}
		model := &summarizerModelStub{
			limits: llm.Limits{ContextWindow: 16_000, MaxOutput: 1_000},
			handler: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
				if req.MaxTokens == nil || *req.MaxTokens != 300 {
					t.Errorf("MaxTokens = %v, want 300", req.MaxTokens)
				}
				return &llm.Response{
					Message:      llm.AssistantMessage("  Decisions: keep auth.go; next step: run tests.  "),
					Status:       llm.MessageStatusCompleted,
					FinishReason: llm.FinishReasonStop,
					Usage:        wantUsage,
				}, nil
			},
		}

		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              model,
			Instructions:       "Keep file paths and test commands.",
			SummaryPrefix:      "[Compacted context]\n",
			TriggerFraction:    0.50,
			ProtectRecentTurns: 1,
			MaxOutputTokens:    300,
			PartByteLimit:      40,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		imgPart := llm.FileFromBytes([]byte("png-bytes"), "image/png")
		imgPart.Filename = "chart.png"
		docPart := llm.FileFromURL("https://example.com/spec.pdf", "application/pdf")
		docPart.Filename = "spec.pdf"
		refusalAssistant := llm.AssistantMessageWithParts(
			llm.NewRefusalPart("cannot run rm -rf"),
			imgPart,
			docPart,
			llm.FileFromID("file_123", "text/plain"),
		)
		fileToolRes := llm.NewToolResultPart(llm.ToolResult{
			CallID:        "call-f-1",
			Name:          "inspect",
			Kind:          llm.ToolKindFunction,
			Status:        llm.ToolStatusError,
			Content:       []llm.Part{llm.FileFromURL("https://example.com/out.png", "image/png")},
			InputRequests: json.RawMessage(`[{"confirm":true}]`),
		})
		turn0 := makeRichTurn(t, "t0", strings.Repeat("Z", 120))
		turn1 := []llm.Message{
			llm.UserMessage("please check image and file"),
			llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "call-f-1", Name: "inspect"})),
			llm.UserMessageWithParts(fileToolRes),
			refusalAssistant,
		}
		turn2 := makeRichTurn(t, "t2", "recent output stays verbatim")

		var msgs []llm.Message
		msgs = append(msgs, llm.SystemMessage("system rule"), llm.DeveloperMessage("dev rule"))
		msgs = append(msgs, turn0...)
		msgs = append(msgs, turn1...)
		msgs = append(msgs, turn2...)
		origJSON, err := json.Marshal(msgs)
		if err != nil {
			t.Fatalf("Marshal orig: %v", err)
		}

		res, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 100}, // threshold = 50, easily exceeded
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true")
		}
		if res.Usage != wantUsage {
			t.Errorf("Usage = %+v, want %+v", res.Usage, wantUsage)
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}

		// Caller slice was not mutated.
		afterOrigJSON, _ := json.Marshal(msgs)
		if !bytes.Equal(origJSON, afterOrigJSON) {
			t.Fatal("input messages mutated")
		}

		// Reassembled structure: 2 prefix + 1 summary + len(turn2) (4) = 7.
		if len(res.Messages) != 2+1+len(turn2) {
			t.Fatalf("len(res.Messages) = %d, want %d", len(res.Messages), 3+len(turn2))
		}
		if res.Messages[0].Text() != "system rule" || res.Messages[1].Text() != "dev rule" {
			t.Fatalf("leading prefix lost: %+v", res.Messages[:2])
		}
		if res.Messages[2].Role != llm.RoleUser || res.Messages[2].Text() != "[Compacted context]\nDecisions: keep auth.go; next step: run tests." {
			t.Fatalf("unexpected summary message: %+v", res.Messages[2])
		}

		// Protected tail keeps parallel tool calls, tool results, and replay metadata verbatim.
		tail := res.Messages[3:]
		wantTailJSON, _ := json.Marshal(turn2)
		gotTailJSON, _ := json.Marshal(tail)
		if !bytes.Equal(wantTailJSON, gotTailJSON) {
			t.Fatalf("protected tail altered:\ngot:  %s\nwant: %s", gotTailJSON, wantTailJSON)
		}
		var sig map[string]string
		if err := tail[1].Content[0].(*llm.ReasoningPart).Get("google", &sig); err != nil || sig["signature"] != "sig-secret-t2" {
			t.Errorf("protected tail reasoning signature lost: %v / %v", sig, err)
		}

		// Inspect the system/user prompt pair sent to the summarizer model.
		calls := model.Calls()
		if len(calls) != 1 || len(calls[0].Messages) != 2 {
			t.Fatalf("unexpected summarizer calls: %+v", calls)
		}
		if calls[0].Messages[0].Role != llm.RoleSystem || calls[0].Messages[1].Role != llm.RoleUser {
			t.Fatalf("unexpected summarizer message roles: %v, %v", calls[0].Messages[0].Role, calls[0].Messages[1].Role)
		}
		sysPrompt := calls[0].Messages[0].Text()
		if !strings.Contains(sysPrompt, "Keep file paths and test commands.") {
			t.Errorf("summarizer system prompt missing caller instructions:\n%s", sysPrompt)
		}
		prompt := calls[0].Messages[1].Text()
		for _, want := range []string{
			"<conversation_transcript>",
			"user turn t0",
			"[tool call read_file",
			"[tool result read_file (completed): " + strings.Repeat("Z", 40) + "...[truncated]]",
			`[tool result grep (completed): {"matches":2}]`,
			"[refusal] cannot run rm -rf",
			"[image chart.png (image/png)]",
			"[file spec.pdf https://example.com/spec.pdf]",
			"[file file_123 (text/plain)]",
			"[tool call inspect]",
			`[tool result inspect (error): [image image/png]` + "\n" + `[{"confirm":true}]]`,
		} {
			if !strings.Contains(prompt, want) {
				t.Errorf("summarizer prompt missing %q:\n%s", want, prompt)
			}
		}
		for _, forbidden := range []string{
			"system rule",
			"dev rule",
			"user turn t2",
			"recent output stays verbatim",
			"private thought",
			"hidden summary",
			"sig-secret",
			"call-sig",
			"res-meta",
		} {
			if strings.Contains(prompt, forbidden) {
				t.Errorf("summarizer prompt leaked %q:\n%s", forbidden, prompt)
			}
		}
	})

	t.Run("reactive compacts even below threshold/unknown window and falls back to ProtectRecentTurns=1", func(t *testing.T) {
		t.Parallel()

		model := &summarizerModelStub{limits: llm.Limits{ContextWindow: 8000}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              model,
			TriggerTokens:      50_000,
			ProtectRecentTurns: 3,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		msgs := []llm.Message{
			llm.UserMessage("older turn"),
			llm.AssistantMessage("older answer"),
			llm.UserMessage("newest turn"),
			llm.AssistantMessage("newest answer"),
		}
		res, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionReactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false on reactive trigger, want true")
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}
		if len(res.Messages) != 3 {
			t.Fatalf("len(res.Messages) = %d, want 3 (summary + newest turn)", len(res.Messages))
		}
		if res.Messages[1].Text() != "newest turn" || res.Messages[2].Text() != "newest answer" {
			t.Fatalf("wrong tail retained: %+v", res.Messages[1:])
		}
	})

	t.Run("UTF-8 part truncation never splits multi-byte runes", func(t *testing.T) {
		t.Parallel()

		model := &summarizerModelStub{limits: llm.Limits{ContextWindow: 8000}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         model,
			TriggerTokens: 1,
			PartByteLimit: 5, // "€" is 3 bytes, "€€" is 6 bytes -> cuts cleanly at 3 bytes
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		msgs := []llm.Message{
			llm.UserMessage("€€€"),
			llm.AssistantMessage("ok"),
			llm.UserMessage("newest"),
			llm.AssistantMessage("done"),
		}
		if _, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 100},
		}); err != nil {
			t.Fatalf("Compact: %v", err)
		}
		prompt := model.Calls()[0].Messages[1].Text()
		if !strings.Contains(prompt, "€...[truncated]") {
			t.Fatalf("expected clean UTF-8 truncation, got:\n%s", prompt)
		}
	})
}

func TestSummarizer_S9_BoundedContextWindowAndTinyWindows(t *testing.T) {
	t.Parallel()

	t.Run("truncates older transcript tail cleanly within summarizer ContextWindow", func(t *testing.T) {
		t.Parallel()

		const summarizerWindow = 320
		const summarizerMaxOut = 80
		model := &summarizerModelStub{
			limits: llm.Limits{ContextWindow: summarizerWindow, MaxOutput: summarizerMaxOut},
			handler: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
				if got := compaction.EstimateTokens(req.Messages); got+summarizerMaxOut > summarizerWindow {
					return nil, &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("summarizer overflowed")}
				}
				return &llm.Response{
					Message:      llm.AssistantMessage("bounded summary"),
					FinishReason: llm.FinishReasonStop,
					Usage:        llm.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
				}, nil
			},
		}

		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         model,
			TriggerTokens: 10,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		// Older turns total several thousand bytes (with multi-byte UTF-8 runes), far > 320 tokens.
		msgs := []llm.Message{
			llm.UserMessage("VERY_OLD_TURN " + strings.Repeat("α", 900)),
			llm.AssistantMessage("OLD_REPLY " + strings.Repeat("β", 900)),
			llm.UserMessage("FRESHER_OLDER_TURN"),
			llm.AssistantMessage("FRESHER_OLDER_REPLY"),
			llm.UserMessage("newest turn"),
			llm.AssistantMessage("newest reply"),
		}

		res, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 100},
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true")
		}

		calls := model.Calls()
		if len(calls) != 1 {
			t.Fatalf("calls = %d, want 1", len(calls))
		}
		if calls[0].MaxTokens == nil || *calls[0].MaxTokens != summarizerMaxOut {
			t.Errorf("MaxTokens = %v, want reserved %d", calls[0].MaxTokens, summarizerMaxOut)
		}
		prompt := calls[0].Messages[1].Text()
		if !strings.Contains(prompt, "[Earlier transcript omitted during compaction.]") {
			t.Errorf("expected omission marker in bounded prompt:\n%s", prompt)
		}
		if strings.Contains(prompt, "VERY_OLD_TURN") {
			t.Errorf("oldest text should have been omitted from bounded prompt")
		}
		if !strings.Contains(prompt, "FRESHER_OLDER_REPLY") {
			t.Errorf("fresher tail of older turns should be preserved:\n%s", prompt)
		}
		if gotTokens := compaction.EstimateTokens(calls[0].Messages); gotTokens > summarizerWindow-summarizerMaxOut {
			t.Errorf("summarizer input tokens = %d, exceed budget %d", gotTokens, summarizerWindow-summarizerMaxOut)
		}
	})

	t.Run("tiny summarizer context window fails closed without overflowing model", func(t *testing.T) {
		t.Parallel()

		model := &summarizerModelStub{
			limits: llm.Limits{ContextWindow: 25, MaxOutput: 10},
		}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         model,
			TriggerTokens: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		msgs := []llm.Message{
			llm.UserMessage("old"),
			llm.AssistantMessage("old a"),
			llm.UserMessage("new"),
			llm.AssistantMessage("new a"),
		}
		res, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 100},
		})
		if err == nil {
			t.Fatal("expected error for tiny summarizer context window, got nil")
		}
		if res.Compacted {
			t.Fatal("Compacted must be false on budget failure")
		}
		if model.CallCount() != 0 {
			t.Fatalf("model calls = %d, want 0 when window has no room", model.CallCount())
		}
	})

	t.Run("custom Estimator and unknown ContextWindow fallback bound transcript", func(t *testing.T) {
		t.Parallel()

		// Custom estimator counts 1 token per 2 bytes.
		customEst := compaction.TokenEstimatorFunc(func(messages []llm.Message) int {
			total := 0
			for i := range messages {
				total += (len(messages[i].Text()) + 1) / 2
			}
			return total
		})

		model := &summarizerModelStub{limits: llm.Limits{ContextWindow: 600, MaxOutput: 100}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         model,
			TriggerTokens: 50,
			Estimator:     customEst,
		})
		if err != nil {
			t.Fatalf("NewSummarizer custom est: %v", err)
		}

		msgs := []llm.Message{
			llm.UserMessage("OLD_MARKER " + strings.Repeat("a", 2000)),
			llm.AssistantMessage("FRESH_OLDER_REPLY"),
			llm.UserMessage("latest"),
			llm.AssistantMessage("done"),
		}
		if _, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
			Limits:   llm.Limits{ContextWindow: 2000},
		}); err != nil {
			t.Fatalf("Compact custom est: %v", err)
		}
		calls := model.Calls()
		if len(calls) != 1 {
			t.Fatalf("calls = %d, want 1", len(calls))
		}
		if got := customEst.Estimate(calls[0].Messages); got > 500 {
			t.Errorf("custom estimator tokens = %d, want <= 500", got)
		}
		if !strings.Contains(calls[0].Messages[1].Text(), "FRESH_OLDER_REPLY") {
			t.Errorf("fresh older reply lost under custom estimator")
		}

		// Unknown ContextWindow (0) still bounds multi-hundred-KiB transcripts via fallback byte cap.
		unkModel := &summarizerModelStub{limits: llm.Limits{}}
		sUnk, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         unkModel,
			TriggerTokens: 1,
			PartByteLimit: 400 << 10,
		})
		if err != nil {
			t.Fatalf("NewSummarizer unknown window: %v", err)
		}
		hugeMsgs := []llm.Message{
			llm.UserMessage("TOO_OLD " + strings.Repeat("x", 300<<10)),
			llm.AssistantMessage("RECENT_OLDER_KEEP"),
			llm.UserMessage("tail"),
			llm.AssistantMessage("tail ans"),
		}
		if _, err := sUnk.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: hugeMsgs,
		}); err != nil {
			t.Fatalf("Compact unknown window: %v", err)
		}
		unkPrompt := unkModel.Calls()[0].Messages[1].Text()
		if !strings.Contains(unkPrompt, "[Earlier transcript omitted during compaction.]") ||
			strings.Contains(unkPrompt, "TOO_OLD") ||
			!strings.Contains(unkPrompt, "RECENT_OLDER_KEEP") {
			t.Fatalf("unknown-window fallback truncation did not keep recent tail cleanly")
		}
	})

	t.Run("sequential compaction rolls prior summary into updated summary cleanly", func(t *testing.T) {
		t.Parallel()

		round := 0
		model := &summarizerModelStub{
			limits: llm.Limits{ContextWindow: 8000},
			handler: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
				round++
				if round == 1 {
					return &llm.Response{
						Message:      llm.AssistantMessage("Summary round 1"),
						FinishReason: llm.FinishReasonStop,
					}, nil
				}
				return &llm.Response{
					Message:      llm.AssistantMessage("Summary round 2 (includes round 1)"),
					FinishReason: llm.FinishReasonStop,
				}, nil
			},
		}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              model,
			TriggerTokens:      1,
			ProtectRecentTurns: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		firstRes, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger: agent.CompactionProactive,
			Messages: []llm.Message{
				llm.UserMessage("t0"),
				llm.AssistantMessage("a0"),
				llm.UserMessage("t1"),
				llm.AssistantMessage("a1"),
			},
		})
		if err != nil || !firstRes.Compacted {
			t.Fatalf("round 1 = (%+v, %v)", firstRes, err)
		}

		// Append another turn and run round 2.
		nextInput := append(llm.CloneMessages(firstRes.Messages), llm.UserMessage("t2"), llm.AssistantMessage("a2"))
		secondRes, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: nextInput,
		})
		if err != nil || !secondRes.Compacted {
			t.Fatalf("round 2 = (%+v, %v)", secondRes, err)
		}
		if err := llm.ValidateTranscript(secondRes.Messages); err != nil {
			t.Fatalf("ValidateTranscript round 2: %v", err)
		}
		secondPrompt := model.Calls()[1].Messages[1].Text()
		if !strings.Contains(secondPrompt, "Summary round 1") || !strings.Contains(secondPrompt, "a1") || strings.Contains(secondPrompt, "a2") {
			t.Fatalf("unexpected round 2 prompt:\n%s", secondPrompt)
		}
		if len(secondRes.Messages) != 3 || secondRes.Messages[1].Text() != "t2" {
			t.Fatalf("unexpected round 2 output: %+v", secondRes.Messages)
		}
	})
}

func TestSummarizer_S9_RejectsBadResponsesAndCancellation(t *testing.T) {
	t.Parallel()

	msgs := []llm.Message{
		llm.UserMessage("old q"),
		llm.AssistantMessage("old a"),
		llm.UserMessage("new q"),
		llm.AssistantMessage("new a"),
	}
	incurred := llm.Usage{PromptTokens: 42, CompletionTokens: 8, TotalTokens: 50}

	badCases := []struct {
		name string
		resp *llm.Response
		err  error
	}{
		{name: "nil_response", resp: nil},
		{name: "provider_error", err: errors.New("upstream 500")},
		{
			name: "empty_text",
			resp: &llm.Response{
				Message:      llm.AssistantMessage("   \n\t "),
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
		{
			name: "finish_length",
			resp: &llm.Response{
				Message:      llm.AssistantMessage("truncated summary"),
				FinishReason: llm.FinishReasonLength,
				Usage:        incurred,
			},
		},
		{
			name: "finish_content_filter",
			resp: &llm.Response{
				Message:      llm.AssistantMessage("blocked"),
				FinishReason: llm.FinishReasonContentFilter,
				Usage:        incurred,
			},
		},
		{
			name: "finish_tool",
			resp: &llm.Response{
				Message:      llm.AssistantMessage("calling tool"),
				FinishReason: llm.FinishReasonTool,
				Usage:        incurred,
			},
		},
		{
			name: "response_status_incomplete",
			resp: &llm.Response{
				Message:      llm.AssistantMessage("partial"),
				Status:       llm.MessageStatusIncomplete,
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
		{
			name: "message_status_incomplete",
			resp: &llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.Part{llm.NewTextPart("partial")},
					Status:  llm.MessageStatusIncomplete,
				},
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
		{
			name: "message_status_failed",
			resp: &llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.Part{llm.NewTextPart("failed")},
					Status:  llm.MessageStatusFailed,
				},
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
		{
			name: "non_assistant_role",
			resp: &llm.Response{
				Message:      llm.UserMessage("spoofed role"),
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
		{
			name: "typed_nil_text_part",
			resp: &llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.Part{(*llm.TextPart)(nil), llm.NewTextPart("ok")},
				},
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
		{
			name: "refusal_part",
			resp: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewRefusalPart("refused"),
					llm.NewTextPart("ignored"),
				),
				FinishReason: llm.FinishReasonStop,
				Usage:        incurred,
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			model := &summarizerModelStub{
				limits: llm.Limits{ContextWindow: 8000},
				handler: func(context.Context, *llm.Request) (*llm.Response, error) {
					return tc.resp, tc.err
				},
			}
			s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
				Model:         model,
				TriggerTokens: 1,
			})
			if err != nil {
				t.Fatalf("NewSummarizer: %v", err)
			}

			res, gotErr := s.Compact(context.Background(), agent.CompactionRequest{
				Trigger:  agent.CompactionProactive,
				Messages: msgs,
				Limits:   llm.Limits{ContextWindow: 100},
			})
			if gotErr == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if res.Compacted || len(res.Messages) != 0 {
				t.Fatalf("expected no partial compacted messages on %s: %+v", tc.name, res)
			}
			if tc.resp != nil && res.Usage != incurred {
				t.Errorf("Usage = %+v, want %+v", res.Usage, incurred)
			}
		})
	}

	t.Run("aborts cleanly on pre-canceled and mid-call canceled contexts", func(t *testing.T) {
		t.Parallel()

		model := &summarizerModelStub{limits: llm.Limits{ContextWindow: 8000}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         model,
			TriggerTokens: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		preCtx, preCancel := context.WithCancel(context.Background())
		preCancel()
		res, err := s.Compact(preCtx, agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled err = %v, want context.Canceled", err)
		}
		if res.Compacted || model.CallCount() != 0 {
			t.Fatalf("unexpected compaction or model call on canceled ctx: res=%+v calls=%d", res, model.CallCount())
		}

		midCtx, midCancel := context.WithCancel(context.Background())
		midModel := &summarizerModelStub{
			limits: llm.Limits{ContextWindow: 8000},
			handler: func(context.Context, *llm.Request) (*llm.Response, error) {
				midCancel()
				return &llm.Response{
					Message:      llm.AssistantMessage("should be discarded"),
					FinishReason: llm.FinishReasonStop,
					Usage:        incurred,
				}, nil
			},
		}
		midSum, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         midModel,
			TriggerTokens: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}
		res, err = midSum.Compact(midCtx, agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-canceled err = %v, want context.Canceled", err)
		}
		if res.Compacted || len(res.Messages) != 0 {
			t.Fatalf("canceled call must not return compacted messages: %+v", res)
		}
		if res.Usage != incurred {
			t.Errorf("canceled Usage = %+v, want %+v", res.Usage, incurred)
		}
	})
}

func TestSummarizer_S10_MultiTierChainAndAgentIntegration(t *testing.T) {
	t.Parallel()

	t.Run("Chain(ToolPruner, Summarizer) skips summarizer when pruning reaches budget", func(t *testing.T) {
		t.Parallel()

		msgs := append(
			makeRichTurn(t, "old", strings.Repeat("P", 2400)),
			[]llm.Message{llm.UserMessage("latest"), llm.AssistantMessage("ok")}...,
		)

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 300,
			LowWatermarkTokens:  150,
			ProtectRecentTurns:  1,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}
		sumModel := &summarizerModelStub{limits: llm.Limits{ContextWindow: 8000}}
		summarizer, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              sumModel,
			TriggerTokens:      300,
			ProtectRecentTurns: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages:       []agent.Compactor{pruner, summarizer},
			TargetTokens: 300,
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		res, err := chain.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Compacted {
			t.Fatal("Compacted = false, want true")
		}
		if sumModel.CallCount() != 0 {
			t.Fatalf("summarizer model called %d times, want 0 when pruning suffices", sumModel.CallCount())
		}
		if err := llm.ValidateTranscript(res.Messages); err != nil {
			t.Fatalf("ValidateTranscript: %v", err)
		}

		// Also verify without Chain.TargetTokens: Chain still forwards to Summarizer,
		// which checks its own trigger against the already-pruned transcript and skips the LLM call.
		chainNoTarget, err := compaction.NewChain(compaction.ChainConfig{
			Stages: []agent.Compactor{pruner, summarizer},
		})
		if err != nil {
			t.Fatalf("NewChain no target: %v", err)
		}
		resNoTarget, err := chainNoTarget.Compact(context.Background(), agent.CompactionRequest{
			Trigger:  agent.CompactionProactive,
			Messages: msgs,
		})
		if err != nil || !resNoTarget.Compacted {
			t.Fatalf("no-target chain = (%+v, %v)", resNoTarget, err)
		}
		if sumModel.CallCount() != 0 {
			t.Fatalf("summarizer model called %d times without TargetTokens, want 0", sumModel.CallCount())
		}
	})

	t.Run("Chain(ToolPruner, Summarizer) forwards pruned transcript and rolls up usage into Agent", func(t *testing.T) {
		t.Parallel()

		type in struct {
			Payload string `json:"payload"`
		}
		emitTool := tool.MustNew(tool.Config[in, string]{
			ID:          "emit",
			Description: "emits payload",
			Execute: func(_ context.Context, args in) (string, error) {
				return args.Payload, nil
			},
		})

		store := session.NewMemory()
		sessID := "s-s10-agent"
		resID := "tenant-s10"
		// Seed prior turns: turn 0 has a large tool output that ToolPruner will prune;
		// turns 1..2 are bulky conversational turns so total stays over TargetTokens=350 after pruning.
		if err := store.Append(
			context.Background(),
			session.Session{ID: sessID, ResourceID: resID},
			append(
				makeRichTurn(t, "hist0", strings.Repeat("T", 2400)),
				llm.UserMessage(strings.Repeat("U", 900)),
				llm.AssistantMessage(strings.Repeat("A", 900)),
			)...,
		); err != nil {
			t.Fatalf("seed store: %v", err)
		}

		pruner, err := compaction.NewToolPruner(compaction.ToolPrunerConfig{
			HighWatermarkTokens: 350,
			LowWatermarkTokens:  200,
			ProtectRecentTurns:  1,
		})
		if err != nil {
			t.Fatalf("NewToolPruner: %v", err)
		}
		// Wrap ToolPruner to attach stage-0 usage so we verify multi-stage usage aggregation end to end.
		stage0 := agent.CompactorFunc(func(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
			res, err := pruner.Compact(ctx, req)
			res.Usage = llm.Usage{PromptTokens: 4, CompletionTokens: 1, TotalTokens: 5}
			return res, err
		})

		sumModel := &summarizerModelStub{
			limits: llm.Limits{ContextWindow: 16_000},
			handler: func(_ context.Context, req *llm.Request) (*llm.Response, error) {
				return &llm.Response{
					Message:      llm.AssistantMessage("Pruned tool output and earlier turns summarized."),
					Status:       llm.MessageStatusCompleted,
					FinishReason: llm.FinishReasonStop,
					Usage:        llm.Usage{PromptTokens: 30, CompletionTokens: 10, TotalTokens: 40},
				}, nil
			},
		}
		summarizer, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:              sumModel,
			TriggerTokens:      350,
			ProtectRecentTurns: 1,
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		chain, err := compaction.NewChain(compaction.ChainConfig{
			Stages:       []agent.Compactor{stage0, summarizer},
			TargetTokens: 350,
		})
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}

		mainModel := &scriptTestModel{
			limits: llm.Limits{ContextWindow: 10_000},
			steps: []testStep{
				{response: &llm.Response{
					Message:      llm.AssistantMessage("continued cleanly"),
					FinishReason: llm.FinishReasonStop,
					Usage:        llm.Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25},
				}},
			},
		}

		a, err := agent.New(agent.Config{
			Name:         "chain-sum-agent",
			Instructions: "system guidance",
			Model:        mainModel,
			Tools:        []tool.Tool{emitTool},
			Store:        store,
			Compactor:    chain,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		sink := &sinkRecorder{}
		resp, err := a.Generate(
			context.Background(),
			"current request",
			agent.WithSession(sessID, resID),
			agent.WithSink(sink),
			agent.WithBudget(agent.Budget{MaxTotalTokens: 100}),
		)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "continued cleanly" {
			t.Fatalf("Text = %q, want continued cleanly", resp.Text)
		}

		// Summarizer received the already-pruned transcript (not the raw 2400-byte tool payload).
		sumCalls := sumModel.Calls()
		if len(sumCalls) != 1 {
			t.Fatalf("summarizer calls = %d, want 1", len(sumCalls))
		}
		sumPrompt := sumCalls[0].Messages[1].Text()
		if !strings.Contains(sumPrompt, "[pruned tool output: read_file (2400 bytes)]") {
			t.Errorf("summarizer did not receive pruned tool output placeholder:\n%s", sumPrompt)
		}
		if strings.Contains(sumPrompt, strings.Repeat("T", 200)) {
			t.Errorf("summarizer received unpruned raw tool output")
		}

		// Main model received system guidance + summary message + current request.
		mainCalls := mainModel.Calls()
		if len(mainCalls) != 1 || len(mainCalls[0].Messages) != 3 {
			t.Fatalf("unexpected main model messages: %+v", mainCalls)
		}
		if mainCalls[0].Messages[0].Text() != "system guidance" ||
			!strings.Contains(mainCalls[0].Messages[1].Text(), "Pruned tool output and earlier turns summarized.") ||
			mainCalls[0].Messages[2].Text() != "current request" {
			t.Fatalf("unexpected main model transcript: %+v", mainCalls[0].Messages)
		}

		// Total usage rolls up stage0 (5) + summarizer (40) + main model (25) = 70.
		wantUsage := llm.Usage{PromptTokens: 54, CompletionTokens: 16, TotalTokens: 70}
		if resp.Usage != wantUsage {
			t.Errorf("resp.Usage = %+v, want %+v", resp.Usage, wantUsage)
		}

		// Paired CompactionStart and CompactionEnd events fired with rolled-up compaction usage.
		var sawStart, sawEnd bool
		for _, ev := range sink.Events() {
			switch e := ev.(type) {
			case agent.CompactionStart:
				sawStart = true
				if e.Trigger != agent.CompactionProactive || e.MessagesBefore != 7 {
					t.Errorf("unexpected CompactionStart: %+v", e)
				}
			case agent.CompactionEnd:
				sawEnd = true
				wantCompactUsage := llm.Usage{PromptTokens: 34, CompletionTokens: 11, TotalTokens: 45}
				if !e.Compacted || e.MessagesAfter != 2 || e.Usage != wantCompactUsage || e.Err != nil {
					t.Errorf("unexpected CompactionEnd: %+v", e)
				}
			}
		}
		if !sawStart || !sawEnd {
			t.Errorf("missing compaction events: start=%v end=%v", sawStart, sawEnd)
		}

		// Raw store retains full uncompacted history + new turn.
		stored, err := store.Load(context.Background(), session.Session{ID: sessID, ResourceID: resID})
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if len(stored) != 8 {
			t.Fatalf("raw store len = %d, want 8", len(stored))
		}

		// Tighter MaxTotalTokens halts when rolled-up compaction usage pushes run over budget.
		sumModel.mu.Lock()
		sumModel.calls = nil
		sumModel.mu.Unlock()
		tightMain := &scriptTestModel{
			limits: llm.Limits{ContextWindow: 10_000},
			steps: []testStep{{response: &llm.Response{
				Message:      llm.AssistantMessage("should not run"),
				FinishReason: llm.FinishReasonStop,
			}}},
		}
		tightAgent, err := agent.New(agent.Config{
			Name:      "budget-guard",
			Model:     tightMain,
			Store:     store,
			Compactor: chain,
		})
		if err != nil {
			t.Fatalf("agent.New tight: %v", err)
		}
		_, budgetErr := tightAgent.Generate(
			context.Background(),
			"over budget",
			agent.WithSession(sessID, resID),
			agent.WithBudget(agent.Budget{MaxTotalTokens: 40}), // compaction alone uses 45 > 40
		)
		if !errors.Is(budgetErr, agent.ErrBudgetExceeded) {
			t.Fatalf("expected ErrBudgetExceeded, got %v", budgetErr)
		}
		if len(tightMain.Calls()) != 0 {
			t.Fatalf("main model called %d times after compaction exceeded budget", len(tightMain.Calls()))
		}
	})

	t.Run("Agent reactive ContextOverflow triggers Summarizer and recovers", func(t *testing.T) {
		t.Parallel()

		store := session.NewMemory()
		sess := session.Session{ID: "s-react", ResourceID: "t1"}
		if err := store.Append(
			context.Background(),
			sess,
			llm.UserMessage("old work"),
			llm.AssistantMessage("old result"),
		); err != nil {
			t.Fatalf("seed store: %v", err)
		}

		sumModel := &summarizerModelStub{limits: llm.Limits{ContextWindow: 8000}}
		summarizer, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:         sumModel,
			TriggerTokens: 999_999, // never triggers proactively
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}

		mainModel := &scriptTestModel{
			limits: llm.Limits{ContextWindow: 8000},
			steps: []testStep{
				{err: &llm.Error{Kind: llm.KindContextOverflow, Err: errors.New("context too long")}},
				{response: &llm.Response{
					Message:      llm.AssistantMessage("recovered after summary"),
					FinishReason: llm.FinishReasonStop,
					Usage:        llm.Usage{PromptTokens: 15, CompletionTokens: 5, TotalTokens: 20},
				}},
			},
		}

		a, err := agent.New(agent.Config{
			Name:      "reactive-sum",
			Model:     mainModel,
			Store:     store,
			Compactor: summarizer,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		resp, err := a.Generate(context.Background(), "new ask", agent.WithSession(sess.ID, sess.ResourceID))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "recovered after summary" {
			t.Fatalf("Text = %q, want recovered after summary", resp.Text)
		}
		if sumModel.CallCount() != 1 {
			t.Fatalf("summarizer calls = %d, want 1", sumModel.CallCount())
		}
		mainCalls := mainModel.Calls()
		if len(mainCalls) != 2 {
			t.Fatalf("main model calls = %d, want 2", len(mainCalls))
		}
		retryMsgs := mainCalls[1].Messages
		if len(retryMsgs) != 2 ||
			!strings.Contains(retryMsgs[0].Text(), "Concise summary of earlier turns.") ||
			retryMsgs[1].Text() != "new ask" {
			t.Fatalf("retry request did not use compacted summary + newest turn: %+v", retryMsgs)
		}
		// Usage = summarizer (35) + main model retry (20) = 55.
		if resp.Usage.TotalTokens != 55 {
			t.Errorf("Usage.TotalTokens = %d, want 55", resp.Usage.TotalTokens)
		}
	})

	t.Run("clamps MaxOutputTokens to model Limits.MaxOutput", func(t *testing.T) {
		t.Parallel()

		sumModel := &summarizerModelStub{limits: llm.Limits{ContextWindow: 2000, MaxOutput: 250}}
		s, err := compaction.NewSummarizer(compaction.SummarizerConfig{
			Model:           sumModel,
			TriggerTokens:   1,
			MaxOutputTokens: 1000, // exceeds Limits.MaxOutput (250)
		})
		if err != nil {
			t.Fatalf("NewSummarizer: %v", err)
		}
		res, err := s.Compact(context.Background(), agent.CompactionRequest{
			Trigger: agent.CompactionProactive,
			Messages: []llm.Message{
				llm.UserMessage("old"),
				llm.AssistantMessage("old ans"),
				llm.UserMessage("new"),
				llm.AssistantMessage("new ans"),
			},
		})
		if err != nil || !res.Compacted {
			t.Fatalf("Compact = (%+v, %v), want Compacted=true", res, err)
		}
		calls := sumModel.Calls()
		if len(calls) != 1 || calls[0].MaxTokens == nil || *calls[0].MaxTokens != 250 {
			t.Fatalf("MaxTokens = %v, want clamped 250", calls[0].MaxTokens)
		}
	})
}
