package trace

import (
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	jaegerPropagator "go.opentelemetry.io/contrib/propagators/jaeger"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

func TestNewDisabled(t *testing.T) {
	log := logger.NewSimple("test")

	t.Run("a disabled tracer needs no address and records nothing", func(t *testing.T) {
		cfg := &model.Cfg{} // common.tracing.enabled is false and has no address

		client, err := New(t.Context(), cfg, "test", log)
		require.NoError(t, err)

		assert.Nil(t, client.TP, "a disabled tracer has no provider that could export")

		_, span := client.Start(t.Context(), "span")
		assert.False(t, span.IsRecording())
		span.End()

		assert.NoError(t, client.Shutdown(t.Context()), "shutdown of a disabled tracer does nothing")
	})

	t.Run("spans of a disabled tracer keep the trace that they start from", func(t *testing.T) {
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		otel.SetTextMapPropagator(jaegerPropagator.Jaeger{})

		parentCtx, parent := provider.Tracer("test").Start(t.Context(), "parent")
		defer parent.End()

		ctx, span := NewDisabled(log).Start(parentCtx, "child")
		defer span.End()

		assert.Equal(t, parent.SpanContext().TraceID(), oteltrace.SpanContextFromContext(ctx).TraceID())
	})
}

func TestHeaderPropagation(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTextMapPropagator(jaegerPropagator.Jaeger{})

	ctx, span := provider.Tracer("test").Start(t.Context(), "sender")
	defer span.End()

	header := map[string][]string{"Nats-Msg-Id": {"tx-1"}}
	InjectHeader(ctx, header)

	assert.Equal(t, []string{"tx-1"}, header["Nats-Msg-Id"], "other headers are left alone")

	got := oteltrace.SpanContextFromContext(ExtractHeader(t.Context(), header))
	assert.Equal(t, span.SpanContext().TraceID(), got.TraceID())
	assert.Equal(t, span.SpanContext().SpanID(), got.SpanID())
	assert.True(t, got.IsRemote())

	t.Run("a header without trace context leaves the context as it is", func(t *testing.T) {
		out := ExtractHeader(t.Context(), map[string][]string{"Nats-Msg-Id": {"tx-1"}})

		assert.False(t, oteltrace.SpanContextFromContext(out).IsValid())
	})
}
