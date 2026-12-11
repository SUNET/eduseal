package metric

import (
	"context"
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
)

// Client is a wrapper for opentelemetry metric.
// Provider is nil when metrics are disabled.
type Client struct {
	Provider *sdkmetric.MeterProvider
	exporter *otlpmetricgrpc.Exporter
	log      *logger.Log
	metric.Meter
}

func (c *Client) newExporter(ctx context.Context, cfg *model.Cfg) error {
	exp, err := otlpmetricgrpc.New(ctx,
		otlpmetricgrpc.WithInsecure(),
		otlpmetricgrpc.WithEndpoint(cfg.Common.Metric.Addr),
		otlpmetricgrpc.WithTimeout(time.Duration(cfg.Common.Metric.Timeout)*time.Second),
	)
	if err != nil {
		return err
	}
	c.exporter = exp

	return nil
}

func (c *Client) newProvider(serviceName string) {
	if c.exporter == nil {
		panic("exporter is nil")
	}

	c.Provider = sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(c.exporter),
		),
	)
	sdkmetric.WithResource(resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(serviceName),
	))

	otel.SetMeterProvider(c.Provider)
}

// New returns a meter that exports to common.metric, or one that records nothing when common.metric is disabled.
func New(ctx context.Context, cfg *model.Cfg, serviceName string, log *logger.Log) (*Client, error) {
	m := &Client{
		log: log.New("metric"),
	}

	if !cfg.Common.Metric.Enabled {
		m.Meter = noop.NewMeterProvider().Meter(serviceName)
		m.log.Info("Metrics are disabled")

		return m, nil
	}

	// Exporter
	err := m.newExporter(ctx, cfg)
	if err != nil {
		return nil, err
	}

	// Provider
	m.newProvider(serviceName)

	m.Meter = otel.Meter(serviceName)

	m.log.Info("Started")

	return m, nil
}

func NewForTesting(ctx context.Context, serviceName string) (*Client, error) {
	c := &Client{}

	// Provider
	c.Provider = sdkmetric.NewMeterProvider()

	c.Meter = otel.Meter(serviceName)

	return c, nil
}
