package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	anthropic "github.com/ijaidev/gojent/providers/anthropic"
	google "github.com/ijaidev/gojent/providers/google"
	openai "github.com/ijaidev/gojent/providers/openai"
	"google.golang.org/genai"
)

type promptCacheRecordingStreamer struct {
	inner llm.Streamer
	onReq func(context.Context, *llm.Request)
}

func (r *promptCacheRecordingStreamer) ModelID() string { return r.inner.ModelID() }
func (r *promptCacheRecordingStreamer) Info() llm.Info  { return r.inner.Info() }

func (r *promptCacheRecordingStreamer) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	if r.onReq != nil {
		r.onReq(ctx, req)
	}
	return r.inner.Generate(ctx, req)
}

func (r *promptCacheRecordingStreamer) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	if r.onReq != nil {
		r.onReq(ctx, req)
	}
	return r.inner.Stream(ctx, req)
}

type featureModelStub struct {
	info     llm.Info
	mu       sync.Mutex
	requests []*llm.Request
	handle   func(ctx context.Context, req *llm.Request, idx int) (llm.Message, llm.FinishReason, error)
	usage    llm.Usage
}

func (m *featureModelStub) ModelID() string { return m.info.Model }
func (m *featureModelStub) Info() llm.Info  { return m.info }

func (m *featureModelStub) Generate(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	m.mu.Lock()
	idx := len(m.requests)
	m.requests = append(m.requests, req.Clone())
	m.mu.Unlock()
	if m.handle == nil {
		return &llm.Response{
			Message:      llm.AssistantMessage("ok"),
			FinishReason: llm.FinishReasonStop,
			Usage:        m.usage,
		}, nil
	}
	msg, reason, err := m.handle(ctx, req, idx)
	if err != nil {
		return nil, err
	}
	return &llm.Response{Message: msg, FinishReason: reason, Usage: m.usage}, nil
}

func (m *featureModelStub) snapshotRequests() []*llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*llm.Request, len(m.requests))
	for i, req := range m.requests {
		out[i] = req.Clone()
	}
	return out
}

type featureStreamerStub struct {
	featureModelStub
}

func (m *featureStreamerStub) Stream(ctx context.Context, req *llm.Request) (llm.Stream, error) {
	m.mu.Lock()
	idx := len(m.requests)
	m.requests = append(m.requests, req.Clone())
	m.mu.Unlock()

	msg := llm.AssistantMessage("ok")
	reason := llm.FinishReasonStop
	if m.handle != nil {
		var err error
		msg, reason, err = m.handle(ctx, req, idx)
		if err != nil {
			return nil, err
		}
	}
	events := []llm.StreamEvent{llm.MessageStart{ID: "msg_stub", Model: m.info.Model}}
	for i, part := range msg.Content {
		events = append(events, llm.PartStart{Index: i, Part: part})
	}
	events = append(events, llm.MessageEnd{FinishReason: reason, Usage: m.usage})
	return llm.NewSliceStream(ctx, events), nil
}

type singleModelSource struct {
	providerID string
	modelID    string
	model      llm.Model
}

func (s *singleModelSource) List() []provider.Info {
	return []provider.Info{{
		ID:           s.providerID,
		Name:         s.providerID,
		DefaultModel: s.modelID,
		Models:       []provider.ModelInfo{{ID: s.modelID, Name: s.modelID}},
	}}
}

func (s *singleModelSource) NewModel(_ context.Context, providerID, modelID string) (llm.Model, error) {
	if providerID != s.providerID {
		return nil, provider.ErrUnknownProvider
	}
	if modelID != s.modelID {
		return nil, provider.ErrUnknownModel
	}
	return s.model, nil
}

func TestPromptCacheForModel(t *testing.T) {
	tests := []struct {
		name      string
		model     llm.Model
		sessionID string
		want      *llm.PromptCacheConfig
	}{
		{
			name:      "nil model",
			model:     nil,
			sessionID: "th_1",
			want:      nil,
		},
		{
			name: "cache mode none",
			model: &featureModelStub{info: llm.Info{
				Model:    "m",
				Features: llm.Features{PromptCaching: llm.CacheModeNone, PromptCacheKey: true},
			}},
			sessionID: "th_1",
			want:      nil,
		},
		{
			name: "automatic without key",
			model: &featureModelStub{info: llm.Info{
				Model:    "m",
				Features: llm.Features{PromptCaching: llm.CacheModeAutomatic, PromptCacheKey: false},
			}},
			sessionID: "th_1",
			want:      &llm.PromptCacheConfig{Enabled: true},
		},
		{
			name: "automatic with key and session id",
			model: &featureModelStub{info: llm.Info{
				Model:    "m",
				Features: llm.Features{PromptCaching: llm.CacheModeAutomatic, PromptCacheKey: true},
			}},
			sessionID: "th_1",
			want:      &llm.PromptCacheConfig{Enabled: true, Key: "th_1"},
		},
		{
			name: "automatic with key and empty session id",
			model: &featureModelStub{info: llm.Info{
				Model:    "m",
				Features: llm.Features{PromptCaching: llm.CacheModeAutomatic, PromptCacheKey: true},
			}},
			sessionID: "",
			want:      &llm.PromptCacheConfig{Enabled: true},
		},
		{
			name: "explicit with ttl and without key",
			model: &featureModelStub{info: llm.Info{
				Model:    "m",
				Features: llm.Features{PromptCaching: llm.CacheModeExplicit, PromptCacheTTL: true, PromptCacheKey: false},
			}},
			sessionID: "th_1",
			want:      &llm.PromptCacheConfig{Enabled: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := promptCacheForModel(tc.model, tc.sessionID)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("promptCacheForModel = %+v, want nil", got)
				}
				return
			}
			if got == nil || *got != *tc.want {
				t.Fatalf("promptCacheForModel = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestWrapDefaultPromptCachePreservesStreamerAndOverrides(t *testing.T) {
	defaultCfg := &llm.PromptCacheConfig{Enabled: true, Key: "child-1"}

	nonStreamer := &featureModelStub{info: llm.Info{Model: "plain"}}
	wrappedPlain := wrapDefaultPromptCache(nonStreamer, defaultCfg)
	if _, ok := wrappedPlain.(llm.Streamer); ok {
		t.Fatalf("wrapDefaultPromptCache unexpectedly added llm.Streamer")
	}

	streamer := &featureStreamerStub{featureModelStub: featureModelStub{info: llm.Info{Model: "stream"}}}
	wrappedStream := wrapDefaultPromptCache(streamer, defaultCfg)
	wrappedStreamer, ok := wrappedStream.(llm.Streamer)
	if !ok {
		t.Fatalf("wrapDefaultPromptCache dropped llm.Streamer")
	}

	// Mutating caller's config must not alter the wrapped default.
	defaultCfg.Key = "mutated"
	defaultCfg.Enabled = false

	if _, err := wrappedPlain.Generate(context.Background(), nil); err != nil {
		t.Fatalf("Generate(nil): %v", err)
	}
	if _, err := wrappedPlain.Generate(context.Background(), &llm.Request{
		PromptCache: &llm.PromptCacheConfig{Enabled: false},
	}); err != nil {
		t.Fatalf("Generate(override): %v", err)
	}
	plainReqs := nonStreamer.snapshotRequests()
	if got := plainReqs[0].PromptCache; got == nil || !got.Enabled || got.Key != "child-1" {
		t.Fatalf("plain default PromptCache = %+v, want enabled child-1", got)
	}
	if got := plainReqs[1].PromptCache; got == nil || got.Enabled || got.Key != "" {
		t.Fatalf("plain override PromptCache = %+v, want disabled", got)
	}

	if _, err := wrappedStreamer.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	}); err != nil {
		t.Fatalf("Stream(default): %v", err)
	}
	if _, err := wrappedStreamer.Stream(context.Background(), &llm.Request{
		Messages:    []llm.Message{llm.UserMessage("hi")},
		PromptCache: &llm.PromptCacheConfig{Enabled: true, Key: "explicit"},
	}); err != nil {
		t.Fatalf("Stream(override): %v", err)
	}
	streamReqs := streamer.snapshotRequests()
	if got := streamReqs[0].PromptCache; got == nil || !got.Enabled || got.Key != "child-1" {
		t.Fatalf("stream default PromptCache = %+v, want enabled child-1", got)
	}
	if got := streamReqs[1].PromptCache; got == nil || !got.Enabled || got.Key != "explicit" {
		t.Fatalf("stream override PromptCache = %+v, want explicit", got)
	}
}

func runParentAndChildTurn(t *testing.T, providerID, modelID string, model llm.Model) (parentID, childID string, events []Event) {
	t.Helper()
	store := newFakeStore()
	svc, err := New(Config{
		Store:             store,
		Models:            &singleModelSource{providerID: providerID, modelID: modelID, model: model},
		Workspace:         t.TempDir(),
		DefaultProvider:   providerID,
		DefaultModel:      modelID,
		DefaultAccessMode: AccessFull,
		MaxSteps:          8,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Close(context.Background()); err != nil {
			t.Errorf("Service.Close: %v", err)
		}
	})

	ctx := context.Background()
	thread, err := svc.CreateThread(ctx, CreateThreadInput{})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	run, err := svc.StartMessage(ctx, thread.ID, "delegate to explorer")
	if err != nil {
		t.Fatalf("StartMessage: %v", err)
	}
	reader := subscribe(t, svc, run.ID)
	events = reader.drain(t)
	reader.cancel()
	assertEvent(t, events, EventRunCompleted)

	children, err := svc.ListThreadsFiltered(ctx, ThreadFilter{ParentThreadID: thread.ID})
	if err != nil {
		t.Fatalf("ListThreadsFiltered: %v", err)
	}
	if len(children.Threads) != 1 {
		t.Fatalf("expected 1 child thread under parent %s, got %d", thread.ID, len(children.Threads))
	}
	return thread.ID, children.Threads[0].ID, events
}

func writeNamedSSE(t *testing.T, w http.ResponseWriter, events ...map[string]any) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		eventType, _ := ev["type"].(string)
		payload, err := json.Marshal(ev)
		if err != nil {
			t.Errorf("marshal SSE event: %v", err)
			return
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, payload); err != nil {
			t.Errorf("write SSE event: %v", err)
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func readJSONBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return payload
}

func openAIResponsesFixture(model string, output []any, usage map[string]any) map[string]any {
	if output == nil {
		output = []any{}
	}
	return map[string]any{
		"id": "resp_1", "object": "response", "created_at": 1700000000,
		"model": model, "status": "completed", "output": output,
		"parallel_tool_calls": true, "tool_choice": "auto", "tools": []any{}, "usage": usage,
	}
}

func writeOpenAITextSSE(t *testing.T, w http.ResponseWriter, model, itemID, text string, usage map[string]any) {
	t.Helper()
	msg := map[string]any{
		"id": itemID, "type": "message", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
	}
	writeNamedSSE(t, w,
		map[string]any{"type": "response.created", "sequence_number": 0, "response": openAIResponsesFixture(model, nil, usage)},
		map[string]any{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": map[string]any{
			"id": itemID, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{},
		}},
		map[string]any{"type": "response.content_part.added", "sequence_number": 2, "item_id": itemID, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}},
		map[string]any{"type": "response.output_text.delta", "sequence_number": 3, "item_id": itemID, "output_index": 0, "content_index": 0, "delta": text, "logprobs": []any{}},
		map[string]any{"type": "response.output_text.done", "sequence_number": 4, "item_id": itemID, "output_index": 0, "content_index": 0, "text": text, "logprobs": []any{}},
		map[string]any{"type": "response.content_part.done", "sequence_number": 5, "item_id": itemID, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
		map[string]any{"type": "response.output_item.done", "sequence_number": 6, "output_index": 0, "item": msg},
		map[string]any{"type": "response.completed", "sequence_number": 7, "response": openAIResponsesFixture(model, []any{msg}, usage)},
	)
}

func writeOpenAIToolCallSSE(t *testing.T, w http.ResponseWriter, model, callID, name, args string, usage map[string]any) {
	t.Helper()
	callDone := map[string]any{
		"id": "fc_1", "type": "function_call", "call_id": callID, "name": name, "arguments": args, "status": "completed",
	}
	writeNamedSSE(t, w,
		map[string]any{"type": "response.created", "sequence_number": 0, "response": openAIResponsesFixture(model, nil, usage)},
		map[string]any{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": map[string]any{
			"id": "fc_1", "type": "function_call", "call_id": callID, "name": name, "arguments": "", "status": "in_progress",
		}},
		map[string]any{"type": "response.function_call_arguments.delta", "sequence_number": 2, "item_id": "fc_1", "output_index": 0, "delta": args},
		map[string]any{"type": "response.function_call_arguments.done", "sequence_number": 3, "item_id": "fc_1", "output_index": 0, "arguments": args},
		map[string]any{"type": "response.output_item.done", "sequence_number": 4, "output_index": 0, "item": callDone},
		map[string]any{"type": "response.completed", "sequence_number": 5, "response": openAIResponsesFixture(model, []any{callDone}, usage)},
	)
}

func newOpenAISpawnServer(t *testing.T, model string, usage map[string]any, captured *[]map[string]any, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := readJSONBody(t, r)
		raw, _ := json.Marshal(payload)
		text := string(raw)

		mu.Lock()
		*captured = append(*captured, payload)
		mu.Unlock()

		switch {
		case strings.Contains(text, `"function_call_output"`):
			writeOpenAITextSSE(t, w, model, "msg_1", "parent done", usage)
		case strings.Contains(text, "child cache probe"):
			writeOpenAITextSSE(t, w, model, "msg_c", "child done", usage)
		default:
			writeOpenAIToolCallSSE(t, w, model, "call_1", "subagent_spawn", `{"profile":"explorer","prompt":"child cache probe"}`, usage)
		}
	}))
}

func TestPromptCache_S9_ParentAndSubagentAcrossProviders(t *testing.T) {
	t.Run("Anthropic sends cache_control on parent and child requests", func(t *testing.T) {
		var (
			mu         sync.Mutex
			parentReqs []map[string]any
			childReqs  []map[string]any
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			payload := readJSONBody(t, r)
			raw, _ := json.Marshal(payload)
			text := string(raw)

			isChild := strings.Contains(text, "You are a read-only explorer subagent")
			mu.Lock()
			if isChild {
				childReqs = append(childReqs, payload)
			} else {
				parentReqs = append(parentReqs, payload)
			}
			mu.Unlock()

			usage := map[string]any{
				"input_tokens":                10,
				"output_tokens":               5,
				"cache_creation_input_tokens": 12,
				"cache_read_input_tokens":     8,
			}
			startMsg := map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id": "msg_1", "type": "message", "role": "assistant",
					"model": "claude-sonnet-4-5", "content": []any{}, "usage": usage,
				},
			}
			switch {
			case strings.Contains(text, `"tool_result"`):
				writeNamedSSE(t, w,
					startMsg,
					map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
					map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "parent done"}},
					map[string]any{"type": "content_block_stop", "index": 0},
					map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": usage},
					map[string]any{"type": "message_stop"},
				)
			case isChild:
				writeNamedSSE(t, w,
					startMsg,
					map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
					map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "child done"}},
					map[string]any{"type": "content_block_stop", "index": 0},
					map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": usage},
					map[string]any{"type": "message_stop"},
				)
			default:
				writeNamedSSE(t, w,
					startMsg,
					map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{
						"type": "tool_use", "id": "toolu_1", "name": "subagent_spawn", "input": map[string]any{},
					}},
					map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{
						"type": "input_json_delta", "partial_json": `{"profile":"explorer","prompt":"child cache probe"}`,
					}},
					map[string]any{"type": "content_block_stop", "index": 0},
					map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}, "usage": usage},
					map[string]any{"type": "message_stop"},
				)
			}
		}))
		defer server.Close()

		model, err := anthropic.New(context.Background(), anthropic.Config{
			Model:   "claude-sonnet-4-5",
			APIKey:  "test-key",
			BaseURL: server.URL,
		})
		if err != nil {
			t.Fatalf("anthropic.New: %v", err)
		}
		_, _, events := runParentAndChildTurn(t, "anthropic", "claude-sonnet-4-5", model)
		completed := assertEvent(t, events, EventRunCompleted).Data.(RunCompletedEvent)
		if completed.Usage.CachedTokens == 0 || completed.Usage.CacheWriteTokens == 0 {
			t.Fatalf("expected non-zero Anthropic cache tokens in completed usage: %+v", completed.Usage)
		}

		assertHasCacheControl := func(label string, reqs []map[string]any) {
			t.Helper()
			if len(reqs) == 0 {
				t.Fatalf("%s captured zero requests", label)
			}
			for i, req := range reqs {
				encoded, _ := json.Marshal(req)
				if !strings.Contains(string(encoded), `"cache_control":{"type":"ephemeral"}`) {
					t.Fatalf("%s request[%d] missing ephemeral cache_control: %s", label, i, encoded)
				}
			}
		}
		mu.Lock()
		gotParentReqs := append([]map[string]any(nil), parentReqs...)
		gotChildReqs := append([]map[string]any(nil), childReqs...)
		mu.Unlock()
		assertHasCacheControl("parent", gotParentReqs)
		assertHasCacheControl("child", gotChildReqs)
	})

	t.Run("official OpenAI sets prompt_cache_key to parent and child session IDs", func(t *testing.T) {
		t.Setenv("OPENAI_BASE_URL", "")
		officialModel, err := openai.New(context.Background(), openai.Config{
			Model:  "gpt-5",
			APIKey: "test-key",
		})
		if err != nil {
			t.Fatalf("official openai.New: %v", err)
		}
		if info := officialModel.Info().Features; info.PromptCaching != llm.CacheModeAutomatic || !info.PromptCacheKey {
			t.Fatalf("official OpenAI features = %+v, want automatic with PromptCacheKey=true", info)
		}
		if cfg := promptCacheForModel(officialModel, "th_official"); cfg == nil || !cfg.Enabled || cfg.Key != "th_official" || cfg.TTL != "" {
			t.Fatalf("official promptCacheForModel = %+v, want enabled key=th_official", cfg)
		}

		var (
			mu         sync.Mutex
			parentReqs []map[string]any
			childReqs  []map[string]any
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			payload := readJSONBody(t, r)
			raw, _ := json.Marshal(payload)
			text := string(raw)

			isChild := strings.Contains(text, "You are a read-only explorer subagent")
			mu.Lock()
			if isChild {
				childReqs = append(childReqs, payload)
			} else {
				parentReqs = append(parentReqs, payload)
			}
			mu.Unlock()

			usage := map[string]any{
				"input_tokens":          10,
				"input_tokens_details":  map[string]any{"cached_tokens": 4},
				"output_tokens":         5,
				"output_tokens_details": map[string]any{"reasoning_tokens": 0},
				"total_tokens":          15,
			}
			switch {
			case strings.Contains(text, `"function_call_output"`):
				writeOpenAITextSSE(t, w, "gpt-5", "msg_1", "parent done", usage)
			case isChild:
				writeOpenAITextSSE(t, w, "gpt-5", "msg_c", "child done", usage)
			default:
				writeOpenAIToolCallSSE(t, w, "gpt-5", "call_1", "subagent_spawn", `{"profile":"explorer","prompt":"child cache probe"}`, usage)
			}
		}))
		defer server.Close()

		enableKey := true
		model, err := openai.New(context.Background(), openai.Config{
			Model:                "gpt-5",
			APIKey:               "test-key",
			BaseURL:              server.URL,
			EnablePromptCacheKey: &enableKey,
		})
		if err != nil {
			t.Fatalf("openai.New: %v", err)
		}
		parentID, childID, _ := runParentAndChildTurn(t, "openai", "gpt-5", model)
		if parentID == childID {
			t.Fatalf("parentID and childID collided: %s", parentID)
		}
		mu.Lock()
		gotParentReqs := append([]map[string]any(nil), parentReqs...)
		gotChildReqs := append([]map[string]any(nil), childReqs...)
		mu.Unlock()
		if len(gotParentReqs) == 0 || len(gotChildReqs) == 0 {
			t.Fatalf("captured parent=%d child=%d requests", len(gotParentReqs), len(gotChildReqs))
		}
		for i, req := range gotParentReqs {
			if got, _ := req["prompt_cache_key"].(string); got != parentID {
				t.Fatalf("parent req[%d] prompt_cache_key = %q, want %q", i, got, parentID)
			}
		}
		for i, req := range gotChildReqs {
			if got, _ := req["prompt_cache_key"].(string); got != childID {
				t.Fatalf("child req[%d] prompt_cache_key = %q, want %q", i, got, childID)
			}
		}
	})

	t.Run("Google enables automatic caching without TTL or key", func(t *testing.T) {
		var (
			mu    sync.Mutex
			count int
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			payload := readJSONBody(t, r)
			raw, _ := json.Marshal(payload)
			text := string(raw)

			mu.Lock()
			count++
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeChunk := func(parts []map[string]any, finish string) {
				chunk := map[string]any{
					"candidates": []map[string]any{{
						"content":      map[string]any{"role": "model", "parts": parts},
						"finishReason": finish,
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":        10,
						"candidatesTokenCount":    4,
						"totalTokenCount":         14,
						"cachedContentTokenCount": 6,
					},
				}
				encoded, _ := json.Marshal(chunk)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
				if flusher != nil {
					flusher.Flush()
				}
			}
			switch {
			case strings.Contains(text, `"functionResponse"`):
				writeChunk([]map[string]any{{"text": "parent done"}}, "STOP")
			case strings.Contains(text, "child cache probe"):
				writeChunk([]map[string]any{{"text": "child done"}}, "STOP")
			default:
				writeChunk([]map[string]any{{
					"functionCall": map[string]any{
						"id":   "call_1",
						"name": "subagent_spawn",
						"args": map[string]any{"profile": "explorer", "prompt": "child cache probe"},
					},
				}}, "STOP")
			}
		}))
		defer server.Close()

		model, err := google.New(context.Background(), google.Config{
			Model:  "gemini-2.5-flash",
			APIKey: "test-key",
			ClientConfig: &genai.ClientConfig{
				HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
			},
		})
		if err != nil {
			t.Fatalf("google.New: %v", err)
		}
		if f := model.Info().Features; f.PromptCaching != llm.CacheModeAutomatic || f.PromptCacheTTL || f.PromptCacheKey {
			t.Fatalf("Google features = %+v, want automatic without TTL or key", f)
		}
		if cfg := promptCacheForModel(model, "th_google"); cfg == nil || !cfg.Enabled || cfg.TTL != "" || cfg.Key != "" {
			t.Fatalf("Google promptCacheForModel = %+v, want enabled without TTL or key", cfg)
		}
		var (
			recMu    sync.Mutex
			recorded []struct {
				sessionID string
				cache     *llm.PromptCacheConfig
			}
		)
		wrapped := &promptCacheRecordingStreamer{
			inner: model,
			onReq: func(ctx context.Context, req *llm.Request) {
				sess, _ := session.FromContext(ctx)
				recMu.Lock()
				recorded = append(recorded, struct {
					sessionID string
					cache     *llm.PromptCacheConfig
				}{
					sessionID: sess.ID,
					cache:     req.PromptCache.Clone(),
				})
				recMu.Unlock()
			},
		}
		parentID, childID, events := runParentAndChildTurn(t, "google", "gemini-2.5-flash", wrapped)
		completed := assertEvent(t, events, EventRunCompleted).Data.(RunCompletedEvent)
		if completed.Usage.CachedTokens == 0 {
			t.Fatalf("expected Google CachedTokens > 0, got %+v", completed.Usage)
		}
		mu.Lock()
		gotCount := count
		mu.Unlock()
		if gotCount < 3 {
			t.Fatalf("Google request count = %d, want >= 3 (parent spawn, child, parent final)", gotCount)
		}
		recMu.Lock()
		gotRecorded := append([]struct {
			sessionID string
			cache     *llm.PromptCacheConfig
		}(nil), recorded...)
		recMu.Unlock()
		var parentCalls, childCalls int
		for i, rec := range gotRecorded {
			if rec.cache == nil || !rec.cache.Enabled || rec.cache.TTL != "" || rec.cache.Key != "" {
				t.Fatalf("Google model req[%d] (session=%q) PromptCache = %+v, want enabled without TTL or key", i, rec.sessionID, rec.cache)
			}
			switch rec.sessionID {
			case parentID:
				parentCalls++
			case childID:
				childCalls++
			}
		}
		if parentCalls < 2 || childCalls < 1 {
			t.Fatalf("Google recorded calls parent=%d child=%d, want parent>=2 and child>=1", parentCalls, childCalls)
		}
	})

	t.Run("custom OpenAI-compatible endpoint omits prompt_cache_key on wire", func(t *testing.T) {
		t.Setenv("OPENAI_BASE_URL", "")
		var (
			mu   sync.Mutex
			reqs []map[string]any
		)
		usage := map[string]any{
			"input_tokens":  10,
			"output_tokens": 5,
			"total_tokens":  15,
		}
		server := newOpenAISpawnServer(t, "local-model", usage, &reqs, &mu)
		defer server.Close()

		model, err := openai.New(context.Background(), openai.Config{
			Model:   "local-model",
			APIKey:  "test-key",
			BaseURL: server.URL,
		})
		if err != nil {
			t.Fatalf("openai.New custom: %v", err)
		}
		if f := model.Info().Features; f.PromptCaching != llm.CacheModeAutomatic || f.PromptCacheKey {
			t.Fatalf("custom OpenAI features = %+v, want automatic with PromptCacheKey=false", f)
		}
		_, _, _ = runParentAndChildTurn(t, "custom-openai", "local-model", model)
		mu.Lock()
		gotReqs := append([]map[string]any(nil), reqs...)
		mu.Unlock()
		if len(gotReqs) < 3 {
			t.Fatalf("custom endpoint request count = %d, want >= 3", len(gotReqs))
		}
		for i, req := range gotReqs {
			if _, exists := req["prompt_cache_key"]; exists {
				t.Fatalf("custom endpoint req[%d] unexpectedly included prompt_cache_key: %v", i, req["prompt_cache_key"])
			}
		}
	})

	t.Run("CacheModeNone passes nil PromptCache on parent and child", func(t *testing.T) {
		model := &featureStreamerStub{
			featureModelStub: featureModelStub{
				info: llm.Info{
					Provider: "none-prov",
					Model:    "plain-model",
					Features: llm.Features{
						Streaming:         true,
						Tools:             true,
						ParallelToolCalls: true,
						PromptCaching:     llm.CacheModeNone,
					},
				},
				usage: llm.Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6},
				handle: func(_ context.Context, req *llm.Request, _ int) (llm.Message, llm.FinishReason, error) {
					last := req.Messages[len(req.Messages)-1]
					switch {
					case len(last.ToolResults()) > 0:
						return llm.AssistantMessage("parent done"), llm.FinishReasonStop, nil
					case strings.Contains(last.Text(), "child cache probe"):
						return llm.AssistantMessage("child done"), llm.FinishReasonStop, nil
					default:
						return llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.Part{llm.NewToolCallPart(llm.ToolCall{
								CallID: "call_1",
								Name:   "subagent_spawn",
								Input:  json.RawMessage(`{"profile":"explorer","prompt":"child cache probe"}`),
							})},
						}, llm.FinishReasonTool, nil
					}
				},
			},
		}
		_, _, _ = runParentAndChildTurn(t, "none-prov", "plain-model", model)
		reqs := model.snapshotRequests()
		if len(reqs) < 3 {
			t.Fatalf("CacheModeNone request count = %d, want >= 3", len(reqs))
		}
		for i, req := range reqs {
			if req.PromptCache != nil {
				t.Fatalf("CacheModeNone req[%d].PromptCache = %+v, want nil", i, req.PromptCache)
			}
		}
	})
}
