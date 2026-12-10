package compaction_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/llm"
)

func TestEstimateTokens_PartsAndSafety(t *testing.T) {
	t.Parallel()

	if got := compaction.EstimateTokens(nil); got != 0 {
		t.Fatalf("EstimateTokens(nil) = %d, want 0", got)
	}
	if got := compaction.EstimateTokens([]llm.Message{}); got != 0 {
		t.Fatalf("EstimateTokens([]) = %d, want 0", got)
	}

	// Nil parts, typed-nil pointers, and nested ToolResultPart cycles must not panic.
	var nilText *llm.TextPart
	var nilReason *llm.ReasoningPart
	var nilFile *llm.FilePart
	var nilCall *llm.ToolCallPart
	var nilResult *llm.ToolResultPart
	var nilRefusal *llm.RefusalPart

	cyclic := llm.NewToolResultPart(llm.ToolResult{CallID: "c1"})
	cyclic.Content = []llm.Part{cyclic}

	unsafeMsgs := []llm.Message{
		{},
		{
			Role: llm.RoleAssistant,
			Content: []llm.Part{
				nil,
				nilText,
				nilReason,
				nilFile,
				nilCall,
				nilResult,
				nilRefusal,
				&llm.ReasoningPart{Redacted: true},
				cyclic,
			},
		},
	}
	if got := compaction.EstimateTokens(unsafeMsgs); got <= 0 {
		t.Fatalf("EstimateTokens(unsafeMsgs) = %d, want > 0", got)
	}

	// Verify all canonical part kinds contribute monotonically.
	small := llm.UserMessage("hi")
	large := llm.UserMessage(strings.Repeat("word ", 200))
	if compaction.EstimateMessageTokens(large) <= compaction.EstimateMessageTokens(small) {
		t.Fatalf("expected larger text to yield more tokens: small=%d large=%d",
			compaction.EstimateMessageTokens(small), compaction.EstimateMessageTokens(large))
	}

	reasoning := llm.NewReasoningPart("")
	reasoning.Redacted = true
	if err := reasoning.Set("anthropic", map[string]string{"data": strings.Repeat("x", 400)}); err != nil {
		t.Fatalf("reasoning.Set: %v", err)
	}
	reasoningMsg := llm.AssistantMessageWithParts(
		reasoning,
		llm.NewRefusalPart(strings.Repeat("no ", 20)),
		llm.NewToolCallPart(llm.ToolCall{
			CallID: "call-1",
			Name:   "read_file",
			Input:  json.RawMessage(`{"path":"` + strings.Repeat("a", 200) + `"}`),
		}),
	)
	if got := compaction.EstimateMessageTokens(reasoningMsg); got < 150 {
		t.Fatalf("EstimateMessageTokens(reasoning+refusal+call) = %d, want >= 150", got)
	}

	fileMsg := llm.UserMessageWithParts(
		llm.FileFromBytes([]byte(strings.Repeat("b", 1000)), "application/octet-stream"),
		llm.FileFromURL("https://example.com/doc.pdf", "application/pdf"),
		llm.FileFromID("file_123", "image/png"),
	)
	if got := compaction.EstimateMessageTokens(fileMsg); got < 250 {
		t.Fatalf("EstimateMessageTokens(files) = %d, want >= 250", got)
	}

	bigResult := llm.ToolResultsMessage(llm.ToolResult{
		CallID:     "c1",
		Name:       "read_file",
		Content:    []llm.Part{llm.NewTextPart(strings.Repeat("line\n", 400))},
		Structured: json.RawMessage(`{"blob":"` + strings.Repeat("z", 400) + `"}`),
	})
	smallResult := llm.ToolResultsMessage(llm.ToolResult{
		CallID:  "c1",
		Name:    "read_file",
		Content: []llm.Part{llm.NewTextPart("[pruned]")},
	})
	if compaction.EstimateMessageTokens(smallResult) >= compaction.EstimateMessageTokens(bigResult) {
		t.Fatalf("expected pruned result estimate (%d) < unpruned (%d)",
			compaction.EstimateMessageTokens(smallResult), compaction.EstimateMessageTokens(bigResult))
	}
}

func TestTokenEstimatorFunc(t *testing.T) {
	t.Parallel()

	called := false
	est := compaction.TokenEstimatorFunc(func(msgs []llm.Message) int {
		called = true
		return len(msgs) * 42
	})
	got := est.Estimate([]llm.Message{llm.UserMessage("a"), llm.AssistantMessage("b")})
	if !called || got != 84 {
		t.Fatalf("Estimate = (%v, %d), want (true, 84)", called, got)
	}
}
