package trace

import (
	"context"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"time"

	jaegerPropagator "go.opentelemetry.io/contrib/propagators/jaeger"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Client is a wrapper for opentelemetry tracer.
// TP is nil when tracing is disabled.
type Client struct {
	TP *sdktrace.TracerProvider
	trace.Tracer
	log *logger.Log
}

// New returns a tracer that exports to common.tracing, or one that records nothing when common.tracing is disabled.
// The propagator is set in both cases, so a trace context that arrives is passed on either way.
func New(ctx context.Context, cfg *model.Cfg, serviceName string, log *logger.Log) (*Client, error) {
	otel.SetTextMapPropagator(jaegerPropagator.Jaeger{})

	if !cfg.Common.Tracing.Enabled {
		tracer := NewDisabled(log)
		tracer.log.Info("Tracing is disabled")

		return tracer, nil
	}

	exp, err := newExporter(ctx, cfg)
	if err != nil {
		return nil, err
	}

	tracer := &Client{
		TP:  newTraceProvider(exp, serviceName),
		log: log.New("trace"),
	}

	otel.SetTracerProvider(tracer.TP)

	tracer.Tracer = otel.Tracer("")

	return tracer, nil
}

// NewDisabled returns a tracer that records and exports nothing. Its spans still carry the trace context of
// the context they start from, so a trace that passes through is not cut.
func NewDisabled(log *logger.Log) *Client {
	return &Client{
		Tracer: noop.NewTracerProvider().Tracer(""),
		log:    log.New("trace"),
	}
}

// NewForTesting return a new tracer for testing purpose without exporting the trace
func NewForTesting(ctx context.Context, projectName string, log *logger.Log) (*Client, error) {
	exp, err := newStdOutExporter()
	if err != nil {
		return nil, err
	}

	tracer := &Client{
		TP:  newTraceProvider(exp, projectName),
		log: log,
	}

	otel.SetTracerProvider(tracer.TP)
	otel.SetTextMapPropagator(jaegerPropagator.Jaeger{})

	tracer.Tracer = otel.Tracer("")

	return tracer, nil
}

// Shutdown flushes and shuts down the tracer. It does nothing when tracing is disabled.
func (t *Client) Shutdown(ctx context.Context) error {
	if t.TP == nil {
		return nil
	}

	t.log.Info("Shutting down tracer")

	return t.TP.Shutdown(ctx)
}

func newStdOutExporter() (*stdouttrace.Exporter, error) {
	opts := stdouttrace.WithPrettyPrint()
	return stdouttrace.New(opts)

}

func newExporter(ctx context.Context, cfg *model.Cfg) (sdktrace.SpanExporter, error) {
	return otlptracegrpc.New(ctx,
		otlptracegrpc.WithEndpoint(cfg.Common.Tracing.Addr),
		otlptracegrpc.WithInsecure(),
		otlptracegrpc.WithTimeout(time.Duration(cfg.Common.Tracing.Timeout)*time.Second),
	)
}

func newTraceProvider(exp sdktrace.SpanExporter, serviceName string) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
		)),
	)
}
