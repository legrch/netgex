package telemetry

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.21.0"
)

// setupMetrics configures metrics collection based on the provided configuration
func (s *Service) setupMetrics(ctx context.Context) error {
	cfg := s.config.Telemetry.Metrics

	if !cfg.Enabled {
		s.logger.Info("metrics collection is disabled")
		return nil
	}

	// Create resource with service information
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(s.config.ServiceName),
			semconv.ServiceVersion(s.config.ServiceVersion),
			attribute.String("environment", s.config.Environment),
		),
	)
	if err != nil {
		return fmt.Errorf("failed to create resource: %w", err)
	}

	switch cfg.Backend {
	case backendPrometheus:
		// The metrics server serves these collectors; nothing to set up here
		s.logger.Info("initialized Prometheus metrics", "path", cfg.Path)

		// We don't need a meter provider to clean up in this case
		return nil

	case backendOTLP:
		// Create OTLP metrics exporter
		opts := []otlpmetrichttp.Option{
			otlpmetrichttp.WithEndpoint(cfg.Endpoint),
		}

		if cfg.Insecure {
			opts = append(opts, otlpmetrichttp.WithInsecure())
		}

		exp, err := otlpmetrichttp.New(ctx, opts...)
		if err != nil {
			return fmt.Errorf("failed to create OTLP metric exporter: %w", err)
		}

		// Create MeterProvider
		mp := metric.NewMeterProvider(
			metric.WithReader(metric.NewPeriodicReader(exp)),
			metric.WithResource(res),
		)

		// The service stops it, from the moment it exists, whatever happens next
		s.meter = mp

		// Made global by PreRun once everything has succeeded
		s.afterPreRun(kindMeter, func() func() { return publishMeterProvider(mp) })
		s.logger.Info("initialized OTLP metrics exporter", "endpoint", cfg.Endpoint)

	case backendNone:
		s.logger.Info("metrics have no backend")
		return nil

	default:
		return fmt.Errorf("unsupported metrics backend: %s", cfg.Backend)
	}

	s.logger.Info("metrics initialized successfully", "backend", cfg.Backend)
	return nil
}
