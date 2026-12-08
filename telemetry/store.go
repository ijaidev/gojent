package telemetry

import (
	"context"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
)

type tracedStore struct {
	store  session.Store
	tracer trace.Tracer
}

// WrapStore wraps store so Load and Append emit child spans named
// "gojent.session.load" and "gojent.session.append". It returns nil when store
// is nil.
func WrapStore(store session.Store, opts ...Option) session.Store {
	if store == nil {
		return nil
	}
	cfg := resolveConfig(opts...)
	return &tracedStore{
		store:  store,
		tracer: newTraceTracer(cfg),
	}
}

func (s *tracedStore) Load(ctx context.Context, sess session.Session) (messages []llm.Message, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spanCtx, span := s.tracer.Start(ctx, "gojent.session.load",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(sessionAttrs(sess)...),
	)
	defer span.End()

	messages, err = s.store.Load(spanCtx, sess)
	if err != nil {
		var errAttrs []attribute.KeyValue
		recordSpanError(span, err, &errAttrs)
		if len(errAttrs) > 0 {
			span.SetAttributes(errAttrs...)
		}
		return messages, err
	}
	span.SetAttributes(attribute.Int("gojent.session.message_count", len(messages)))
	return messages, nil
}

func (s *tracedStore) Append(ctx context.Context, sess session.Session, messages ...llm.Message) error {
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := append(sessionAttrs(sess), attribute.Int("gojent.session.message_count", len(messages)))
	spanCtx, span := s.tracer.Start(ctx, "gojent.session.append",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)
	defer span.End()

	if err := s.store.Append(spanCtx, sess, messages...); err != nil {
		var errAttrs []attribute.KeyValue
		recordSpanError(span, err, &errAttrs)
		if len(errAttrs) > 0 {
			span.SetAttributes(errAttrs...)
		}
		return err
	}
	return nil
}

func sessionAttrs(sess session.Session) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, 2)
	if sess.ID != "" {
		attrs = append(attrs, semconv.GenAIConversationID(sess.ID))
	}
	if sess.ResourceID != "" {
		attrs = append(attrs, attribute.String("gojent.session.resource_id", sess.ResourceID))
	}
	return attrs
}
