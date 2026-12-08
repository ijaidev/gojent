package telemetry_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"github.com/ijaidev/gojent/core/session/sessiontest"
	"github.com/ijaidev/gojent/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
)

type failingStore struct {
	loadErr   error
	appendErr error
}

func (s failingStore) Load(context.Context, session.Session) ([]llm.Message, error) {
	return nil, s.loadErr
}

func (s failingStore) Append(context.Context, session.Session, ...llm.Message) error {
	return s.appendErr
}

func TestWrapStore_Nil(t *testing.T) {
	if got := telemetry.WrapStore(nil); got != nil {
		t.Fatalf("WrapStore(nil) = %v, want nil", got)
	}
}

// S8: WrapStore preserves 100% sessiontest.Run conformance.
func TestWrapStore_Conformance(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
	})

	sessiontest.Run(t, func(t *testing.T) session.Store {
		t.Helper()
		mem := session.NewMemory()
		t.Cleanup(func() { _ = mem.Close() })
		return telemetry.WrapStore(mem, telemetry.WithTracerProvider(tp))
	})
}

// S8: Load/Append spans nest under invoke_agent and record attributes and errors.
func TestWrapStore_SpansNestUnderInvokeAgentAndRecordErrors(t *testing.T) {
	t.Run("nested load and append spans", func(t *testing.T) {
		h := newTestHarness(t)
		mem := session.NewMemory()
		t.Cleanup(func() { _ = mem.Close() })
		store := telemetry.WrapStore(mem, telemetry.WithTracerProvider(h.tp))

		a, err := agent.New(agent.Config{
			Name:   "session-agent",
			Model:  newSimpleModel("hello"),
			Store:  store,
			Tracer: h.tracer,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		if _, err := a.Generate(context.Background(), "hi", agent.WithSession("conv-99", "org-7")); err != nil {
			t.Fatalf("Generate: %v", err)
		}

		spans := h.recorder.Ended()
		runSpan, ok := findSpanByName(spans, "invoke_agent session-agent")
		if !ok {
			t.Fatal("missing invoke_agent span")
		}

		var loadSpans, appendSpans []sdktrace.ReadOnlySpan
		for _, sp := range spans {
			switch sp.Name() {
			case "gojent.session.load":
				loadSpans = append(loadSpans, sp)
			case "gojent.session.append":
				appendSpans = append(appendSpans, sp)
			}
		}
		if len(loadSpans) != 1 {
			t.Fatalf("gojent.session.load spans = %d, want 1", len(loadSpans))
		}
		if len(appendSpans) != 2 {
			t.Fatalf("gojent.session.append spans = %d, want 2 (input + assistant)", len(appendSpans))
		}

		for _, sp := range append(loadSpans, appendSpans...) {
			if sp.SpanKind() != trace.SpanKindInternal {
				t.Errorf("%s kind = %v, want Internal", sp.Name(), sp.SpanKind())
			}
			if sp.Parent().SpanID() != runSpan.SpanContext().SpanID() {
				t.Errorf("%s parent = %s, want run span %s", sp.Name(), sp.Parent().SpanID(), runSpan.SpanContext().SpanID())
			}
			attrs := attrMap(sp.Attributes())
			assertAttrString(t, attrs, semconv.GenAIConversationIDKey, "conv-99")
			assertAttrString(t, attrs, attribute.Key("gojent.session.resource_id"), "org-7")
			if _, ok := attrs[attribute.Key("gojent.session.message_count")]; !ok {
				t.Errorf("%s missing gojent.session.message_count", sp.Name())
			}
		}

		assertAttrInt(t, attrMap(loadSpans[0].Attributes()), attribute.Key("gojent.session.message_count"), 0)
		assertAttrInt(t, attrMap(appendSpans[0].Attributes()), attribute.Key("gojent.session.message_count"), 1)
		assertAttrInt(t, attrMap(appendSpans[1].Attributes()), attribute.Key("gojent.session.message_count"), 1)
	})

	t.Run("error recording on load and append", func(t *testing.T) {
		h := newTestHarness(t)
		errLoad := errors.New("load failed")
		errAppend := errors.New("append failed")
		store := telemetry.WrapStore(
			failingStore{loadErr: errLoad, appendErr: errAppend},
			telemetry.WithTracerProvider(h.tp),
		)

		sess := session.Session{ID: "conv-err"}
		if _, err := store.Load(context.Background(), sess); !errors.Is(err, errLoad) {
			t.Fatalf("Load err = %v, want %v", err, errLoad)
		}
		if err := store.Append(context.Background(), sess, llm.UserMessage("hi")); !errors.Is(err, errAppend) {
			t.Fatalf("Append err = %v, want %v", err, errAppend)
		}

		spans := h.recorder.Ended()
		loadSpan, ok := findSpanByName(spans, "gojent.session.load")
		if !ok {
			t.Fatal("missing gojent.session.load span")
		}
		appendSpan, ok := findSpanByName(spans, "gojent.session.append")
		if !ok {
			t.Fatal("missing gojent.session.append span")
		}

		for _, sp := range []sdktrace.ReadOnlySpan{loadSpan, appendSpan} {
			if sp.Status().Code != codes.Error {
				t.Errorf("%s status = %v, want Error", sp.Name(), sp.Status().Code)
			}
			if len(sp.Events()) == 0 {
				t.Errorf("%s expected recorded error event", sp.Name())
			}
			attrs := attrMap(sp.Attributes())
			if _, ok := attrs[semconv.ErrorTypeKey]; !ok {
				t.Errorf("%s missing error.type", sp.Name())
			}
			if _, exists := attrs[attribute.Key("gojent.session.resource_id")]; exists {
				t.Errorf("%s unexpectedly emitted gojent.session.resource_id when empty", sp.Name())
			}
		}
	})
}
