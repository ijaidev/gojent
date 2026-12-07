package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
	"github.com/ijaidev/gojent/codjent/internal/provider"
	"github.com/ijaidev/gojent/codjent/internal/store/sqlite"
	"github.com/ijaidev/gojent/core/llm"
	openai "github.com/ijaidev/gojent/providers/openai"
)

func TestPromptStreamsChatCompletionsReasoningEndToEnd(t *testing.T) {
	firstThoughtObserved := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-firstThoughtObserved:
		default:
			close(firstThoughtObserved)
		}
	})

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
		for i, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			if flusher != nil {
				flusher.Flush()
			}
			if i == 0 {
				// Hold the provider stream open until ACP delivers the first
				// reasoning chunk live to the client.
				select {
				case <-firstThoughtObserved:
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
					return
				}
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
		order            []string
		thought          strings.Builder
		text             strings.Builder
		sawIdle          bool
		releasedFirstMid bool
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			thought.WriteString(chunk)
			order = append(order, "thought")
			if !releasedFirstMid && chunk == "First, " {
				releasedFirstMid = true
				close(firstThoughtObserved)
			}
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
	if !releasedFirstMid {
		t.Fatal("first reasoning chunk was not observed live before stream completion")
	}

	if thought.String() != "First, analyze the bug." {
		t.Fatalf("streamed thought = %q, want %q", thought.String(), "First, analyze the bug.")
	}
	if text.String() != "Fixed it." {
		t.Fatalf("streamed text = %q, want %q", text.String(), "Fixed it.")
	}
	wantOrder := []string{"thought", "thought", "text", "text"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("update order = %v, want %v", order, wantOrder)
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
	firstSummaryObserved := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-firstSummaryObserved:
		default:
			close(firstSummaryObserved)
		}
	})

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
		for i, ev := range events {
			raw, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
			if flusher != nil {
				flusher.Flush()
			}
			if i == 2 {
				// Hold the provider stream open after the first summary delta
				// until ACP delivers it live to the client.
				select {
				case <-firstSummaryObserved:
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
					return
				}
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
		thought          strings.Builder
		text             strings.Builder
		sawIdle          bool
		releasedFirstMid bool
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			thought.WriteString(chunk)
			if !releasedFirstMid && chunk == "Step " {
				releasedFirstMid = true
				close(firstSummaryObserved)
			}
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
	if !releasedFirstMid {
		t.Fatal("first summary chunk was not observed live before stream completion")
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
	firstRefusalObserved := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-firstRefusalObserved:
		default:
			close(firstRefusalObserved)
		}
	})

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
		for i, chunk := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			if flusher != nil {
				flusher.Flush()
			}
			if i == 0 {
				// Hold the provider stream open until ACP delivers the first
				// refusal chunk live to the client.
				select {
				case <-firstRefusalObserved:
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
					return
				}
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
		text             strings.Builder
		stopReason       string
		sawIdle          bool
		releasedFirstMid bool
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_message_chunk":
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			text.WriteString(chunk)
			if !releasedFirstMid && chunk == "Cannot " {
				releasedFirstMid = true
				close(firstRefusalObserved)
			}
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
				stopReason, _ = update["stopReason"].(string)
			}
		}
	}
	if !releasedFirstMid {
		t.Fatal("first refusal chunk was not observed live before stream completion")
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

func TestPromptReplacesThoughtWhenFinalSummaryDiffersFromStreamedText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		reasoningItem := map[string]any{
			"id":                "rs_replace",
			"type":              "reasoning",
			"status":            "completed",
			"encrypted_content": "enc_blob_replace",
			"summary": []map[string]any{
				{"type": "summary_text", "text": "Concise final summary."},
			},
		}
		msgItem := map[string]any{
			"id":     "msg_replace",
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{
				{"type": "output_text", "text": "Done.", "annotations": []any{}},
			},
		}
		events := []map[string]any{
			{
				"type":            "response.created",
				"sequence_number": 0,
				"response":        map[string]any{"id": "resp_r", "model": "o4-mini", "status": "in_progress", "output": []any{}},
			},
			{
				"type":            "response.output_item.added",
				"sequence_number": 1,
				"output_index":    0,
				"item":            map[string]any{"id": "rs_replace", "type": "reasoning", "summary": []any{}},
			},
			{
				"type":            "response.reasoning_text.delta",
				"sequence_number": 2,
				"item_id":         "rs_replace",
				"output_index":    0,
				"delta":           "Long raw chain of thought.",
			},
			{
				"type":            "response.output_item.done",
				"sequence_number": 3,
				"output_index":    0,
				"item":            reasoningItem,
			},
			{
				"type":            "response.output_item.added",
				"sequence_number": 4,
				"output_index":    1,
				"item":            map[string]any{"id": "msg_replace", "type": "message", "role": "assistant", "content": []any{}},
			},
			{
				"type":            "response.output_text.delta",
				"sequence_number": 5,
				"item_id":         "msg_replace",
				"output_index":    1,
				"content_index":   0,
				"delta":           "Done.",
			},
			{
				"type":            "response.output_item.done",
				"sequence_number": 6,
				"output_index":    1,
				"item":            msgItem,
			},
			{
				"type":            "response.completed",
				"sequence_number": 7,
				"response": map[string]any{
					"id": "resp_r", "model": "o4-mini", "status": "completed",
					"output": []any{reasoningItem, msgItem},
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
		"prompt":    []any{map[string]any{"type": "text", "text": "think"}},
	})

	var (
		thought      strings.Builder
		preResetText strings.Builder
		sawReset     bool
		sawIdle      bool
		preResetID   string
		resetID      string
		postResetID  string
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought":
			content, ok := update["content"].([]any)
			if !ok || len(content) != 0 {
				t.Fatalf("agent_thought reset content = %#v, want empty array", update["content"])
			}
			sawReset = true
			resetID, _ = update["messageId"].(string)
			thought.Reset()
		case "agent_thought_chunk":
			id, _ := update["messageId"].(string)
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			if !sawReset {
				preResetID = id
				preResetText.WriteString(chunk)
			} else {
				postResetID = id
			}
			thought.WriteString(chunk)
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
			}
		}
	}

	if preResetText.String() != "Long raw chain of thought." {
		t.Fatalf("provisional thought before reset = %q, want %q", preResetText.String(), "Long raw chain of thought.")
	}
	if !sawReset {
		t.Fatal("expected agent_thought reset before replacement summary chunk")
	}
	if resetID == "" || preResetID != resetID || postResetID != resetID {
		t.Fatalf("messageIds pre=%q reset=%q post=%q, want all equal and non-empty", preResetID, resetID, postResetID)
	}
	if thought.String() != "Concise final summary." {
		t.Fatalf("final displayed thought = %q, want %q", thought.String(), "Concise final summary.")
	}
}

func TestStreamTextReducerPreservesSiblingPartsOnReplace(t *testing.T) {
	var r streamTextReducer

	if got, reset := r.apply(1, 0, "First thought. ", false); got != "First thought. " || reset {
		t.Fatalf("part 0 initial = (%q, %v), want (%q, false)", got, reset, "First thought. ")
	}
	if got, reset := r.apply(1, 1, "Draft.", false); got != "Draft." || reset {
		t.Fatalf("part 1 initial = (%q, %v), want (%q, false)", got, reset, "Draft.")
	}
	if got, reset := r.apply(1, 1, "Final.", true); got != "First thought. Final." || !reset {
		t.Fatalf("part 1 replace = (%q, %v), want (%q, true)", got, reset, "First thought. Final.")
	}
	if got, reset := r.apply(1, 0, "First thought (edited). ", true); got != "First thought (edited). Final." || !reset {
		t.Fatalf("part 0 replace = (%q, %v), want (%q, true)", got, reset, "First thought (edited). Final.")
	}
}

func TestPromptReplacesTextAndMultiPartThoughtEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		reasoning0 := map[string]any{
			"id":                "rs_0",
			"type":              "reasoning",
			"status":            "completed",
			"encrypted_content": "enc_0",
			"summary":           []map[string]any{{"type": "summary_text", "text": "Part one. "}},
		}
		reasoning1 := map[string]any{
			"id":                "rs_1",
			"type":              "reasoning",
			"status":            "completed",
			"encrypted_content": "enc_1",
			"summary":           []map[string]any{{"type": "summary_text", "text": "Part two final."}},
		}
		msgItem := map[string]any{
			"id":     "msg_ref",
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{
				{"type": "refusal", "refusal": "Authoritative refusal."},
			},
		}
		events := []map[string]any{
			{"type": "response.created", "sequence_number": 0, "response": map[string]any{"id": "resp_m", "model": "o4-mini", "status": "in_progress", "output": []any{}}},
			{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": map[string]any{"id": "rs_0", "type": "reasoning", "summary": []any{}}},
			{"type": "response.reasoning_summary_text.delta", "sequence_number": 2, "item_id": "rs_0", "output_index": 0, "summary_index": 0, "delta": "Part one. "},
			{"type": "response.output_item.done", "sequence_number": 3, "output_index": 0, "item": reasoning0},
			{"type": "response.output_item.added", "sequence_number": 4, "output_index": 1, "item": map[string]any{"id": "rs_1", "type": "reasoning", "summary": []any{}}},
			{"type": "response.reasoning_text.delta", "sequence_number": 5, "item_id": "rs_1", "output_index": 1, "delta": "Provisional raw part two."},
			{"type": "response.output_item.done", "sequence_number": 6, "output_index": 1, "item": reasoning1},
			{"type": "response.output_item.added", "sequence_number": 7, "output_index": 2, "item": map[string]any{"id": "msg_ref", "type": "message", "role": "assistant", "content": []any{}}},
			{"type": "response.content_part.added", "sequence_number": 8, "item_id": "msg_ref", "output_index": 2, "content_index": 0, "part": map[string]any{"type": "refusal", "refusal": ""}},
			{"type": "response.refusal.delta", "sequence_number": 9, "item_id": "msg_ref", "output_index": 2, "content_index": 0, "delta": "Draft refusal."},
			{"type": "response.refusal.done", "sequence_number": 10, "item_id": "msg_ref", "output_index": 2, "content_index": 0, "refusal": "Authoritative refusal."},
			{"type": "response.content_part.done", "sequence_number": 11, "item_id": "msg_ref", "output_index": 2, "content_index": 0, "part": map[string]any{"type": "refusal", "refusal": "Authoritative refusal."}},
			{"type": "response.output_item.done", "sequence_number": 12, "output_index": 2, "item": msgItem},
			{"type": "response.completed", "sequence_number": 13, "response": map[string]any{"id": "resp_m", "model": "o4-mini", "status": "completed", "output": []any{reasoning0, reasoning1, msgItem}}},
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
		"prompt":    []any{map[string]any{"type": "text", "text": "test multi-part replace"}},
	})

	var (
		thought         strings.Builder
		preThoughtText  strings.Builder
		message         strings.Builder
		preMessageText  strings.Builder
		sawThoughtReset bool
		sawMessageReset bool
		sawIdle         bool
		preThoughtID    string
		thoughtResetID  string
		postThoughtID   string
		preMessageID    string
		messageResetID  string
		postMessageID   string
	)
	for !sawIdle {
		update := h.nextUpdate("")
		switch update["sessionUpdate"] {
		case "agent_thought":
			content, ok := update["content"].([]any)
			if !ok || len(content) != 0 {
				t.Fatalf("agent_thought reset content = %#v, want empty array", update["content"])
			}
			sawThoughtReset = true
			thoughtResetID, _ = update["messageId"].(string)
			thought.Reset()
		case "agent_thought_chunk":
			id, _ := update["messageId"].(string)
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			if !sawThoughtReset {
				preThoughtID = id
				preThoughtText.WriteString(chunk)
			} else {
				postThoughtID = id
			}
			thought.WriteString(chunk)
		case "agent_message":
			content, ok := update["content"].([]any)
			if !ok || len(content) != 0 {
				t.Fatalf("agent_message reset content = %#v, want empty array", update["content"])
			}
			sawMessageReset = true
			messageResetID, _ = update["messageId"].(string)
			message.Reset()
		case "agent_message_chunk":
			id, _ := update["messageId"].(string)
			content, _ := update["content"].(map[string]any)
			chunk, _ := content["text"].(string)
			if !sawMessageReset {
				preMessageID = id
				preMessageText.WriteString(chunk)
			} else {
				postMessageID = id
			}
			message.WriteString(chunk)
		case "state_update":
			if update["state"] == "idle" {
				sawIdle = true
			}
		}
	}

	if preThoughtText.String() != "Part one. Provisional raw part two." {
		t.Fatalf("provisional thought before reset = %q, want %q", preThoughtText.String(), "Part one. Provisional raw part two.")
	}
	if !sawThoughtReset {
		t.Fatal("expected agent_thought reset when second reasoning item replaced provisional text")
	}
	if thoughtResetID == "" || preThoughtID != thoughtResetID || postThoughtID != thoughtResetID {
		t.Fatalf("thought messageIds pre=%q reset=%q post=%q, want all equal and non-empty", preThoughtID, thoughtResetID, postThoughtID)
	}
	if thought.String() != "Part one. Part two final." {
		t.Fatalf("displayed thought = %q, want %q", thought.String(), "Part one. Part two final.")
	}
	if preMessageText.String() != "Draft refusal." {
		t.Fatalf("provisional message before reset = %q, want %q", preMessageText.String(), "Draft refusal.")
	}
	if !sawMessageReset {
		t.Fatal("expected agent_message reset when refusal.done replaced provisional refusal")
	}
	if messageResetID == "" || preMessageID != messageResetID || postMessageID != messageResetID {
		t.Fatalf("message messageIds pre=%q reset=%q post=%q, want all equal and non-empty", preMessageID, messageResetID, postMessageID)
	}
	if message.String() != "Authoritative refusal." {
		t.Fatalf("displayed message = %q, want %q", message.String(), "Authoritative refusal.")
	}
}

func TestPromptDetectsEvictedEventGapOnSlowSubscriber(t *testing.T) {
	// Block the ACP writer on the first chunk while the run emits >22,000
	// deltas (exceeding both maxSubscriberBuffer=1024 and maxEventLog=20000),
	// guaranteeing earlier events are evicted before reconnect. streamRun must
	// detect the sequence gap and fail with an overflow error rather than
	// silently completing with missing output.
	const totalDeltas = 22_000
	firstDeltaGate := make(chan struct{})
	firstBlocked := make(chan struct{})
	releaseWriter := make(chan struct{})
	probeReady := make(chan struct{})
	reachedEnd := make(chan struct{})
	holdBeforeEnd := make(chan struct{})

	store, err := sqlite.New(context.Background(), filepath.Join(t.TempDir(), "codjent.db"))
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	registry, err := provider.NewRegistry(&testProvider{
		info: provider.Info{
			ID:           "mock",
			Name:         "Mock",
			DefaultModel: "mock-1",
			Models:       []provider.ModelInfo{{ID: "mock-1", Name: "Mock One"}},
		},
		newModel: func() llm.Model {
			return &gatedDeltaModel{
				totalDeltas:    totalDeltas,
				firstDeltaGate: firstDeltaGate,
				probeReady:     probeReady,
				reachedEnd:     reachedEnd,
				holdBeforeEnd:  holdBeforeEnd,
			}
		},
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	service, err := app.New(app.Config{
		Store:             store,
		Models:            registry,
		Workspace:         t.TempDir(),
		DefaultProvider:   "mock",
		DefaultModel:      "mock-1",
		DefaultAccessMode: app.AccessFull,
		MaxSteps:          10,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}

	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	writer := &slowChunkWriter{
		inner:   outWriter,
		blocked: firstBlocked,
		release: releaseWriter,
	}
	logs := &lockedBuffer{}
	server, err := New(service, inReader, writer, WithLogger(log.New(logs, "", 0)))
	if err != nil {
		t.Fatalf("acp.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{
		t:        t,
		service:  service,
		server:   server,
		in:       inWriter,
		out:      outWriter,
		done:     make(chan error, 1),
		readErr:  make(chan error, 1),
		messages: make(chan map[string]any, 4096),
		logs:     logs,
	}
	go func() {
		h.done <- server.Serve(ctx)
		cancel()
	}()
	reader := bufio.NewReader(outReader)
	go func() {
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				var message map[string]any
				if unmarshalErr := json.Unmarshal(line, &message); unmarshalErr != nil {
					h.readErr <- fmt.Errorf("non-JSON stdout frame %q: %w", line, unmarshalErr)
					return
				}
				h.messages <- message
			}
			if readErr != nil {
				h.readErr <- readErr
				return
			}
		}
	}()
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{firstDeltaGate, probeReady, holdBeforeEnd, releaseWriter} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
		if err := h.stop(); err != nil {
			t.Errorf("harness.stop: %v", err)
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := service.Close(closeCtx); err != nil {
			t.Errorf("service.Close: %v", err)
		}
	})

	initializeHarness(t, h)
	sessionID := createSession(t, h, 2, t.TempDir(), nil)

	resp, _ := h.call(3, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "evict"}},
	})
	_ = resultOf(t, resp)

	// Open the first-delta gate only after session/prompt has returned its RPC
	// response so slowChunkWriter cannot block writeMu before h.call finishes.
	close(firstDeltaGate)

	select {
	case <-firstBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slowChunkWriter to block")
	}

	detail, err := service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if detail.ActiveRun == nil {
		t.Fatal("expected active run while streamRun is blocked")
	}
	runID := detail.ActiveRun.ID

	// Release the model to emit all 22,000 deltas while streamRun is stalled,
	// keeping the app run active at holdBeforeEnd so we verify gap handling
	// cancels the underlying run instead of leaving it orphaned.
	close(probeReady)

	select {
	case <-reachedEnd:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for model to emit 22,000 deltas")
	}

	// Wait until the event bus ring buffer has actually evicted events beyond
	// the initial delta (bus maxEventLog=20000).
	evictDeadline := time.After(15 * time.Second)
	for {
		backlog, _, subCancel, subErr := service.Subscribe(runID, 0)
		if subErr != nil {
			t.Fatalf("Subscribe(eviction check): %v", subErr)
		}
		subCancel()
		if len(backlog) > 0 && backlog[0].ID > 5 {
			break
		}
		select {
		case <-evictDeadline:
			t.Fatalf("timed out waiting for event eviction (backlog len=%d)", len(backlog))
		case <-time.After(10 * time.Millisecond):
		}
	}

	close(releaseWriter)

	var (
		sawIdle    bool
		stopReason string
		errMsg     string
	)
	for !sawIdle {
		update := h.nextUpdate("")
		if update["sessionUpdate"] == "state_update" && update["state"] == "idle" {
			sawIdle = true
			stopReason, _ = update["stopReason"].(string)
			if errObj, ok := update["error"].(map[string]any); ok {
				errMsg, _ = errObj["message"].(string)
			}
		}
	}
	if stopReason != "error" {
		t.Fatalf("stopReason = %q, want error when events were evicted", stopReason)
	}
	if !strings.Contains(errMsg, "overflowed") {
		t.Fatalf("error message = %q, want overflow diagnostic", errMsg)
	}

	// Verify the active app run already reached terminal state and released
	// thread ownership before idle was reported.
	info, infoErr := service.GetRun(runID)
	if infoErr != nil {
		t.Fatalf("GetRun: %v", infoErr)
	}
	if info.Status != app.RunCanceled && info.Status != app.RunFailed {
		t.Fatalf("expected app run %s to be terminal before idle, got status=%s", runID, info.Status)
	}
	afterDetail, err := service.GetThread(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetThread after gap: %v", err)
	}
	if afterDetail.ActiveRun != nil {
		t.Fatalf("expected thread active run cleared before idle, got %+v", afterDetail.ActiveRun)
	}
}
