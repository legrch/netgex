package telemetry

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.21.0"
)

// setupTracing configures distributed tracing based on the provided configuration
func (s *Service) setupTracing(ctx context.Context) error {
	cfg := s.config.Telemetry.Tracing

	if !cfg.Enabled {
		s.logger.Info("tracing is disabled")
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

	var exporter sdktrace.SpanExporter

	// Configure based on backend type
	switch cfg.Backend {
	case backendOTLP, "jaeger": // Jaeger takes OTLP
		opts, err := traceExportOptions(cfg.Endpoint, cfg.Insecure)
		if err != nil {
			return err
		}
		exporter, err = otlptracehttp.New(ctx, opts...)
		if err != nil {
			return fmt.Errorf("failed to create OTLP trace exporter: %w", err)
		}
		s.logger.Info("initialized OTLP trace exporter", "backend", cfg.Backend, "endpoint", cfg.Endpoint)

	case backendNone:
		s.logger.Info("tracing has no backend")
		return nil

	default:
		return fmt.Errorf("unsupported tracing backend: %s", cfg.Backend)
	}

	// Create TracerProvider with the exporter
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter, batching(cfg.BatchSize, cfg.BatchTimeout)...),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.TraceIDRatioBased(cfg.SampleRate)),
	)

	// The service stops it, from the moment it exists, whatever happens next
	s.tracer = tp
	s.traces = tp

	// The global provider serves spans started with otel.Tracer. The spans of
	// this server's calls use tp itself, whatever the global one becomes.
	s.afterPreRun(kindTracer, func() func() { return publishTracerProvider(tp) })

	s.logger.Info("tracing initialized successfully",
		"backend", cfg.Backend,
		"sample_rate", cfg.SampleRate)

	return nil
}
