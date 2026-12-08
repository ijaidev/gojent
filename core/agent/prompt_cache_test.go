package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
)

type cacheFeatureModel struct {
	*scriptModel
	features llm.Features
}

func (m *cacheFeatureModel) Info() llm.Info {
	info := m.scriptModel.Info()
	info.Features = m.features
	return info
}

type cacheFeatureStreamModel struct {
	*scriptedStreamModel
	features llm.Features
	requests []llm.Request
}

func (m *cacheFeatureStreamModel) Info() llm.Info {
	info := m.scriptedStreamModel.Info()
	info.Features = m.features
	return info
}

func (m *cacheFeatureStreamModel) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	m.requests = append(m.requests, *req.Clone())
	return m.scriptedStreamModel.Stream(ctx, req)
}

func fullPromptCacheFeatures() llm.Features {
	return llm.Features{
		Streaming:        true,
		Tools:            true,
		StrictJSONSchema: true,
		Reasoning:        true,
		PromptCaching:    llm.CacheModeAutomatic,
		PromptCacheTTL:   true,
		PromptCacheKey:   true,
	}
}

func TestPromptCache_S1_UnsetLeavesRequestNil(t *testing.T) {
	t.Run("Generate", func(t *testing.T) {
		model := &scriptModel{steps: []step{finalText("ok")}}
		a := mustAgent(t, agent.Config{Name: "unset", Model: model})

		if _, err := a.Generate(context.Background(), "hi"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if got := model.Calls()[0].PromptCache; got != nil {
			t.Fatalf("PromptCache = %+v, want nil", got)
		}
	})

	t.Run("Stream", func(t *testing.T) {
		model := &cacheFeatureStreamModel{
			scriptedStreamModel: &scriptedStreamModel{
				steps: []scriptedStreamStep{{
					events: []llm.StreamEvent{
						llm.MessageStart{ID: "m1", Model: "stream-retry"},
						llm.PartStart{Index: 0, Part: llm.NewTextPart("ok")},
						llm.PartEnd{Index: 0},
						llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
					},
				}},
			},
			features: fullPromptCacheFeatures(),
		}
		a := mustAgent(t, agent.Config{Name: "unset-stream", Model: model})

		run, err := a.Stream(context.Background(), "hi")
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if _, err := run.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if got := model.requests[0].PromptCache; got != nil {
			t.Fatalf("PromptCache = %+v, want nil", got)
		}
	})
}

func TestPromptCache_S2_DefaultsOverridesAndDelegationIsolation(t *testing.T) {
	t.Run("agent default and per-run overrides including explicit disable", func(t *testing.T) {
		model := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{finalText("1"), finalText("2"), finalText("3"), finalText("4")}},
			features:    fullPromptCacheFeatures(),
		}
		a := mustAgent(t, agent.Config{
			Name:        "cached",
			Model:       model,
			PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "agent-default"},
		})

		// 1. Inherits agent default.
		if _, err := a.Generate(context.Background(), "one"); err != nil {
			t.Fatalf("Generate 1: %v", err)
		}
		// 2. Overrides with WithPromptCache.
		if _, err := a.Generate(context.Background(), "two", agent.WithPromptCache(llm.PromptCacheConfig{
			Enabled: true,
			TTL:     llm.CacheTTL1h,
			Key:     "run-override",
		})); err != nil {
			t.Fatalf("Generate 2: %v", err)
		}
		// 3. Explicit Enabled: false overrides agent default to off.
		if _, err := a.Generate(context.Background(), "three", agent.WithPromptCache(llm.PromptCacheConfig{
			Enabled: false,
		})); err != nil {
			t.Fatalf("Generate 3: %v", err)
		}
		// 4. Subsequent run does not leak previous overrides.
		if _, err := a.Generate(context.Background(), "four"); err != nil {
			t.Fatalf("Generate 4: %v", err)
		}

		calls := model.Calls()
		if len(calls) != 4 {
			t.Fatalf("calls = %d, want 4", len(calls))
		}
		if got := calls[0].PromptCache; got == nil || !got.Enabled || got.TTL != llm.CacheTTL5m || got.Key != "agent-default" {
			t.Errorf("call 0 PromptCache = %+v, want enabled 5m agent-default", got)
		}
		if got := calls[1].PromptCache; got == nil || !got.Enabled || got.TTL != llm.CacheTTL1h || got.Key != "run-override" {
			t.Errorf("call 1 PromptCache = %+v, want enabled 1h run-override", got)
		}
		if got := calls[2].PromptCache; got == nil || got.Enabled || got.TTL != "" || got.Key != "" {
			t.Errorf("call 2 PromptCache = %+v, want explicitly disabled zero config", got)
		}
		if got := calls[3].PromptCache; got == nil || !got.Enabled || got.TTL != llm.CacheTTL5m || got.Key != "agent-default" {
			t.Errorf("call 3 PromptCache = %+v, want restored agent default", got)
		}
	})

	t.Run("explicitly disabled run override succeeds when model has CacheModeNone", func(t *testing.T) {
		model := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{finalText("ok")}},
			features:    llm.Features{PromptCaching: llm.CacheModeNone},
		}
		a := mustAgent(t, agent.Config{
			Name:        "cached",
			Model:       model,
			PromptCache: &llm.PromptCacheConfig{Enabled: true},
		})

		if _, err := a.Generate(context.Background(), "hi", agent.WithPromptCache(llm.PromptCacheConfig{Enabled: false})); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if got := model.Calls()[0].PromptCache; got == nil || got.Enabled {
			t.Fatalf("PromptCache = %+v, want explicitly disabled", got)
		}
	})

	t.Run("subagent delegation via AsTool and AsTypedTool does not inherit parent PromptCache", func(t *testing.T) {
		type childIn struct {
			Topic string `json:"topic"`
		}
		type childOut struct {
			Answer string `json:"answer"`
		}

		untypedChildModel := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{finalText("untyped-ok")}},
			features:    llm.Features{PromptCaching: llm.CacheModeNone},
		}
		untypedChild := mustAgent(t, agent.Config{Name: "untyped_child", Model: untypedChildModel})

		typedChildModel := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{finalText(`{"answer":"typed-ok"}`)}},
			features:    llm.Features{StrictJSONSchema: true, PromptCaching: llm.CacheModeNone},
		}
		typedChild := mustAgent(t, agent.Config{Name: "typed_child", Model: typedChildModel})
		typedTool, err := agent.AsTypedTool[childIn, childOut](typedChild, agent.TypedSubagentConfig[childIn, childOut]{})
		if err != nil {
			t.Fatalf("AsTypedTool: %v", err)
		}

		parentModel := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{
				toolCallStep(
					llm.ToolCall{CallID: "c1", Name: "untyped_child", Input: json.RawMessage(`{"prompt":"go"}`)},
					llm.ToolCall{CallID: "c2", Name: "typed_child", Input: json.RawMessage(`{"topic":"go"}`)},
				),
				finalText("parent-done"),
			}},
			features: fullPromptCacheFeatures(),
		}
		parent := mustAgent(t, agent.Config{
			Name:        "parent",
			Model:       parentModel,
			Tools:       []tool.Tool{untypedChild.AsTool(), typedTool},
			PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "parent-agent"},
		})

		resp, err := parent.Generate(context.Background(), "go", agent.WithPromptCache(llm.PromptCacheConfig{
			Enabled: true,
			TTL:     llm.CacheTTL1h,
			Key:     "parent-run",
		}))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if resp.Text != "parent-done" {
			t.Fatalf("Text = %q, want parent-done", resp.Text)
		}
		if got := parentModel.Calls()[0].PromptCache; got == nil || !got.Enabled || got.Key != "parent-run" {
			t.Errorf("parent PromptCache = %+v, want parent-run", got)
		}
		if got := untypedChildModel.Calls()[0].PromptCache; got != nil {
			t.Errorf("untyped child inherited PromptCache = %+v, want nil", got)
		}
		if got := typedChildModel.Calls()[0].PromptCache; got != nil {
			t.Errorf("typed child inherited PromptCache = %+v, want nil", got)
		}
	})

	t.Run("subagent keeps its own PromptCache when explicitly configured", func(t *testing.T) {
		childModel := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{finalText("child-ok")}},
			features:    fullPromptCacheFeatures(),
		}
		child := mustAgent(t, agent.Config{
			Name:        "child",
			Model:       childModel,
			PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m, Key: "child-own"},
		})

		parentModel := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{
				toolCallStep(llm.ToolCall{CallID: "c1", Name: "child", Input: json.RawMessage(`{"prompt":"go"}`)}),
				finalText("parent-ok"),
			}},
			features: fullPromptCacheFeatures(),
		}
		parent := mustAgent(t, agent.Config{
			Name:        "parent",
			Model:       parentModel,
			Tools:       []tool.Tool{child.AsTool()},
			PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL1h, Key: "parent-own"},
		})

		if _, err := parent.Generate(context.Background(), "go"); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		got := childModel.Calls()[0].PromptCache
		if got == nil || !got.Enabled || got.TTL != llm.CacheTTL5m || got.Key != "child-own" {
			t.Errorf("child PromptCache = %+v, want child-own", got)
		}
	})
}

func TestPromptCache_S3_FailClosedBeforeModelCall(t *testing.T) {
	tests := []struct {
		name        string
		features    llm.Features
		cache       llm.PromptCacheConfig
		wantContain string
	}{
		{
			name:        "empty prompt caching feature",
			features:    llm.Features{Streaming: true},
			cache:       llm.PromptCacheConfig{Enabled: true},
			wantContain: "prompt caching",
		},
		{
			name:        "CacheModeNone",
			features:    llm.Features{Streaming: true, PromptCaching: llm.CacheModeNone},
			cache:       llm.PromptCacheConfig{Enabled: true},
			wantContain: "prompt caching",
		},
		{
			name:        "missing PromptCacheTTL",
			features:    llm.Features{Streaming: true, PromptCaching: llm.CacheModeAutomatic},
			cache:       llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m},
			wantContain: "prompt cache ttl",
		},
		{
			name:        "missing PromptCacheKey",
			features:    llm.Features{Streaming: true, PromptCaching: llm.CacheModeExplicit},
			cache:       llm.PromptCacheConfig{Enabled: true, Key: "tenant-1"},
			wantContain: "prompt cache key",
		},
		{
			name:        "disabled with TTL",
			features:    fullPromptCacheFeatures(),
			cache:       llm.PromptCacheConfig{Enabled: false, TTL: llm.CacheTTL5m},
			wantContain: "requires enabled prompt caching",
		},
		{
			name:        "disabled with Key",
			features:    fullPromptCacheFeatures(),
			cache:       llm.PromptCacheConfig{Enabled: false, Key: "tenant-1"},
			wantContain: "requires enabled prompt caching",
		},
		{
			name:        "invalid TTL",
			features:    fullPromptCacheFeatures(),
			cache:       llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL("24h")},
			wantContain: "prompt cache ttl",
		},
	}

	for _, tc := range tests {
		t.Run("Generate/"+tc.name, func(t *testing.T) {
			model := &cacheFeatureModel{
				scriptModel: &scriptModel{steps: []step{finalText("unreachable")}},
				features:    tc.features,
			}
			a := mustAgent(t, agent.Config{Name: "fail-closed", Model: model})

			_, err := a.Generate(context.Background(), "hi", agent.WithPromptCache(tc.cache))
			if !errors.Is(err, llm.ErrUnsupported) {
				t.Fatalf("err = %v, want ErrUnsupported", err)
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.wantContain)
			}
			if model.CallCount() != 0 {
				t.Errorf("model.CallCount() = %d, want 0 (must fail closed before Generate)", model.CallCount())
			}
		})

		t.Run("Stream/"+tc.name, func(t *testing.T) {
			model := &cacheFeatureStreamModel{
				scriptedStreamModel: &scriptedStreamModel{
					steps: []scriptedStreamStep{{
						events: []llm.StreamEvent{
							llm.PartStart{Index: 0, Part: llm.NewTextPart("unreachable")},
							llm.PartEnd{Index: 0},
							llm.MessageEnd{Status: llm.MessageStatusCompleted, FinishReason: llm.FinishReasonStop},
						},
					}},
				},
				features: tc.features,
			}
			a := mustAgent(t, agent.Config{Name: "fail-closed-stream", Model: model})

			run, err := a.Stream(context.Background(), "hi", agent.WithPromptCache(tc.cache))
			if err != nil {
				if !errors.Is(err, llm.ErrUnsupported) {
					t.Fatalf("Stream err = %v, want ErrUnsupported", err)
				}
			} else {
				_, err = run.Wait(context.Background())
				if !errors.Is(err, llm.ErrUnsupported) {
					t.Fatalf("Wait err = %v, want ErrUnsupported", err)
				}
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.wantContain)
			}
			if model.CallCount() != 0 {
				t.Errorf("model.CallCount() = %d, want 0 (must fail closed before Stream)", model.CallCount())
			}
		})
	}
}

func TestPromptCache_S4_UsageAccountingAndSubagentRollup(t *testing.T) {
	t.Run("multi-step run accumulates CachedTokens and CacheWriteTokens without inflating totals", func(t *testing.T) {
		model := &cacheFeatureModel{
			scriptModel: &scriptModel{steps: []step{
				{response: &llm.Response{
					Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{"value":"hi"}`)})),
					FinishReason: llm.FinishReasonTool,
					Usage: llm.Usage{
						PromptTokens:     100,
						CompletionTokens: 20,
						TotalTokens:      120,
						CachedTokens:     40,
						CacheWriteTokens: 50,
					},
				}},
				{response: &llm.Response{
					Message:      llm.AssistantMessage("done"),
					FinishReason: llm.FinishReasonStop,
					Usage: llm.Usage{
						PromptTokens:     150,
						CompletionTokens: 30,
						TotalTokens:      180,
						CachedTokens:     90,
						CacheWriteTokens: 25,
					},
				}},
			}},
			features: fullPromptCacheFeatures(),
		}
		a := mustAgent(t, agent.Config{
			Name:  "multi-step",
			Model: model,
			Tools: []tool.Tool{newEchoTool(t, "echo", nil)},
		})

		resp, err := a.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		want := llm.Usage{
			PromptTokens:     250,
			CompletionTokens: 50,
			TotalTokens:      300,
			CachedTokens:     130,
			CacheWriteTokens: 75,
		}
		if resp.Usage != want {
			t.Fatalf("Usage = %+v, want %+v", resp.Usage, want)
		}
	})

	t.Run("multi-step stream accumulates CachedTokens and CacheWriteTokens", func(t *testing.T) {
		model := &cacheFeatureStreamModel{
			scriptedStreamModel: &scriptedStreamModel{steps: []scriptedStreamStep{
				{events: []llm.StreamEvent{
					llm.MessageStart{ID: "s1", Model: "stream-retry"},
					llm.PartStart{Index: 0, Part: llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "echo", Input: json.RawMessage(`{"value":"hi"}`)})},
					llm.PartEnd{Index: 0},
					llm.MessageEnd{
						Status:       llm.MessageStatusCompleted,
						FinishReason: llm.FinishReasonTool,
						Usage: llm.Usage{
							PromptTokens:     80,
							CompletionTokens: 10,
							TotalTokens:      90,
							CachedTokens:     20,
							CacheWriteTokens: 60,
						},
					},
				}},
				{events: []llm.StreamEvent{
					llm.MessageStart{ID: "s2", Model: "stream-retry"},
					llm.PartStart{Index: 0, Part: llm.NewTextPart("ok")},
					llm.PartEnd{Index: 0},
					llm.MessageEnd{
						Status:       llm.MessageStatusCompleted,
						FinishReason: llm.FinishReasonStop,
						Usage: llm.Usage{
							PromptTokens:     100,
							CompletionTokens: 15,
							TotalTokens:      115,
							CachedTokens:     80,
							CacheWriteTokens: 0,
						},
					},
				}},
			}},
			features: fullPromptCacheFeatures(),
		}
		a := mustAgent(t, agent.Config{
			Name:  "multi-step-stream",
			Model: model,
			Tools: []tool.Tool{newEchoTool(t, "echo", nil)},
		})

		run, err := a.Stream(context.Background(), "go")
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		resp, err := run.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		want := llm.Usage{
			PromptTokens:     180,
			CompletionTokens: 25,
			TotalTokens:      205,
			CachedTokens:     100,
			CacheWriteTokens: 60,
		}
		if resp.Usage != want {
			t.Fatalf("Usage = %+v, want %+v", resp.Usage, want)
		}
	})

	t.Run("parent-child subagent budget rollup accumulates CachedTokens and CacheWriteTokens", func(t *testing.T) {
		gcModel := &scriptModel{steps: []step{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("gc"),
				FinishReason: llm.FinishReasonStop,
				Usage: llm.Usage{
					PromptTokens:     10,
					CompletionTokens: 5,
					TotalTokens:      15,
					CachedTokens:     6,
					CacheWriteTokens: 4,
				},
			},
		}}}
		gc := mustAgent(t, agent.Config{Name: "gc", Model: gcModel})

		chModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message:      llm.AssistantMessageWithParts(llm.NewToolCallPart(llm.ToolCall{CallID: "c1", Name: "gc", Input: json.RawMessage(`{"prompt":"go"}`)})),
				FinishReason: llm.FinishReasonTool,
				Usage: llm.Usage{
					PromptTokens:     20,
					CompletionTokens: 10,
					TotalTokens:      30,
					CachedTokens:     8,
					CacheWriteTokens: 12,
				},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("ch"),
				FinishReason: llm.FinishReasonStop,
				Usage: llm.Usage{
					PromptTokens:     25,
					CompletionTokens: 5,
					TotalTokens:      30,
					CachedTokens:     20,
					CacheWriteTokens: 0,
				},
			}},
		}}
		ch := mustAgent(t, agent.Config{Name: "ch", Model: chModel, Tools: []tool.Tool{gc.AsTool()}})

		isolatedModel := &scriptModel{steps: []step{{
			response: &llm.Response{
				Message:      llm.AssistantMessage("isolated"),
				FinishReason: llm.FinishReasonStop,
				Usage: llm.Usage{
					PromptTokens:     500,
					CompletionTokens: 100,
					TotalTokens:      600,
					CachedTokens:     400,
					CacheWriteTokens: 100,
				},
			},
		}}}
		isolated := mustAgent(t, agent.Config{Name: "isolated", Model: isolatedModel})

		rootModel := &scriptModel{steps: []step{
			{response: &llm.Response{
				Message: llm.AssistantMessageWithParts(
					llm.NewToolCallPart(llm.ToolCall{CallID: "r1", Name: "ch", Input: json.RawMessage(`{"prompt":"go"}`)}),
					llm.NewToolCallPart(llm.ToolCall{CallID: "r2", Name: "isolated", Input: json.RawMessage(`{"prompt":"go"}`)}),
				),
				FinishReason: llm.FinishReasonTool,
				Usage: llm.Usage{
					PromptTokens:     40,
					CompletionTokens: 15,
					TotalTokens:      55,
					CachedTokens:     10,
					CacheWriteTokens: 30,
				},
			}},
			{response: &llm.Response{
				Message:      llm.AssistantMessage("root"),
				FinishReason: llm.FinishReasonStop,
				Usage: llm.Usage{
					PromptTokens:     50,
					CompletionTokens: 10,
					TotalTokens:      60,
					CachedTokens:     40,
					CacheWriteTokens: 5,
				},
			}},
		}}
		root := mustAgent(t, agent.Config{
			Name:  "root",
			Model: rootModel,
			Tools: []tool.Tool{
				ch.AsTool(),
				isolated.AsToolWith(agent.AsToolConfig{IsolateBudget: true}),
			},
		})

		resp, err := root.Generate(context.Background(), "go")
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		// Shared chain: gc(10,5,15,6,4) + ch1(20,10,30,8,12) + ch2(25,5,30,20,0) + root1(40,15,55,10,30) + root2(50,10,60,40,5)
		// Isolated child usage must NOT roll up into root.
		want := llm.Usage{
			PromptTokens:     145,
			CompletionTokens: 45,
			TotalTokens:      190,
			CachedTokens:     84,
			CacheWriteTokens: 51,
		}
		if resp.Usage != want {
			t.Fatalf("Usage = %+v, want %+v", resp.Usage, want)
		}
	})
}
