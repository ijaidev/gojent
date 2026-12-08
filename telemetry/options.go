// Package telemetry provides OpenTelemetry tracing and metrics instrumentation
// for Gojent agents and session stores using OTel GenAI semantic conventions.
package telemetry

import (
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
)

// DefaultMaxContentBytes is the default maximum byte length for captured
// prompt, completion, and tool payload attributes when content capture is
// enabled.
const DefaultMaxContentBytes = 4096

const instrumentationName = "github.com/ijaidev/gojent/telemetry"

type config struct {
	tracerProvider         trace.TracerProvider
	meterProvider          metric.MeterProvider
	captureContent         bool
	maxContentBytes        int
	instrumentationVersion string
}

// Option configures a Tracer or wrapped session.Store.
type Option func(*config)

// WithTracerProvider sets the OpenTelemetry TracerProvider used to create
// spans. A nil or unset provider defaults to otel.GetTracerProvider().
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) {
		c.tracerProvider = tp
	}
}

// WithMeterProvider sets the OpenTelemetry MeterProvider used to record
// metrics. A nil or unset provider defaults to otel.GetMeterProvider().
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(c *config) {
		c.meterProvider = mp
	}
}

// WithCaptureContent controls whether prompt, instruction, completion,
// reasoning, tool argument, and tool result text are attached to spans.
// Content capture defaults to false (fail-closed).
func WithCaptureContent(capture bool) Option {
	return func(c *config) {
		c.captureContent = capture
	}
}

// WithMaxContentBytes bounds the byte length of captured content attributes.
// Values <= 0 fall back to DefaultMaxContentBytes.
func WithMaxContentBytes(n int) Option {
	return func(c *config) {
		c.maxContentBytes = n
	}
}

// WithInstrumentationVersion sets the instrumentation scope version reported
// to the OpenTelemetry TracerProvider and MeterProvider.
func WithInstrumentationVersion(version string) Option {
	return func(c *config) {
		c.instrumentationVersion = version
	}
}

func resolveConfig(opts ...Option) config {
	cfg := config{
		maxContentBytes: DefaultMaxContentBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.tracerProvider == nil {
		cfg.tracerProvider = otel.GetTracerProvider()
	}
	if cfg.meterProvider == nil {
		cfg.meterProvider = otel.GetMeterProvider()
	}
	if cfg.maxContentBytes <= 0 {
		cfg.maxContentBytes = DefaultMaxContentBytes
	}
	return cfg
}

func newTraceTracer(cfg config) trace.Tracer {
	tracerOpts := []trace.TracerOption{
		trace.WithSchemaURL(semconv.SchemaURL),
	}
	if cfg.instrumentationVersion != "" {
		tracerOpts = append(tracerOpts, trace.WithInstrumentationVersion(cfg.instrumentationVersion))
	}
	return cfg.tracerProvider.Tracer(instrumentationName, tracerOpts...)
}

func newMeter(cfg config) metric.Meter {
	meterOpts := []metric.MeterOption{
		metric.WithSchemaURL(semconv.SchemaURL),
	}
	if cfg.instrumentationVersion != "" {
		meterOpts = append(meterOpts, metric.WithInstrumentationVersion(cfg.instrumentationVersion))
	}
	return cfg.meterProvider.Meter(instrumentationName, meterOpts...)
}
