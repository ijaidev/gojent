package compaction_test

import (
	"encoding/json"
	"testing"

	"github.com/ijaidev/gojent/compaction"
	"github.com/ijaidev/gojent/core/llm"
)

func TestSplitSystemPrefix(t *testing.T) {
	t.Parallel()

	t.Run("separates leading system and developer messages", func(t *testing.T) {
		t.Parallel()
		msgs := []llm.Message{
			llm.SystemMessage("sys"),
			llm.DeveloperMessage("dev"),
			llm.UserMessage("u1"),
			llm.DeveloperMessage("mid-dev"),
			llm.AssistantMessage("a1"),
		}

		prefix, rest := compaction.SplitSystemPrefix(msgs)
		if len(prefix) != 2 {
			t.Fatalf("len(prefix) = %d, want 2", len(prefix))
		}
		if prefix[0].Role != llm.RoleSystem || prefix[1].Role != llm.RoleDeveloper {
			t.Fatalf("unexpected prefix roles: %+v", prefix)
		}
		if len(rest) != 3 || rest[0].Text() != "u1" {
			t.Fatalf("unexpected rest: %+v", rest)
		}

		// Returned slices must be deep-copied.
		prefix[0].Content[0].(*llm.TextPart).Text = "mutated"
		rest[0].Content[0].(*llm.TextPart).Text = "mutated"
		if msgs[0].Text() != "sys" || msgs[2].Text() != "u1" {
			t.Fatal("SplitSystemPrefix mutated caller input")
		}
	})

	t.Run("handles empty and instruction-only transcripts", func(t *testing.T) {
		t.Parallel()
		p, r := compaction.SplitSystemPrefix(nil)
		if p != nil || r != nil {
			t.Fatalf("SplitSystemPrefix(nil) = (%v, %v), want (nil, nil)", p, r)
		}

		onlySys := []llm.Message{llm.SystemMessage("only")}
		p, r = compaction.SplitSystemPrefix(onlySys)
		if len(p) != 1 || r != nil {
			t.Fatalf("SplitSystemPrefix(onlySys) = (%v, %v)", p, r)
		}
	})
}

func TestSplitTurns_S6_AtomicBoundariesAndReplayMetadata(t *testing.T) {
	t.Parallel()

	type googleMeta struct {
		Signature string `json:"signature"`
	}
	type msgMeta struct {
		ItemID string `json:"item_id"`
	}

	reasonPart := llm.NewReasoningPart("thinking")
	reasonPart.Summary = []string{"plan"}
	if err := reasonPart.Set("google", googleMeta{Signature: "sig-turn-0"}); err != nil {
		t.Fatalf("reasonPart.Set: %v", err)
	}
	call1 := llm.NewToolCallPart(llm.ToolCall{
		CallID: "c1", Name: "read_file", Kind: llm.ToolKindFunction, Input: json.RawMessage(`{"path":"a"}`),
	})
	if err := call1.Set("google", googleMeta{Signature: "sig-call-1"}); err != nil {
		t.Fatalf("call1.Set: %v", err)
	}
	call2 := llm.NewToolCallPart(llm.ToolCall{
		CallID: "c2", Name: "read_file", Kind: llm.ToolKindMCP, Input: json.RawMessage(`{"path":"b"}`),
	})
	res1 := llm.NewToolResultPart(llm.ToolResult{
		CallID: "c1", Name: "read_file", Kind: llm.ToolKindFunction, Content: []llm.Part{llm.NewTextPart("alpha")},
	})
	if err := res1.Set("anthropic", map[string]bool{"cached": true}); err != nil {
		t.Fatalf("res1.Set: %v", err)
	}
	res2 := llm.NewToolResultPart(llm.ToolResult{
		CallID: "c2", Name: "read_file", Kind: llm.ToolKindMCP, Content: []llm.Part{llm.NewTextPart("beta")},
	})

	assistantWithCalls := llm.AssistantMessageWithParts(reasonPart, call1, call2)
	assistantWithCalls.ItemID = "item-a0"
	assistantWithCalls.Phase = "commentary"
	assistantWithCalls.Provider = make(llm.ProviderData)
	if err := assistantWithCalls.Provider.Set("openai", msgMeta{ItemID: "resp-0"}); err != nil {
		t.Fatalf("assistant.Provider.Set: %v", err)
	}

	serverCall := llm.NewToolCallPart(llm.ToolCall{
		CallID: "srv-1", Name: "web_search", Kind: llm.ToolKindServer, Input: json.RawMessage(`{"q":"go"}`),
	})
	followupReason := llm.NewReasoningPart("")
	followupReason.Redacted = true
	if err := followupReason.Set("anthropic", map[string]string{"opaque": "enc-1"}); err != nil {
		t.Fatalf("followupReason.Set: %v", err)
	}

	transcript := []llm.Message{
		llm.SystemMessage("sys prompt"),      // 0
		llm.DeveloperMessage("dev prompt"),   // 1
		llm.UserMessage("turn 0 prompt"),     // 2
		assistantWithCalls,                   // 3
		llm.UserMessageWithParts(res1, res2), // 4
		llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c3", Name: "t"})),                   // 5
		llm.ToolResultsMessage(llm.ToolResult{CallID: "c3", Name: "t", Content: []llm.Part{llm.NewTextPart("ok")}}), // 6
		llm.AssistantMessage("turn 0 final"),                                           // 7
		llm.UserMessage("turn 1 prompt"),                                               // 8
		llm.AssistantMessageWithParts(serverCall),                                      // 9
		llm.AssistantMessageWithParts(followupReason, llm.NewTextPart("turn 1 final")), // 10
		llm.UserMessage("turn 2 prompt"),                                               // 11
		llm.AssistantMessage("turn 2 final"),                                           // 12
	}

	if err := llm.ValidateTranscript(transcript); err != nil {
		t.Fatalf("input transcript invalid: %v", err)
	}

	prefix, _ := compaction.SplitSystemPrefix(transcript)
	turns := compaction.SplitTurns(transcript)
	if len(turns) != 3 {
		t.Fatalf("len(turns) = %d, want 3", len(turns))
	}

	wantSpans := [][2]int{{2, 8}, {8, 11}, {11, 13}}
	for i, want := range wantSpans {
		if turns[i].Start != want[0] || turns[i].End != want[1] {
			t.Errorf("turn[%d] span = [%d:%d), want [%d:%d)", i, turns[i].Start, turns[i].End, want[0], want[1])
		}
		if len(turns[i].Messages) != want[1]-want[0] {
			t.Errorf("turn[%d] len = %d, want %d", i, len(turns[i].Messages), want[1]-want[0])
		}
	}

	// Every prefix and suffix reconstructed from whole turns must validate.
	for split := 0; split <= len(turns); split++ {
		prefMsgs := append(llm.CloneMessages(prefix), compaction.JoinTurns(turns[:split])...)
		if err := llm.ValidateTranscript(prefMsgs); err != nil {
			t.Errorf("prefix[:%d] failed ValidateTranscript: %v", split, err)
		}
		sufMsgs := append(llm.CloneMessages(prefix), compaction.JoinTurns(turns[split:])...)
		if err := llm.ValidateTranscript(sufMsgs); err != nil {
			t.Errorf("suffix[%d:] failed ValidateTranscript: %v", split, err)
		}
		bareSuf := compaction.JoinTurns(turns[split:])
		if err := llm.ValidateTranscript(bareSuf); err != nil {
			t.Errorf("bare suffix[%d:] failed ValidateTranscript: %v", split, err)
		}
	}

	// Retained reasoning & provider replay metadata must survive intact.
	keptTurn0 := turns[0].Messages
	var gotReasonMeta googleMeta
	if err := keptTurn0[1].Content[0].(*llm.ReasoningPart).Get("google", &gotReasonMeta); err != nil {
		t.Fatalf("reasoning Get: %v", err)
	}
	if gotReasonMeta.Signature != "sig-turn-0" {
		t.Errorf("reasoning signature = %q, want sig-turn-0", gotReasonMeta.Signature)
	}
	var gotMsgMeta msgMeta
	if err := keptTurn0[1].Provider.Get("openai", &gotMsgMeta); err != nil {
		t.Fatalf("message Provider.Get: %v", err)
	}
	if gotMsgMeta.ItemID != "resp-0" || keptTurn0[1].Phase != "commentary" {
		t.Errorf("message metadata lost: %+v / %q", gotMsgMeta, keptTurn0[1].Phase)
	}

	// Mutating returned Turn must not mutate original transcript.
	keptTurn0[0].Content[0].(*llm.TextPart).Text = "clobbered"
	if transcript[2].Text() != "turn 0 prompt" {
		t.Fatal("mutating Turn.Messages mutated caller transcript")
	}

	// Check redacted reasoning in turn 1.
	var enc map[string]string
	if err := turns[1].Messages[2].Content[0].(*llm.ReasoningPart).Get("anthropic", &enc); err != nil {
		t.Fatalf("redacted reasoning Get: %v", err)
	}
	if enc["opaque"] != "enc-1" {
		t.Errorf("redacted metadata = %v, want opaque=enc-1", enc)
	}
}

func TestSplitTurns_EdgeCases(t *testing.T) {
	t.Parallel()

	if turns := compaction.SplitTurns(nil); turns != nil {
		t.Fatalf("SplitTurns(nil) = %v, want nil", turns)
	}
	if turns := compaction.SplitTurns([]llm.Message{llm.SystemMessage("s")}); turns != nil {
		t.Fatalf("SplitTurns(system-only) = %v, want nil", turns)
	}
	if flat := compaction.JoinTurns(nil); flat != nil {
		t.Fatalf("JoinTurns(nil) = %v, want nil", flat)
	}

	// Leading assistant segment (e.g. summary message) followed by user turns.
	msgs := []llm.Message{
		llm.AssistantMessage("prior summary"),
		llm.UserMessage("q1"),
		llm.AssistantMessage("a1"),
		llm.UserMessage("q2"),
		llm.AssistantMessage("a2"),
	}
	turns := compaction.SplitTurns(msgs)
	if len(turns) != 3 {
		t.Fatalf("len(turns) = %d, want 3", len(turns))
	}
	if turns[0].Start != 0 || turns[0].End != 1 {
		t.Errorf("turns[0] span = [%d:%d), want [0:1)", turns[0].Start, turns[0].End)
	}
	for i := range turns {
		if err := llm.ValidateTranscript(compaction.JoinTurns(turns[i:])); err != nil {
			t.Errorf("suffix[%d:] invalid: %v", i, err)
		}
	}
}
