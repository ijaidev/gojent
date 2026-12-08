package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)

func countCacheControl(v any) int {
	switch node := v.(type) {
	case map[string]any:
		total := 0
		if _, ok := node["cache_control"]; ok {
			total++
		}
		for _, child := range node {
			total += countCacheControl(child)
		}
		return total
	case []any:
		total := 0
		for _, item := range node {
			total += countCacheControl(item)
		}
		return total
	default:
		return 0
	}
}

func decodeWireRequest(t *testing.T, value any) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(mustJSON(t, value), &out); err != nil {
		t.Fatalf("unmarshal wire request: %v", err)
	}
	return out
}

func TestModelInfoPromptCaching(t *testing.T) {
	model, err := New(context.Background(), Config{Model: "claude-test", APIKey: "test-key"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	features := model.Info().Features
	if features.PromptCaching != llm.CacheModeExplicit {
		t.Errorf("PromptCaching = %q, want %q", features.PromptCaching, llm.CacheModeExplicit)
	}
	if !features.PromptCacheTTL {
		t.Error("PromptCacheTTL = false, want true")
	}
	if features.PromptCacheKey {
		t.Error("PromptCacheKey = true, want false")
	}
}

func TestPromptCacheUnsetEmitsNoCacheControl(t *testing.T) {
	model := &Model{modelID: "claude-test", maxTokens: DefaultMaxTokens}

	for _, tc := range []struct {
		name string
		cfg  *llm.PromptCacheConfig
	}{
		{name: "nil", cfg: nil},
		{name: "disabled", cfg: &llm.PromptCacheConfig{Enabled: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &llm.Request{
				Messages: []llm.Message{
					llm.SystemMessage("system prompt"),
					llm.UserMessage("hello"),
				},
				Tools: []llm.ToolDefinition{{
					Name:       "lookup",
					Parameters: map[string]any{"type": "object"},
				}},
				PromptCache: tc.cfg,
			}
			params, err := model.requestParams(req)
			if err != nil {
				t.Fatalf("requestParams: %v", err)
			}
			raw := mustJSON(t, params)
			if strings.Contains(string(raw), "cache_control") {
				t.Fatalf("unexpected cache_control in wire JSON: %s", raw)
			}
			if count := countCacheControl(decodeWireRequest(t, params)); count != 0 {
				t.Fatalf("cache_control count = %d, want 0", count)
			}
		})
	}
}

func TestPromptCacheBreakpointsAndTTLs(t *testing.T) {
	model := &Model{modelID: "claude-test", maxTokens: DefaultMaxTokens}

	thinking := llm.NewReasoningPart("thought")
	if err := attachState(thinking, partState{Signature: thinkingSignatureFixture}); err != nil {
		t.Fatalf("attach thinking: %v", err)
	}
	redacted := llm.NewReasoningPart("")
	redacted.Redacted = true
	if err := attachState(redacted, partState{RedactedData: "opaque-redacted"}); err != nil {
		t.Fatalf("attach redacted: %v", err)
	}

	baseReq := func(cfg *llm.PromptCacheConfig) *llm.Request {
		return &llm.Request{
			PromptCache: cfg,
			Tools: []llm.ToolDefinition{
				{Name: "first_tool", Parameters: map[string]any{"type": "object"}},
				{Name: "last_tool", Parameters: map[string]any{"type": "object"}},
			},
			Messages: []llm.Message{
				llm.SystemMessage("system one"),
				llm.DeveloperMessage("system two"),
				llm.UserMessage("first user"),
				{
					Role: llm.RoleAssistant,
					Content: []llm.Part{
						thinking,
						llm.NewTextPart("calling tool"),
						llm.NewToolCallPart(llm.ToolCall{
							CallID: "toolu_1",
							Name:   "last_tool",
							Kind:   llm.ToolKindFunction,
							Input:  json.RawMessage(`{}`),
						}),
					},
				},
				llm.UserMessageWithParts(llm.NewToolResultPart(llm.ToolResult{
					CallID:  "toolu_1",
					Name:    "last_tool",
					Kind:    llm.ToolKindFunction,
					Status:  llm.ToolStatusCompleted,
					Content: []llm.Part{llm.NewTextPart("ok")},
				})),
				{
					Role:    llm.RoleAssistant,
					Content: []llm.Part{redacted},
				},
			},
		}
	}

	tests := []struct {
		name    string
		ttl     llm.CacheTTL
		wantTTL string
		hasTTL  bool
	}{
		{name: "default ttl omits ttl", ttl: llm.CacheTTLDefault, hasTTL: false},
		{name: "5m ttl", ttl: llm.CacheTTL5m, wantTTL: "5m", hasTTL: true},
		{name: "1h ttl", ttl: llm.CacheTTL1h, wantTTL: "1h", hasTTL: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params, err := model.requestParams(baseReq(&llm.PromptCacheConfig{
				Enabled: true,
				TTL:     tc.ttl,
			}))
			if err != nil {
				t.Fatalf("requestParams: %v", err)
			}
			wire := decodeWireRequest(t, params)

			totalBreakpoints := countCacheControl(wire)
			if totalBreakpoints != 3 {
				t.Fatalf("total cache_control breakpoints = %d, want 3 (must be <= 4)", totalBreakpoints)
			}

			assertCC := func(label string, block map[string]any, want bool) {
				t.Helper()
				rawCC, exists := block["cache_control"]
				if !want {
					if exists {
						t.Errorf("%s unexpectedly has cache_control: %v", label, rawCC)
					}
					return
				}
				if !exists {
					t.Fatalf("%s missing cache_control", label)
				}
				cc, ok := rawCC.(map[string]any)
				if !ok {
					t.Fatalf("%s cache_control = %T, want object", label, rawCC)
				}
				if cc["type"] != "ephemeral" {
					t.Errorf("%s cache_control.type = %v, want ephemeral", label, cc["type"])
				}
				gotTTL, hasTTL := cc["ttl"]
				if tc.hasTTL {
					if !hasTTL || gotTTL != tc.wantTTL {
						t.Errorf("%s cache_control.ttl = %v (present=%v), want %q", label, gotTTL, hasTTL, tc.wantTTL)
					}
				} else if hasTTL {
					t.Errorf("%s cache_control unexpectedly set ttl=%v for default", label, gotTTL)
				}
			}

			tools := wire["tools"].([]any)
			assertCC("tools[0]", tools[0].(map[string]any), false)
			assertCC("tools[1]", tools[1].(map[string]any), true)

			system := wire["system"].([]any)
			assertCC("system[0]", system[0].(map[string]any), false)
			assertCC("system[1]", system[1].(map[string]any), true)

			messages := wire["messages"].([]any)
			// messages[2] is user tool_result (last cacheable block before trailing redacted_thinking).
			msg2Content := messages[2].(map[string]any)["content"].([]any)
			assertCC("messages[2].content[0] (tool_result)", msg2Content[0].(map[string]any), true)
			// messages[3] is assistant redacted_thinking -> must never get cache_control.
			msg3Content := messages[3].(map[string]any)["content"].([]any)
			assertCC("messages[3].content[0] (redacted_thinking)", msg3Content[0].(map[string]any), false)
			// messages[1] is assistant thinking + text + tool_use -> none should have cache_control.
			msg1Content := messages[1].(map[string]any)["content"].([]any)
			for i, b := range msg1Content {
				assertCC("messages[1].content", b.(map[string]any), false)
				_ = i
			}
		})
	}
}

func TestPromptCacheSkipsNonCacheableBlocksAndMarksEachCacheableType(t *testing.T) {
	model := &Model{modelID: "claude-test", maxTokens: DefaultMaxTokens}

	hostedCall := llm.NewToolCallPart(llm.ToolCall{
		CallID: "srvtoolu_1",
		Name:   "web_search",
		Kind:   llm.ToolKindServer,
		Input:  json.RawMessage(`{"query":"go"}`),
	})
	if err := attachState(hostedCall, partState{
		ServerResult: json.RawMessage(`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}`),
	}); err != nil {
		t.Fatalf("attach hosted state: %v", err)
	}

	thinking := llm.NewReasoningPart("step")
	if err := attachState(thinking, partState{Signature: thinkingSignatureFixture}); err != nil {
		t.Fatalf("attach thinking: %v", err)
	}

	t.Run("skips trailing hosted blocks and thinking to mark prior text", func(t *testing.T) {
		params, err := model.requestParams(&llm.Request{
			PromptCache: &llm.PromptCacheConfig{Enabled: true},
			Messages: []llm.Message{
				llm.UserMessage("find go"),
				{Role: llm.RoleAssistant, Content: []llm.Part{thinking, hostedCall}},
			},
		})
		if err != nil {
			t.Fatalf("requestParams: %v", err)
		}
		wire := decodeWireRequest(t, params)
		if count := countCacheControl(wire); count != 1 {
			t.Fatalf("cache_control count = %d, want 1", count)
		}
		messages := wire["messages"].([]any)
		userBlock := messages[0].(map[string]any)["content"].([]any)[0].(map[string]any)
		if _, ok := userBlock["cache_control"]; !ok {
			t.Fatalf("expected cache_control on user text block, got %v", userBlock)
		}
		assistantBlocks := messages[1].(map[string]any)["content"].([]any)
		for i, raw := range assistantBlocks {
			if _, ok := raw.(map[string]any)["cache_control"]; ok {
				t.Fatalf("assistant block %d unexpectedly has cache_control: %v", i, raw)
			}
		}
	})

	t.Run("thinking-only message gets zero breakpoints", func(t *testing.T) {
		params, err := model.requestParams(&llm.Request{
			PromptCache: &llm.PromptCacheConfig{Enabled: true},
			Messages: []llm.Message{
				{Role: llm.RoleAssistant, Content: []llm.Part{thinking}},
			},
		})
		if err != nil {
			t.Fatalf("requestParams: %v", err)
		}
		if count := countCacheControl(decodeWireRequest(t, params)); count != 0 {
			t.Fatalf("cache_control count = %d, want 0", count)
		}
	})

	t.Run("last image block receives cache_control", func(t *testing.T) {
		params, err := model.requestParams(&llm.Request{
			PromptCache: &llm.PromptCacheConfig{Enabled: true},
			Messages: []llm.Message{
				llm.UserMessageWithParts(
					llm.NewTextPart("describe"),
					llm.FileFromBytes([]byte("png"), "image/png"),
				),
			},
		})
		if err != nil {
			t.Fatalf("requestParams: %v", err)
		}
		wire := decodeWireRequest(t, params)
		blocks := wire["messages"].([]any)[0].(map[string]any)["content"].([]any)
		if _, ok := blocks[0].(map[string]any)["cache_control"]; ok {
			t.Fatal("text block before image unexpectedly got cache_control")
		}
		if _, ok := blocks[1].(map[string]any)["cache_control"]; !ok {
			t.Fatal("image block missing cache_control")
		}
	})

	t.Run("last document block receives cache_control", func(t *testing.T) {
		params, err := model.requestParams(&llm.Request{
			PromptCache: &llm.PromptCacheConfig{Enabled: true},
			Messages: []llm.Message{
				llm.UserMessageWithParts(
					llm.NewTextPart("summarize"),
					llm.FileFromBytes([]byte("doc"), "text/plain"),
				),
			},
		})
		if err != nil {
			t.Fatalf("requestParams: %v", err)
		}
		wire := decodeWireRequest(t, params)
		blocks := wire["messages"].([]any)[0].(map[string]any)["content"].([]any)
		if _, ok := blocks[0].(map[string]any)["cache_control"]; ok {
			t.Fatal("preceding text block must not receive cache_control when document is last")
		}
		if _, ok := blocks[1].(map[string]any)["cache_control"]; !ok {
			t.Fatal("document block missing cache_control")
		}
		if got := countCacheControl(wire); got != 1 {
			t.Fatalf("cache_control count = %d, want 1", got)
		}
	})

	t.Run("last tool_use block receives cache_control", func(t *testing.T) {
		params, err := model.requestParams(&llm.Request{
			PromptCache: &llm.PromptCacheConfig{Enabled: true},
			Messages: []llm.Message{
				llm.UserMessage("run"),
				{
					Role: llm.RoleAssistant,
					Content: []llm.Part{
						llm.NewToolCallPart(llm.ToolCall{
							CallID: "toolu_1",
							Name:   "lookup",
							Kind:   llm.ToolKindFunction,
							Input:  json.RawMessage(`{"q":"go"}`),
						}),
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("requestParams: %v", err)
		}
		wire := decodeWireRequest(t, params)
		blocks := wire["messages"].([]any)[1].(map[string]any)["content"].([]any)
		if _, ok := blocks[0].(map[string]any)["cache_control"]; !ok {
			t.Fatal("tool_use block missing cache_control")
		}
	})
}

func TestPromptCacheProviderDefaultAndRequestOverride(t *testing.T) {
	cfgCache := &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL1h}
	model, err := New(context.Background(), Config{
		Model:       "claude-test",
		APIKey:      "test-key",
		PromptCache: cfgCache,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Mutating the caller's config after New must not affect the model.
	cfgCache.Enabled = false
	cfgCache.TTL = llm.CacheTTL5m

	// 1. Inherits provider default (1h).
	params, err := model.requestParams(&llm.Request{
		Messages: []llm.Message{llm.UserMessage("hello")},
	})
	if err != nil {
		t.Fatalf("requestParams default: %v", err)
	}
	wire := decodeWireRequest(t, params)
	msgBlock := wire["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	cc, ok := msgBlock["cache_control"].(map[string]any)
	if !ok || cc["ttl"] != "1h" {
		t.Fatalf("provider default cache_control = %v, want ttl=1h", msgBlock["cache_control"])
	}

	// 2. Request overrides TTL to 5m.
	params, err = model.requestParams(&llm.Request{
		Messages:    []llm.Message{llm.UserMessage("hello")},
		PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m},
	})
	if err != nil {
		t.Fatalf("requestParams override 5m: %v", err)
	}
	wire = decodeWireRequest(t, params)
	msgBlock = wire["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	cc, ok = msgBlock["cache_control"].(map[string]any)
	if !ok || cc["ttl"] != "5m" {
		t.Fatalf("override 5m cache_control = %v, want ttl=5m", msgBlock["cache_control"])
	}

	// 3. Explicit Enabled: false disables provider default.
	params, err = model.requestParams(&llm.Request{
		Messages:    []llm.Message{llm.UserMessage("hello")},
		PromptCache: &llm.PromptCacheConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("requestParams disable: %v", err)
	}
	if count := countCacheControl(decodeWireRequest(t, params)); count != 0 {
		t.Fatalf("explicit disable emitted %d cache_control fields, want 0", count)
	}
}

func TestPromptCacheValidationRejectsUnsupported(t *testing.T) {
	tests := []struct {
		name        string
		providerCfg *llm.PromptCacheConfig
		requestCfg  *llm.PromptCacheConfig
	}{
		{
			name:       "request key unsupported",
			requestCfg: &llm.PromptCacheConfig{Enabled: true, Key: "tenant-a"},
		},
		{
			name:        "provider key unsupported",
			providerCfg: &llm.PromptCacheConfig{Enabled: true, Key: "tenant-a"},
		},
		{
			name:       "request invalid ttl",
			requestCfg: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL("2h")},
		},
		{
			name:        "provider invalid ttl",
			providerCfg: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL("2h")},
		},
		{
			name:       "disabled with ttl",
			requestCfg: &llm.PromptCacheConfig{Enabled: false, TTL: llm.CacheTTL5m},
		},
		{
			name:        "provider disabled with key",
			providerCfg: &llm.PromptCacheConfig{Enabled: false, Key: "tenant-a"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, err := New(context.Background(), Config{
				Model:       "claude-test",
				APIKey:      "test-key",
				PromptCache: tc.providerCfg,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = model.requestParams(&llm.Request{
				Messages:    []llm.Message{llm.UserMessage("hello")},
				PromptCache: tc.requestCfg,
			})
			if !errors.Is(err, llm.ErrUnsupported) {
				t.Fatalf("err = %v, want ErrUnsupported", err)
			}
		})
	}
}

func TestPromptCacheWireHTTPAndUsageParity(t *testing.T) {
	cases := []struct {
		name       string
		startUsage map[string]any
		deltaUsage map[string]any
		respUsage  map[string]any
		wantUsage  llm.Usage
	}{
		{
			name: "message_start cache counts preserved when message_delta omits them",
			startUsage: map[string]any{
				"input_tokens":                100,
				"output_tokens":               1,
				"cache_creation_input_tokens": 40,
				"cache_read_input_tokens":     60,
			},
			deltaUsage: map[string]any{
				"output_tokens": 25,
			},
			respUsage: map[string]any{
				"input_tokens":                100,
				"output_tokens":               25,
				"cache_creation_input_tokens": 40,
				"cache_read_input_tokens":     60,
			},
			wantUsage: llm.Usage{
				PromptTokens:     200,
				CompletionTokens: 25,
				TotalTokens:      225,
				CachedTokens:     60,
				CacheWriteTokens: 40,
			},
		},
		{
			name: "message_start cache counts preserved when message_delta sends null and updates input_tokens",
			startUsage: map[string]any{
				"input_tokens":                80,
				"output_tokens":               1,
				"cache_creation_input_tokens": 20,
				"cache_read_input_tokens":     50,
			},
			deltaUsage: map[string]any{
				"input_tokens":                90,
				"output_tokens":               15,
				"cache_creation_input_tokens": nil,
				"cache_read_input_tokens":     nil,
			},
			respUsage: map[string]any{
				"input_tokens":                90,
				"output_tokens":               15,
				"cache_creation_input_tokens": 20,
				"cache_read_input_tokens":     50,
			},
			wantUsage: llm.Usage{
				PromptTokens:     160,
				CompletionTokens: 15,
				TotalTokens:      175,
				CachedTokens:     50,
				CacheWriteTokens: 20,
			},
		},
		{
			name: "message_delta updates cache counts while omitting input_tokens",
			startUsage: map[string]any{
				"input_tokens":                10,
				"output_tokens":               1,
				"cache_creation_input_tokens": 0,
				"cache_read_input_tokens":     0,
			},
			deltaUsage: map[string]any{
				"output_tokens":               12,
				"cache_creation_input_tokens": 30,
				"cache_read_input_tokens":     70,
			},
			respUsage: map[string]any{
				"input_tokens":                10,
				"output_tokens":               12,
				"cache_creation_input_tokens": 30,
				"cache_read_input_tokens":     70,
			},
			wantUsage: llm.Usage{
				PromptTokens:     110,
				CompletionTokens: 12,
				TotalTokens:      122,
				CachedTokens:     70,
				CacheWriteTokens: 30,
			},
		},
		{
			name: "message_delta updates all cache and input counts",
			startUsage: map[string]any{
				"input_tokens":                10,
				"output_tokens":               1,
				"cache_creation_input_tokens": 5,
				"cache_read_input_tokens":     5,
			},
			deltaUsage: map[string]any{
				"input_tokens":                12,
				"output_tokens":               8,
				"cache_creation_input_tokens": 18,
				"cache_read_input_tokens":     20,
			},
			respUsage: map[string]any{
				"input_tokens":                12,
				"output_tokens":               8,
				"cache_creation_input_tokens": 18,
				"cache_read_input_tokens":     20,
			},
			wantUsage: llm.Usage{
				PromptTokens:     50,
				CompletionTokens: 8,
				TotalTokens:      58,
				CachedTokens:     20,
				CacheWriteTokens: 18,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := map[string]any{
				"id":            "msg_cache",
				"type":          "message",
				"role":          "assistant",
				"model":         "claude-test",
				"content":       []any{map[string]any{"type": "text", "text": "cached ok"}},
				"stop_reason":   "end_turn",
				"stop_sequence": nil,
				"usage":         tc.respUsage,
			}

			var captured []map[string]any
			handler := func(w http.ResponseWriter, r *http.Request) {
				var reqBody map[string]any
				if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
					t.Errorf("decode request body: %v", err)
					http.Error(w, "bad body", http.StatusBadRequest)
					return
				}
				captured = append(captured, reqBody)
				if stream, _ := reqBody["stream"].(bool); stream {
					writeSSE(t, w,
						map[string]any{
							"type": "message_start",
							"message": map[string]any{
								"id":            "msg_cache",
								"type":          "message",
								"role":          "assistant",
								"model":         "claude-test",
								"content":       []any{},
								"stop_reason":   nil,
								"stop_sequence": nil,
								"usage":         tc.startUsage,
							},
						},
						map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
						map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "cached ok"}},
						map[string]any{"type": "content_block_stop", "index": 0},
						map[string]any{
							"type": "message_delta",
							"delta": map[string]any{
								"stop_reason":   "end_turn",
								"stop_sequence": nil,
							},
							"usage": tc.deltaUsage,
						},
						map[string]any{"type": "message_stop"},
					)
					return
				}
				writeJSON(t, w, response)
			}

			usage := tc.wantUsage
			llmtest.Run(t, func(t *testing.T) llm.Model {
				return newTestModel(t, handler)
			}, llmtest.Case{
				Name: "CacheUsageParity",
				Request: &llm.Request{
					PromptCache: &llm.PromptCacheConfig{Enabled: true, TTL: llm.CacheTTL5m},
					Messages: []llm.Message{
						llm.SystemMessage("system"),
						llm.UserMessage("hello"),
					},
				},
				Text:            "cached ok",
				Usage:           &usage,
				FinishReason:    llm.FinishReasonStop,
				RawFinishReason: "end_turn",
				Status:          llm.MessageStatusCompleted,
			})

			if len(captured) != 2 {
				t.Fatalf("captured %d HTTP requests, want 2 (Generate + Stream)", len(captured))
			}
			for i, body := range captured {
				if count := countCacheControl(body); count != 2 {
					t.Errorf("request[%d] cache_control count = %d, want 2", i, count)
				}
			}
		})
	}
}
