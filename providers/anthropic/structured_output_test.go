package anthropic

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/llm/llmtest"
)

func TestRequestJSONSchema(t *testing.T) {
	model := &Model{modelID: "claude-test", maxTokens: DefaultMaxTokens}
	schema := map[string]any{"type": "object", "additionalProperties": false}
	params, err := model.requestParams(&llm.Request{
		Messages:       []llm.Message{llm.UserMessage("hi")},
		ResponseFormat: &llm.ResponseFormat{Type: llm.ResponseFormatJSONSchema, Schema: schema},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}
	if got := decodeWireRequest(t, params)["output_config"]; !reflect.DeepEqual(got, want) {
		t.Errorf("output_config = %v, want %v", got, want)
	}
}

func TestJSONSchemaGenerateAndStream(t *testing.T) {
	const answer = `{"ok":true}`
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":             []any{"ok"},
		"additionalProperties": false,
	}
	want := map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}
	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream       bool           `json:"stream"`
			OutputConfig map[string]any `json:"output_config"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if !reflect.DeepEqual(body.OutputConfig, want) {
			t.Errorf("stream=%t: output_config = %v, want %v", body.Stream, body.OutputConfig, want)
		}
		if !body.Stream {
			writeJSON(t, w, messageFixture([]any{map[string]any{"type": "text", "text": answer}}, "end_turn"))
			return
		}
		writeSSE(t, w,
			messageStartEvent(),
			map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
			map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": answer}},
			map[string]any{"type": "content_block_stop", "index": 0},
			messageDeltaEvent("end_turn"),
			map[string]any{"type": "message_stop"},
		)
	})
	req := &llm.Request{
		Messages:       []llm.Message{llm.UserMessage("hi")},
		ResponseFormat: &llm.ResponseFormat{Type: llm.ResponseFormatJSONSchema, Name: "result", Schema: schema, Strict: true},
	}
	response, err := model.Generate(t.Context(), req)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := response.Message.Text(); got != answer {
		t.Errorf("Generate text = %q, want %q", got, answer)
	}
	stream, err := model.Stream(t.Context(), req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if got := llmtest.Collect(t, stream).Message.Text(); got != answer {
		t.Errorf("Stream text = %q, want %q", got, answer)
	}
}
