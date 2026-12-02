package catalog

import (
	"context"
	"fmt"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

type stubReasoningModel struct {
	seenLevels  []llm.ReasoningLevel
	seenNil     int
	rejectLevel map[llm.ReasoningLevel]bool
}

func (s *stubReasoningModel) ModelID() string { return "stub" }
func (s *stubReasoningModel) Info() llm.Info  { return llm.Info{Provider: "stub", Model: "stub"} }

func (s *stubReasoningModel) Generate(_ context.Context, req *llm.Request) (*llm.Response, error) {
	if req == nil || req.Reasoning == nil {
		s.seenNil++
		return &llm.Response{Message: llm.AssistantMessage("ok")}, nil
	}
	s.seenLevels = append(s.seenLevels, req.Reasoning.Level)
	if s.rejectLevel[req.Reasoning.Level] {
		return nil, fmt.Errorf("%w: reasoning level %q", llm.ErrUnsupported, req.Reasoning.Level)
	}
	return &llm.Response{Message: llm.AssistantMessage("ok")}, nil
}

func TestWrapReasoningCompatFallbackAndNativePassThrough(t *testing.T) {
	// Adapter rejecting xhigh falls back to high; adapter rejecting none falls back to nil.
	legacy := &stubReasoningModel{
		rejectLevel: map[llm.ReasoningLevel]bool{
			llm.ReasoningLevel("xhigh"): true,
			llm.ReasoningLevelNone:      true,
		},
	}
	wrapped := wrapReasoningCompat(legacy)
	if _, err := wrapped.Generate(context.Background(), &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("hi")},
		Reasoning: &llm.ReasoningConfig{Level: llm.ReasoningLevel("xhigh")},
	}); err != nil {
		t.Fatalf("xhigh fallback error = %v", err)
	}
	if len(legacy.seenLevels) != 2 || legacy.seenLevels[0] != "xhigh" || legacy.seenLevels[1] != llm.ReasoningLevelHigh {
		t.Fatalf("seenLevels = %v, want [xhigh high]", legacy.seenLevels)
	}

	if _, err := wrapped.Generate(context.Background(), &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("hi")},
		Reasoning: &llm.ReasoningConfig{Level: llm.ReasoningLevelNone},
	}); err != nil {
		t.Fatalf("none fallback error = %v", err)
	}
	if legacy.seenNil != 1 {
		t.Fatalf("seenNil = %d, want 1", legacy.seenNil)
	}

	// Adapter supporting xhigh natively receives xhigh directly with zero fallback.
	native := &stubReasoningModel{}
	if _, err := wrapReasoningCompat(native).Generate(context.Background(), &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("hi")},
		Reasoning: &llm.ReasoningConfig{Level: llm.ReasoningLevel("xhigh")},
	}); err != nil {
		t.Fatalf("native xhigh error = %v", err)
	}
	if len(native.seenLevels) != 1 || native.seenLevels[0] != "xhigh" {
		t.Fatalf("native seenLevels = %v, want [xhigh]", native.seenLevels)
	}
}
