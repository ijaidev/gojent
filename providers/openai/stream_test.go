package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/llm/llmtest"
	"github.com/openai/openai-go/responses"
)

// decodeStreamEvent decodes a fixture through the pinned SDK.
func decodeStreamEvent(t *testing.T, value map[string]any) responses.ResponseStreamEventUnion {
	t.Helper()
	encoded := mustJSON(t, value)
	var event responses.ResponseStreamEventUnion
	if err := json.Unmarshal(encoded, &event); err != nil {
		t.Fatalf("decode stream event: %v", err)
	}
	return event
}

func newTestStreamState(t *testing.T) (state *streamState, events chan llm.StreamEvent) {
	t.Helper()
	events = make(chan llm.StreamEvent, 64)
	return newStreamState(context.Background(), events, "gpt-test"), events
}

func applyStreamEvents(t *testing.T, state *streamState, values ...map[string]any) {
	t.Helper()
	for _, value := range values {
		if err := state.apply(decodeStreamEvent(t, value)); err != nil {
			t.Fatalf("apply %q: %v", value["type"], err)
		}
	}
}

func drainStreamEvents(events chan llm.StreamEvent) []llm.StreamEvent {
	var drained []llm.StreamEvent
	for {
		select {
		case event := <-events:
			drained = append(drained, event)
		default:
			return drained
		}
	}
}

func TestStreamEmitsCumulativeArgumentSnapshots(t *testing.T) {
	state, events := newTestStreamState(t)
	added := functionCallItem("fc_1", "call_1", "weather", "", "in_progress")
	final := functionCallItem("fc_1", "call_1", "weather", `{"city":"Tokyo"}`, "completed")
	response := responseFixture([]any{final}, "completed")

	applyStreamEvents(t, state,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		outputItemAddedEvent(1, 0, added),
		functionArgsDeltaEvent(2, 0, "fc_1", `{"city":`),
		functionArgsDeltaEvent(3, 0, "fc_1", `"Tokyo"}`),
		functionArgsDoneEvent(4, 0, "fc_1", `{"city":"Tokyo"}`),
		outputItemDoneEvent(5, 0, final),
		responseCompletedEvent(response),
	)
	if err := state.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}

	var fragments []string
	for _, event := range drainStreamEvents(events) {
		delta, ok := event.(llm.PartDelta)
		if !ok || delta.Call == nil || !delta.Replace {
			continue
		}
		if delta.Call.InputFragment != "" {
			fragments = append(fragments, delta.Call.InputFragment)
		}
	}
	if len(fragments) < 2 {
		t.Fatalf("fragments = %v, want at least two cumulative snapshots", fragments)
	}
	if fragments[0] != `{"city":` || fragments[1] != `{"city":"Tokyo"}` {
		t.Fatalf("fragments = %v", fragments)
	}
}

func TestStreamLiveReasoningSummaryDeltas(t *testing.T) {
	state, events := newTestStreamState(t)
	final := map[string]any{
		"id":     "rs_1",
		"type":   "reasoning",
		"status": "completed",
		"summary": []any{
			map[string]any{"type": "summary_text", "text": "part one"},
			map[string]any{"type": "summary_text", "text": "part two"},
		},
		"encrypted_content": "encrypted-1",
	}
	response := responseFixture([]any{final}, "completed")

	applyStreamEvents(t, state,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		outputItemAddedEvent(1, 0, reasoningItem("rs_1", "", "", "in_progress")),
		map[string]any{
			"type":            "response.reasoning_summary_part.added",
			"sequence_number": 2,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   0,
			"part":            map[string]any{"type": "summary_text", "text": ""},
		},
		map[string]any{
			"type":            "response.reasoning_summary_text.delta",
			"sequence_number": 3,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   0,
			"delta":           "part ",
		},
		map[string]any{
			"type":            "response.reasoning_summary_text.delta",
			"sequence_number": 4,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   0,
			"delta":           "one",
		},
		map[string]any{
			"type":            "response.reasoning_summary_text.done",
			"sequence_number": 5,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   0,
			"text":            "part one",
		},
		map[string]any{
			"type":            "response.reasoning_summary_part.done",
			"sequence_number": 6,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   0,
			"part":            map[string]any{"type": "summary_text", "text": "part one"},
		},
		map[string]any{
			"type":            "response.reasoning_summary_part.added",
			"sequence_number": 7,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   1,
			"part":            map[string]any{"type": "summary_text", "text": ""},
		},
		map[string]any{
			"type":            "response.reasoning_summary.delta",
			"sequence_number": 8,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   1,
			"delta":           "part two",
		},
		map[string]any{
			"type":            "response.reasoning_summary.done",
			"sequence_number": 9,
			"item_id":         "rs_1",
			"output_index":    0,
			"summary_index":   1,
			"text":            "part two",
		},
	)

	var liveDeltas []string
	for _, event := range drainStreamEvents(events) {
		switch value := event.(type) {
		case llm.PartStart:
			t.Fatalf("reasoning started before output_item.done: %+v", value)
		case llm.PartDelta:
			if value.Kind != llm.PartTypeReasoning || value.Replace {
				t.Fatalf("unexpected delta before done: %+v", value)
			}
			liveDeltas = append(liveDeltas, value.Text)
		}
	}
	if len(liveDeltas) != 3 || liveDeltas[0] != "part " || liveDeltas[1] != "one" || liveDeltas[2] != "\npart two" {
		t.Fatalf("live deltas = %q, want [\"part \" \"one\" \"\\npart two\"]", liveDeltas)
	}

	applyStreamEvents(t, state,
		outputItemDoneEvent(10, 0, final),
		responseCompletedEvent(response),
	)
	if err := state.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}

	doneEvents := drainStreamEvents(events)
	var sawReplaceClear, started, ended bool
	for _, event := range doneEvents {
		switch value := event.(type) {
		case llm.PartDelta:
			if value.Kind == llm.PartTypeReasoning && value.Replace && value.Text == "" && !started {
				sawReplaceClear = true
			}
		case llm.PartStart:
			if value.Index != 0 {
				t.Fatalf("reasoning index = %d", value.Index)
			}
			part, ok := value.Part.(*llm.ReasoningPart)
			if !ok || part.Text != "" || len(part.Summary) != 2 || part.Summary[0] != "part one" || part.Summary[1] != "part two" {
				t.Fatalf("part = %+v", value.Part)
			}
			started = true
		case llm.PartEnd:
			ended = true
		}
	}
	if !sawReplaceClear || !started || !ended {
		t.Fatalf("sawReplaceClear=%v started=%v ended=%v", sawReplaceClear, started, ended)
	}
}

func TestStreamLiveReasoningTextDeltasAndReplay(t *testing.T) {
	final := reasoningItem("rs_1", "concise summary", "encrypted-1", "completed")
	message := messageItem("msg_1", "final answer")
	response := responseFixture([]any{final, message}, "completed")

	model := newTestModel(t, responsesHandler(t, response,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		outputItemAddedEvent(1, 0, reasoningItem("rs_1", "", "", "in_progress")),
		map[string]any{
			"type":            "response.reasoning_text.delta",
			"sequence_number": 2,
			"item_id":         "rs_1",
			"output_index":    0,
			"content_index":   0,
			"delta":           "raw thought ",
		},
		map[string]any{
			"type":            "response.reasoning_text.delta",
			"sequence_number": 3,
			"item_id":         "rs_1",
			"output_index":    0,
			"content_index":   0,
			"delta":           "trace",
		},
		map[string]any{
			"type":            "response.reasoning_text.done",
			"sequence_number": 4,
			"item_id":         "rs_1",
			"output_index":    0,
			"content_index":   0,
			"text":            "raw thought trace",
		},
		outputItemDoneEvent(5, 0, final),
		outputItemAddedEvent(6, 1, messageItem("msg_1", "")),
		contentPartAddedEvent(7, 1, 0, "msg_1", ""),
		textDeltaEvent(8, 1, 0, "msg_1", "final answer"),
		textDoneEvent(9, 1, 0, "msg_1", "final answer"),
		contentPartDoneEvent(10, 1, 0, "msg_1", "final answer"),
		outputItemDoneEvent(11, 1, message),
		responseCompletedEvent(response),
	))

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	assembler := llm.NewAssembler(llm.RoleAssistant)
	var streamedRaw []string
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if delta, ok := event.(llm.PartDelta); ok && delta.Kind == llm.PartTypeReasoning && !delta.Replace {
			streamedRaw = append(streamedRaw, delta.Text)
		}
		if err := assembler.Apply(event); err != nil {
			t.Fatalf("Apply(%T): %v", event, err)
		}
	}
	if len(streamedRaw) != 2 || streamedRaw[0] != "raw thought " || streamedRaw[1] != "trace" {
		t.Fatalf("streamedRaw = %q", streamedRaw)
	}

	assembled, err := assembler.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	generated, err := model.Generate(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if len(assembled.Message.Content) != 2 {
		t.Fatalf("content = %+v", assembled.Message.Content)
	}
	reasoning, ok := assembled.Message.Content[0].(*llm.ReasoningPart)
	if !ok {
		t.Fatalf("part 0 = %T", assembled.Message.Content[0])
	}
	if reasoning.Text != "" {
		t.Fatalf("reasoning.Text = %q, want empty after Replace reset", reasoning.Text)
	}
	if len(reasoning.Summary) != 1 || reasoning.Summary[0] != "concise summary" {
		t.Fatalf("reasoning.Summary = %v", reasoning.Summary)
	}
	state, err := stateOf(reasoning)
	if err != nil {
		t.Fatalf("stateOf: %v", err)
	}
	if state.ItemID != "rs_1" || state.EncryptedContent != "encrypted-1" || state.Status != "completed" {
		t.Fatalf("state = %+v", state)
	}

	// Verify replay succeeds through convertInput/inputReasoning and matches Generate.
	genReasoning := generated.Message.Content[0].(*llm.ReasoningPart)
	if genReasoning.Text != reasoning.Text || len(genReasoning.Summary) != len(reasoning.Summary) {
		t.Fatalf("generate vs stream reasoning mismatch: %+v vs %+v", genReasoning, reasoning)
	}
	items, err := convertInput([]llm.Message{
		llm.UserMessage("hi"),
		assembled.Message,
		llm.UserMessage("follow up"),
	})
	if err != nil {
		t.Fatalf("convertInput replay: %v", err)
	}
	if len(items) < 2 || items[1].OfReasoning == nil || items[1].OfReasoning.ID != "rs_1" {
		t.Fatalf("replayed items = %+v", items)
	}
}

func TestStreamBuffersHostedItemUntilDone(t *testing.T) {
	state, events := newTestStreamState(t)
	final := webSearchItem("ws_1", "go", "completed")
	response := responseFixture([]any{final}, "completed")

	applyStreamEvents(t, state,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		outputItemAddedEvent(1, 0, webSearchItem("ws_1", "", "in_progress")),
	)
	for _, event := range drainStreamEvents(events) {
		if _, ok := event.(llm.PartStart); ok {
			t.Fatalf("hosted item started before it finished: %T", event)
		}
	}

	applyStreamEvents(t, state,
		outputItemDoneEvent(2, 0, final),
		responseCompletedEvent(response),
	)
	if err := state.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}

	var call *llm.ToolCallPart
	for _, event := range drainStreamEvents(events) {
		if start, ok := event.(llm.PartStart); ok {
			part, ok := start.Part.(*llm.ToolCallPart)
			if ok {
				call = part
			}
		}
	}
	if call == nil {
		t.Fatal("hosted call was not emitted")
	}
	if call.EffectiveKind() != llm.ToolKindServer || call.Name != "web_search" {
		t.Fatalf("call = %+v", call.ToolCall)
	}
	stateOfCall, err := stateOf(call)
	if err != nil {
		t.Fatalf("stateOf: %v", err)
	}
	if len(stateOfCall.ServerItem) == 0 {
		t.Fatal("hosted item was not recorded")
	}
}

func TestStreamIncompleteResponse(t *testing.T) {
	message := messageItem("msg_1", "partial")
	incomplete := responseFixture([]any{message}, "incomplete")
	incomplete["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			outputItemAddedEvent(1, 0, messageItem("msg_1", "")),
			contentPartAddedEvent(2, 0, 0, "msg_1", ""),
			textDeltaEvent(3, 0, 0, "msg_1", "partial"),
			textDoneEvent(4, 0, 0, "msg_1", "partial"),
			contentPartDoneEvent(5, 0, 0, "msg_1", "partial"),
			outputItemDoneEvent(6, 0, message),
			map[string]any{
				"type":            "response.incomplete",
				"sequence_number": 7,
				"response":        incomplete,
			},
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	response := llmtest.Collect(t, stream)
	if response.Status != llm.MessageStatusIncomplete {
		t.Fatalf("status = %q", response.Status)
	}
	if response.FinishReason != llm.FinishReasonLength || response.RawFinishReason != "max_output_tokens" {
		t.Fatalf("finish = %q raw = %q", response.FinishReason, response.RawFinishReason)
	}
	if len(response.Message.Content) != 1 {
		t.Fatalf("content = %+v", response.Message.Content)
	}
	text, ok := response.Message.Content[0].(*llm.TextPart)
	if !ok || text.Text != "partial" {
		t.Fatalf("part = %+v", response.Message.Content[0])
	}
}

func TestStreamFailedResponse(t *testing.T) {
	failed := responseFixture([]any{}, "failed")
	failed["error"] = map[string]any{"code": "rate_limit_exceeded", "message": "busy"}

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			map[string]any{
				"type":            "response.failed",
				"sequence_number": 1,
				"response":        failed,
			},
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		_, err = stream.Recv()
		if err != nil {
			break
		}
	}
	var llmErr *llm.Error
	if !errors.As(err, &llmErr) {
		t.Fatalf("err = %v, want *llm.Error", err)
	}
	if llmErr.Kind != llm.KindRateLimit {
		t.Fatalf("kind = %q", llmErr.Kind)
	}
}

func TestStreamErrorEvent(t *testing.T) {
	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w, map[string]any{
			"type":            "error",
			"sequence_number": 0,
			"code":            "rate_limit_exceeded",
			"message":         "busy",
			"param":           "",
		})
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		_, err = stream.Recv()
		if err != nil {
			break
		}
	}
	var llmErr *llm.Error
	if !errors.As(err, &llmErr) {
		t.Fatalf("err = %v, want *llm.Error", err)
	}
	if llmErr.Kind != llm.KindRateLimit {
		t.Fatalf("kind = %q", llmErr.Kind)
	}
}

func TestStreamRejectsUnknownEvent(t *testing.T) {
	message := messageItem("msg_1", "hello")
	response := responseFixture([]any{message}, "completed")

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			map[string]any{
				"type":            "response.future.event",
				"sequence_number": 1,
				"detail":          "additive",
			},
			outputItemAddedEvent(2, 0, messageItem("msg_1", "")),
			contentPartAddedEvent(3, 0, 0, "msg_1", ""),
			textDeltaEvent(4, 0, 0, "msg_1", "hello"),
			textDoneEvent(5, 0, 0, "msg_1", "hello"),
			contentPartDoneEvent(6, 0, 0, "msg_1", "hello"),
			outputItemDoneEvent(7, 0, message),
			responseCompletedEvent(response),
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	assembler := llm.NewAssembler(llm.RoleAssistant)
	var providerEvents []llm.ProviderEvent
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if pe, ok := event.(llm.ProviderEvent); ok {
			providerEvents = append(providerEvents, pe)
		}
		if err := assembler.Apply(event); err != nil {
			t.Fatalf("Apply(%T): %v", event, err)
		}
	}

	if len(providerEvents) != 1 {
		t.Fatalf("providerEvents = %d, want 1", len(providerEvents))
	}
	if providerEvents[0].Provider != providerName {
		t.Fatalf("provider = %q, want %q", providerEvents[0].Provider, providerName)
	}
	var decoded map[string]any
	if err := json.Unmarshal(providerEvents[0].Raw, &decoded); err != nil {
		t.Fatalf("decode raw ProviderEvent: %v", err)
	}
	if decoded["type"] != "response.future.event" || decoded["detail"] != "additive" {
		t.Fatalf("decoded ProviderEvent = %+v", decoded)
	}

	assembled, err := assembler.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if assembled.Message.Text() != "hello" {
		t.Fatalf("text = %q, want hello", assembled.Message.Text())
	}

	// Audio output and malformed payloads must still fail closed.
	t.Run("missing or non-string event type fails closed", func(t *testing.T) {
		for name, badEvent := range map[string]map[string]any{
			"missing type":    {},
			"non-string type": {"type": 123, "sequence_number": 1},
		} {
			t.Run(name, func(t *testing.T) {
				err := streamErrorForEvents(t,
					responseCreatedEvent(responseFixture(nil, "in_progress")),
					badEvent,
					outputItemAddedEvent(2, 0, messageItem("msg_1", "")),
					contentPartAddedEvent(3, 0, 0, "msg_1", ""),
					textDeltaEvent(4, 0, 0, "msg_1", "hello"),
					outputItemDoneEvent(5, 0, message),
					responseCompletedEvent(response),
				)
				if !errors.Is(err, llm.ErrInvalidMessage) {
					t.Fatalf("%s: err = %v, want ErrInvalidMessage", name, err)
				}
			})
		}
	})

	t.Run("malformed reasoning delta fails closed", func(t *testing.T) {
		cases := []struct {
			name  string
			event map[string]any
		}{
			{
				name: "non-string text in summary delta object",
				event: map[string]any{
					"type":            "response.reasoning_summary.delta",
					"sequence_number": 2,
					"output_index":    0,
					"summary_index":   0,
					"delta":           map[string]any{"text": 123},
				},
			},
			{
				name: "object without text or summary",
				event: map[string]any{
					"type":            "response.reasoning_summary_text.delta",
					"sequence_number": 2,
					"output_index":    0,
					"summary_index":   0,
					"delta":           map[string]any{"other": "value"},
				},
			},
			{
				name: "numeric reasoning text delta",
				event: map[string]any{
					"type":            "response.reasoning_text.delta",
					"sequence_number": 2,
					"output_index":    0,
					"delta":           42,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := streamErrorForEvents(t,
					responseCreatedEvent(responseFixture(nil, "in_progress")),
					outputItemAddedEvent(1, 0, map[string]any{"id": "rs_1", "type": "reasoning", "summary": []any{}}),
					tc.event,
					responseCompletedEvent(response),
				)
				if !errors.Is(err, llm.ErrInvalidMessage) {
					t.Fatalf("%s: err = %v, want ErrInvalidMessage", tc.name, err)
				}
			})
		}
	})

	t.Run("audio output fails closed", func(t *testing.T) {
		for _, eventType := range []string{"response.audio.delta", "response.audio.future"} {
			err := streamErrorForEvents(t,
				responseCreatedEvent(responseFixture(nil, "in_progress")),
				map[string]any{"type": eventType, "sequence_number": 1, "delta": "AAAA"},
			)
			if !errors.Is(err, llm.ErrUnsupported) {
				t.Fatalf("%s: err = %v, want ErrUnsupported", eventType, err)
			}
		}
	})

	t.Run("malformed payload fails closed", func(t *testing.T) {
		model := newTestModel(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: response.created\ndata: {not valid json\n\n"))
		})
		stream, err := model.Stream(context.Background(), &llm.Request{
			Messages: []llm.Message{llm.UserMessage("hi")},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		defer func() { _ = stream.Close() }()
		for {
			_, err = stream.Recv()
			if errors.Is(err, io.EOF) {
				t.Fatal("malformed payload ended with EOF, want error")
			}
			if err != nil {
				return
			}
		}
	})
}

func TestStreamRejectsEventAfterTerminal(t *testing.T) {
	response := responseFixture([]any{messageItem("msg_1", "hello")}, "completed")
	err := streamErrorForEvents(t,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		responseCompletedEvent(response),
		textDeltaEvent(101, 0, 0, "msg_1", "late"),
	)
	if !errors.Is(err, llm.ErrInvalidMessage) {
		t.Fatalf("err = %v, want ErrInvalidMessage", err)
	}
}

func TestStreamRequiresTerminalResponse(t *testing.T) {
	err := streamErrorForEvents(t,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		outputItemAddedEvent(1, 0, messageItem("msg_1", "")),
		contentPartAddedEvent(2, 0, 0, "msg_1", ""),
		textDeltaEvent(3, 0, 0, "msg_1", "hello"),
	)
	if !errors.Is(err, llm.ErrInvalidMessage) {
		t.Fatalf("err = %v, want ErrInvalidMessage", err)
	}
}

func TestStreamRejectsEmptyResponse(t *testing.T) {
	empty := responseFixture([]any{}, "completed")
	err := streamErrorForEvents(t,
		responseCreatedEvent(responseFixture(nil, "in_progress")),
		responseCompletedEvent(empty),
	)
	if !errors.Is(err, llm.ErrInvalidMessage) {
		t.Fatalf("err = %v, want ErrInvalidMessage", err)
	}
}

func TestStreamReconcilesTerminalContent(t *testing.T) {
	final := messageItem("msg_1", "hello")
	response := responseFixture([]any{final}, "completed")

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			outputItemAddedEvent(1, 0, messageItem("msg_1", "")),
			contentPartAddedEvent(2, 0, 0, "msg_1", ""),
			textDeltaEvent(3, 0, 0, "msg_1", "hello"),
			responseCompletedEvent(response),
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	assembled := llmtest.Collect(t, stream)
	if assembled.FinishReason != llm.FinishReasonStop {
		t.Fatalf("finish = %q", assembled.FinishReason)
	}
	if len(assembled.Message.Content) != 1 {
		t.Fatalf("content = %+v", assembled.Message.Content)
	}
	text, ok := assembled.Message.Content[0].(*llm.TextPart)
	if !ok || text.Text != "hello" {
		t.Fatalf("part = %+v", assembled.Message.Content[0])
	}
}

func TestStreamReasoningFromTerminal(t *testing.T) {
	final := reasoningItem("rs_1", "summary", "encrypted-1", "completed")
	response := responseFixture([]any{final}, "completed")

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			outputItemAddedEvent(1, 0, reasoningItem("rs_1", "", "", "in_progress")),
			responseCompletedEvent(response),
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	assembled := llmtest.Collect(t, stream)
	if len(assembled.Message.Content) != 1 {
		t.Fatalf("content = %+v", assembled.Message.Content)
	}
	reasoning, ok := assembled.Message.Content[0].(*llm.ReasoningPart)
	if !ok || len(reasoning.Summary) != 1 || reasoning.Summary[0] != "summary" {
		t.Fatalf("part = %+v", assembled.Message.Content[0])
	}
	state, err := stateOf(reasoning)
	if err != nil {
		t.Fatalf("stateOf: %v", err)
	}
	if state.ItemID != "rs_1" || state.EncryptedContent != "encrypted-1" {
		t.Fatalf("state = %+v", state)
	}
}

func TestStreamReasoningTextPreservedWhenFinalSummaryEmpty(t *testing.T) {
	finalReasoning := map[string]any{
		"id":                "rs_empty_summary",
		"type":              "reasoning",
		"status":            "completed",
		"encrypted_content": "enc_keep_text",
		"summary":           []any{},
	}
	finalMessage := messageItem("msg_1", "done")
	response := responseFixture([]any{finalReasoning, finalMessage}, "completed")

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			outputItemAddedEvent(1, 0, map[string]any{"id": "rs_empty_summary", "type": "reasoning", "summary": []any{}}),
			map[string]any{
				"type":            "response.reasoning_text.delta",
				"sequence_number": 2,
				"output_index":    0,
				"delta":           "streamed raw thought",
			},
			outputItemDoneEvent(3, 0, finalReasoning),
			outputItemAddedEvent(4, 1, messageItem("msg_1", "")),
			contentPartAddedEvent(5, 1, 0, "msg_1", ""),
			textDeltaEvent(6, 1, 0, "msg_1", "done"),
			textDoneEvent(7, 1, 0, "msg_1", "done"),
			contentPartDoneEvent(8, 1, 0, "msg_1", "done"),
			outputItemDoneEvent(9, 1, finalMessage),
			responseCompletedEvent(response),
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	assembled := llmtest.Collect(t, stream)
	if len(assembled.Message.Content) != 2 {
		t.Fatalf("content = %+v, want 2 parts", assembled.Message.Content)
	}
	reasoning, ok := assembled.Message.Content[0].(*llm.ReasoningPart)
	if !ok {
		t.Fatalf("part 0 = %T, want *llm.ReasoningPart", assembled.Message.Content[0])
	}
	if reasoning.Text != "streamed raw thought" {
		t.Fatalf("reasoning.Text = %q, want %q", reasoning.Text, "streamed raw thought")
	}
	state, err := stateOf(reasoning)
	if err != nil {
		t.Fatalf("stateOf: %v", err)
	}
	if state.ItemID != "rs_empty_summary" || state.EncryptedContent != "enc_keep_text" {
		t.Fatalf("state = %+v", state)
	}
}

func TestStreamFunctionCallProviderStatus(t *testing.T) {
	final := functionCallItem("fc_1", "call_1", "lookup", `{}`, "completed")
	response := responseFixture([]any{final}, "completed")

	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w,
			responseCreatedEvent(responseFixture(nil, "in_progress")),
			outputItemAddedEvent(1, 0, functionCallItem("fc_1", "call_1", "lookup", "", "in_progress")),
			outputItemDoneEvent(2, 0, final),
			responseCompletedEvent(response),
		)
	})

	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	assembled := llmtest.Collect(t, stream)
	if len(assembled.Message.Content) != 1 {
		t.Fatalf("content = %+v", assembled.Message.Content)
	}
	call, ok := assembled.Message.Content[0].(*llm.ToolCallPart)
	if !ok {
		t.Fatalf("part = %T", assembled.Message.Content[0])
	}
	if call.Status != "" {
		t.Fatalf("canonical status = %q, want empty", call.Status)
	}
	state, err := stateOf(call)
	if err != nil {
		t.Fatalf("stateOf: %v", err)
	}
	if state.Status != "completed" {
		t.Fatalf("provider status = %q", state.Status)
	}
	if assembled.FinishReason != llm.FinishReasonTool {
		t.Fatalf("finish = %q", assembled.FinishReason)
	}
}

// streamErrorForEvents starts a streaming request that emits the events and
// returns the terminal streaming error.
func streamErrorForEvents(t *testing.T, events ...map[string]any) error {
	t.Helper()
	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(t, w, events...)
	})
	stream, err := model.Stream(context.Background(), &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		_, err = stream.Recv()
		if err != nil {
			return err
		}
	}
}
