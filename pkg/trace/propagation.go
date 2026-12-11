package trace

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// InjectHeader writes the trace context of ctx into header, for a message that another service handles.
// header must not be nil. It works on any header type that is a map of string to strings, for example nats.Header.
func InjectHeader(ctx context.Context, header map[string][]string) {
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(header))
}

// ExtractHeader returns ctx with the trace context that header carries. Spans started from it are children
// of the span that was active where the message was sent. A header without a trace context leaves ctx as it is.
func ExtractHeader(ctx context.Context, header map[string][]string) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(header))
}
