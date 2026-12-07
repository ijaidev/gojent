package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	openai "github.com/ijaidev/gojent/providers/openai"
)

func TestPromptStreamsChatCompletionsReasoningEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"opencode-reasoner","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"First, "},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"opencode-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"analyze the bug."},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"opencode-reasoner","choices":[{"index":0,"delta":{"content":"Fixed "},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"opencode-reasoner","choices":[{"index":0,"delta":{"content":"it."},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"opencode-reasoner","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":18,"total_tokens":30,"completion_tokens_details":{"reasoning_tokens":7}}}`,
		}
		for _, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := newHarness(t, func() llm.Model {
		model, err := openai.NewChatCompletion(context.Background(), openai.ChatCompletionConfig{
			Model:   "opencode-reasoner",
			APIKey:  "test-key",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("openai.NewChatCompletion: %v", err)
		}
		return model
	})
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	_, _ = h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "debug this"}},
	})

	var (
		order   []string
		thought strings.Builder
		text    strings.Builder
		sawIdle bool
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			thought.WriteString(chunk)
			order = append(order, "thought")
		case "agent_message_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			text.WriteString(chunk)
			order = append(order, "text")
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
				if update["stopReason"] != "end_turn" {
					t.Fatalf("stopReason = %v, want end_turn", update["stopReason"])
				}
				usage, _ := update["usage"].(map[string]any)
				if usage["thoughtTokens"] != float64(7) {
					t.Fatalf("thoughtTokens = %v, want 7", usage["thoughtTokens"])
				}
			}
		}
	}

	if thought.String() != "First, analyze the bug." {
		t.Fatalf("streamed thought = %q, want %q", thought.String(), "First, analyze the bug.")
	}
	if text.String() != "Fixed it." {
		t.Fatalf("streamed text = %q, want %q", text.String(), "Fixed it.")
	}
	if len(order) < 2 || order[0] != "thought" || order[len(order)-1] != "text" {
		t.Fatalf("update order = %v, want thought before text", order)
	}

	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	var persistedReasoning string
	for _, msg := range detail.Messages {
		for _, part := range msg.Payload.Content {
			if r, ok := part.(*llm.ReasoningPart); ok {
				persistedReasoning += r.Text
			}
		}
	}
	if persistedReasoning != "First, analyze the bug." {
		t.Fatalf("persisted reasoning = %q, want %q", persistedReasoning, "First, analyze the bug.")
	}
}

func TestPromptStreamsOpenAIResponsesReasoningSummaryEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		reasoningItem := map[string]any{
			"id":                "rs_1",
			"type":              "reasoning",
			"status":            "completed",
			"encrypted_content": "enc_blob_1",
			"summary": []map[string]any{
				{"type": "summary_text", "text": "Step one."},
			},
		}
		msgItem := map[string]any{
			"id":     "msg_1",
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{
				{"type": "output_text", "text": "All done.", "annotations": []any{}},
			},
		}
		events := []map[string]any{
			{
				"type":            "response.created",
				"sequence_number": 0,
				"response": map[string]any{
					"id": "resp_1", "model": "o4-mini", "status": "in_progress", "output": []any{},
				},
			},
			{
				"type":            "response.output_item.added",
				"sequence_number": 1,
				"output_index":    0,
				"item":            map[string]any{"id": "rs_1", "type": "reasoning", "summary": []any{}},
			},
			{
				"type":            "response.reasoning_summary_text.delta",
				"sequence_number": 2,
				"item_id":         "rs_1",
				"output_index":    0,
				"summary_index":   0,
				"delta":           "Step ",
			},
			{
				"type":            "response.reasoning_summary_text.delta",
				"sequence_number": 3,
				"item_id":         "rs_1",
				"output_index":    0,
				"summary_index":   0,
				"delta":           "one.",
			},
			{
				"type":            "response.output_item.done",
				"sequence_number": 4,
				"output_index":    0,
				"item":            reasoningItem,
			},
			{
				"type":            "response.output_item.added",
				"sequence_number": 5,
				"output_index":    1,
				"item":            map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "content": []any{}},
			},
			{
				"type":            "response.content_part.added",
				"sequence_number": 6,
				"item_id":         "msg_1",
				"output_index":    1,
				"content_index":   0,
				"part":            map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
			},
			{
				"type":            "response.output_text.delta",
				"sequence_number": 7,
				"item_id":         "msg_1",
				"output_index":    1,
				"content_index":   0,
				"delta":           "All done.",
			},
			{
				"type":            "response.output_item.done",
				"sequence_number": 8,
				"output_index":    1,
				"item":            msgItem,
			},
			{
				"type":            "response.completed",
				"sequence_number": 9,
				"response": map[string]any{
					"id":     "resp_1",
					"model":  "o4-mini",
					"status": "completed",
					"output": []any{reasoningItem, msgItem},
					"usage": map[string]any{
						"input_tokens":          10,
						"output_tokens":         12,
						"total_tokens":          22,
						"output_tokens_details": map[string]any{"reasoning_tokens": 5},
					},
				},
			},
		}
		for _, ev := range events {
			raw, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	h := newHarness(t, func() llm.Model {
		model, err := openai.New(context.Background(), openai.Config{
			Model:   "o4-mini",
			APIKey:  "test-key",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("openai.New: %v", err)
		}
		return model
	})
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	_, _ = h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "solve"}},
	})

	var (
		thought strings.Builder
		text    strings.Builder
		sawIdle bool
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			thought.WriteString(chunk)
		case "agent_message_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			text.WriteString(chunk)
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
			}
		}
	}

	if thought.String() != "Step one." {
		t.Fatalf("streamed thought = %q, want %q (must not duplicate)", thought.String(), "Step one.")
	}
	if text.String() != "All done." {
		t.Fatalf("streamed text = %q, want %q", text.String(), "All done.")
	}

	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	var foundReasoning *llm.ReasoningPart
	for _, msg := range detail.Messages {
		for _, part := range msg.Payload.Content {
			if r, ok := part.(*llm.ReasoningPart); ok {
				foundReasoning = r
			}
		}
	}
	if foundReasoning == nil {
		t.Fatal("expected persisted ReasoningPart")
	}
	if foundReasoning.Text != "" || len(foundReasoning.Summary) != 1 || foundReasoning.Summary[0] != "Step one." {
		t.Fatalf("persisted reasoning = %+v, want empty Text and Summary [Step one.]", foundReasoning)
	}
	var meta map[string]any
	if err := foundReasoning.Meta().Get("openai", &meta); err != nil {
		t.Fatalf("missing openai replay metadata: %v", err)
	}
	if meta["item_id"] != "rs_1" || meta["encrypted_content"] != "enc_blob_1" {
		t.Fatalf("openai replay metadata = %+v", meta)
	}
}

func TestPromptStreamsRefusalLiveEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"id":"chatcmpl-ref","object":"chat.completion.chunk","created":1,"model":"opencode-model","choices":[{"index":0,"delta":{"role":"assistant","refusal":"Cannot "},"finish_reason":null}]}`,
			`{"id":"chatcmpl-ref","object":"chat.completion.chunk","created":1,"model":"opencode-model","choices":[{"index":0,"delta":{"refusal":"comply."},"finish_reason":"content_filter"}]}`,
		}
		for _, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := newHarness(t, func() llm.Model {
		model, err := openai.NewChatCompletion(context.Background(), openai.ChatCompletionConfig{
			Model:   "opencode-model",
			APIKey:  "test-key",
			BaseURL: srv.URL,
		})
		if err != nil {
			t.Fatalf("openai.NewChatCompletion: %v", err)
		}
		return model
	})
	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	_, _ = h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "disallowed"}},
	})

	var (
		text       strings.Builder
		stopReason string
		sawIdle    bool
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_message_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			text.WriteString(chunk)
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
				stopReason, _ = update["stopReason"].(string)
			}
		}
	}

	if text.String() != "Cannot comply." {
		t.Fatalf("streamed refusal text = %q, want %q", text.String(), "Cannot comply.")
	}
	if stopReason != "refusal" {
		t.Fatalf("stopReason = %q, want refusal", stopReason)
	}

	detail, err := h.service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	var foundRefusal *llm.RefusalPart
	for _, msg := range detail.Messages {
		for _, part := range msg.Payload.Content {
			if ref, ok := part.(*llm.RefusalPart); ok {
				foundRefusal = ref
			}
		}
	}
	if foundRefusal == nil || foundRefusal.Text != "Cannot comply." {
		t.Fatalf("persisted refusal = %+v, want %q", foundRefusal, "Cannot comply.")
	}
}
