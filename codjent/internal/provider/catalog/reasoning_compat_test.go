package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

type stubReasoningModel struct {
	seenRequests []*llm.Request
	seenLevels   []llm.ReasoningLevel
	seenNil      int
	rejectLevel  map[llm.ReasoningLevel]bool
	rejectEmpty  bool
	rejectThink  bool
}

func (s *stubReasoningModel) ModelID() string { return "stub" }
func (s *stubReasoningModel) Info() llm.Info  { return llm.Info{Provider: "stub", Model: "stub"} }

func (s *stubReasoningModel) Generate(_ context.Context, req *llm.Request) (*llm.Response, error) {
	if req != nil {
		s.seenRequests = append(s.seenRequests, req.Clone())
	}
	if req == nil || req.Reasoning == nil {
		s.seenNil++
		return &llm.Response{Message: llm.AssistantMessage("ok")}, nil
	}
	s.seenLevels = append(s.seenLevels, req.Reasoning.Level)
	if s.rejectThink && req.Reasoning.IncludeThoughts != nil && *req.Reasoning.IncludeThoughts {
		return nil, fmt.Errorf("%w: include thoughts unsupported", llm.ErrUnsupported)
	}
	if s.rejectEmpty && req.Reasoning.Level == "" {
		return nil, fmt.Errorf("%w: empty reasoning level", llm.ErrUnsupported)
	}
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

func TestWrapReasoningCompatIncludeThoughtsFallbacks(t *testing.T) {
	include := true

	// Default-effort IncludeThoughts falls back to nil when adapter rejects it.
	noDefaultThoughts := &stubReasoningModel{rejectEmpty: true}
	if _, err := wrapReasoningCompat(noDefaultThoughts).Generate(context.Background(), &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("hi")},
		Reasoning: &llm.ReasoningConfig{IncludeThoughts: &include},
	}); err != nil {
		t.Fatalf("default IncludeThoughts fallback error = %v", err)
	}
	if noDefaultThoughts.seenNil != 1 {
		t.Fatalf("seenNil = %d, want 1", noDefaultThoughts.seenNil)
	}

	// Adapter rejecting IncludeThoughts (e.g., openai-completion) degrades xhigh+IncludeThoughts
	// to high without IncludeThoughts while preserving the reasoning effort.
	noThink := &stubReasoningModel{
		rejectThink: true,
		rejectLevel: map[llm.ReasoningLevel]bool{
			llm.ReasoningLevel("xhigh"): true,
		},
	}
	if _, err := wrapReasoningCompat(noThink).Generate(context.Background(), &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("hi")},
		Reasoning: &llm.ReasoningConfig{Level: llm.ReasoningLevel("xhigh"), IncludeThoughts: &include},
	}); err != nil {
		t.Fatalf("xhigh+IncludeThoughts fallback error = %v", err)
	}
	last := noThink.seenRequests[len(noThink.seenRequests)-1]
	if last.Reasoning == nil || last.Reasoning.Level != llm.ReasoningLevelHigh || last.Reasoning.IncludeThoughts != nil {
		t.Fatalf("final fallback Reasoning = %+v, want high without IncludeThoughts", last.Reasoning)
	}

	// Explicit high on a model rejecting high must still fail with ErrUnsupported.
	rejectHigh := &stubReasoningModel{
		rejectLevel: map[llm.ReasoningLevel]bool{llm.ReasoningLevelHigh: true},
	}
	if _, err := wrapReasoningCompat(rejectHigh).Generate(context.Background(), &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("hi")},
		Reasoning: &llm.ReasoningConfig{Level: llm.ReasoningLevelHigh, IncludeThoughts: &include},
	}); !errors.Is(err, llm.ErrUnsupported) {
		t.Fatalf("rejectHigh error = %v, want ErrUnsupported", err)
	}
}

type stubFeatureModel struct {
	info llm.Info
}

func (m *stubFeatureModel) ModelID() string { return m.info.Model }
func (m *stubFeatureModel) Info() llm.Info  { return m.info }
func (m *stubFeatureModel) Generate(context.Context, *llm.Request) (*llm.Response, error) {
	return &llm.Response{Message: llm.AssistantMessage("ok")}, nil
}

type stubFeatureStreamer struct {
	stubFeatureModel
}

func (m *stubFeatureStreamer) Stream(ctx context.Context, _ *llm.Request) (llm.Stream, error) {
	return llm.NewSliceStream(ctx, nil), nil
}

func TestWrapModelPreservesPromptCacheFeatures(t *testing.T) {
	cases := []struct {
		name     string
		features llm.Features
	}{
		{
			name: "anthropic explicit with ttl",
			features: llm.Features{
				Streaming:      true,
				PromptCaching:  llm.CacheModeExplicit,
				PromptCacheTTL: true,
				PromptCacheKey: false,
			},
		},
		{
			name: "openai automatic with key",
			features: llm.Features{
				Streaming:      true,
				PromptCaching:  llm.CacheModeAutomatic,
				PromptCacheTTL: false,
				PromptCacheKey: true,
			},
		},
		{
			name: "google automatic without ttl or key",
			features: llm.Features{
				Streaming:      true,
				PromptCaching:  llm.CacheModeAutomatic,
				PromptCacheTTL: false,
				PromptCacheKey: false,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := llm.Info{
				Provider: "test",
				Model:    "test-model",
				Features: tc.features,
			}
			wrappedModel := wrapModel(&stubFeatureModel{info: info}, 128000)
			if got := wrappedModel.Info().Features; got != tc.features {
				t.Fatalf("model Info().Features = %+v, want %+v", got, tc.features)
			}
			wrappedStreamer := wrapModel(&stubFeatureStreamer{stubFeatureModel{info: info}}, 128000)
			if _, ok := wrappedStreamer.(llm.Streamer); !ok {
				t.Fatalf("wrapModel dropped llm.Streamer")
			}
			if got := wrappedStreamer.Info().Features; got != tc.features {
				t.Fatalf("streamer Info().Features = %+v, want %+v", got, tc.features)
			}
		})
	}
}
