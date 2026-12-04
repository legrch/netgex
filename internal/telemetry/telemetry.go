package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/rpcmethod"
)

// Names of the backends the configuration can select.
const (
	backendPrometheus = "prometheus"
	backendOTLP       = "otlp"
)

// Service represents the telemetry service which handles tracing, metrics, logging, and profiling
type Service struct {
	logger *slog.Logger
	config *config.Config
	// registry receives this server's Prometheus collectors
	registry prometheus.Registerer
	// tracer is `otlp.TracerProvider`, `jaeger.Tracer`, or none
	tracer interface{ Shutdown(context.Context) error }
	// traces is the provider this server exports its own spans with; it records
	// nothing until tracing is set up
	traces trace.TracerProvider
	// meter is `otlp.MeterProvider`, or none
	meter interface{ Shutdown(context.Context) error }
	// profiler is `pyroscope.Profiler`, or none
	profiler interface{ Stop() error }
	// otelProvider is the unified OpenTelemetry provider if enabled
	otelProvider interface{ Shutdown(context.Context) error }
	// served is what call metrics may be labeled with; any other method is
	// recorded as rpcmethod.Unknown
	served rpcmethod.Set
}

// NewService creates a new telemetry service
func NewService(logger *slog.Logger, config *config.Config, registry prometheus.Registerer) *Service {
	return &Service{
		logger:   logger,
		config:   config,
		registry: registry,
		traces:   noop.NewTracerProvider(),
	}
}

// Expect tells the service which methods the gRPC server serves. Call metrics
// carry the name of a method only for these.
func (s *Service) Expect(services map[string]grpc.ServiceInfo) {
	s.served.Add(services)
}

// PreRun sets up telemetry before the server starts
func (s *Service) PreRun(ctx context.Context) (err error) {
	s.logger.Info("initializing telemetry services")

	// A failure part-way leaves the providers that did start running, with no
	// one to stop them: the server returns without calling Shutdown on a process
	// whose preparation failed. They are also the process-wide OpenTelemetry
	// providers by then, which must not stay pointing at what is about to stop.
	previous := saveGlobals()
	defer func() {
		if err == nil {
			return
		}
		previous.restore()
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.config.CloseTimeout)
		defer cancel()
		if shutdownErr := s.Shutdown(cleanup); shutdownErr != nil {
			err = errors.Join(err, shutdownErr)
		}
	}()

	// Initialize logging first for better diagnostics
	if err := s.setupLogging(ctx); err != nil {
		return fmt.Errorf("failed to set up logging: %w", err)
	}

	// Check if OpenTelemetry unified configuration is enabled
	if s.config.Telemetry.OTEL.Enabled {
		// If OTEL is enabled, use it as the primary provider
		if err := s.setupOTEL(ctx); err != nil {
			return fmt.Errorf("failed to set up OpenTelemetry: %w", err)
		}
	} else {
		// Otherwise, initialize separate components based on configuration
		// Legacy tracing setup
		if err := s.setupTracing(ctx); err != nil {
			return fmt.Errorf("failed to set up tracing: %w", err)
		}

		// Legacy metrics setup
		if err := s.setupMetrics(ctx); err != nil {
			return fmt.Errorf("failed to set up metrics: %w", err)
		}
	}

	// Profiling is always set up separately
	if err := s.setupProfiling(ctx); err != nil {
		return fmt.Errorf("failed to set up profiling: %w", err)
	}

	return nil
}

// Run is a no-op for telemetry service as it's passive
func (*Service) Run(ctx context.Context) error {
	// Telemetry Service doesn't need to run actively
	<-ctx.Done()
	return nil
}

// Shutdown gracefully terminates telemetry components
func (s *Service) Shutdown(ctx context.Context) error {
	s.logger.Info("shutting down telemetry services")

	var errs []error

	// Shutdown tracing
	if s.tracer != nil {
		if err := s.tracer.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("trace provider shutdown: %w", err))
		}
	}

	// Shutdown metrics
	if s.meter != nil {
		if err := s.meter.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("meter provider shutdown: %w", err))
		}
	}

	// Shutdown unified OTEL provider if exists
	if s.otelProvider != nil {
		if err := s.otelProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("OTEL provider shutdown: %w", err))
		}
	}

	// Shutdown profiler
	if s.profiler != nil {
		if err := s.profiler.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("profiler shutdown: %w", err))
		}
	}

	// One error is returned as it is; several are joined, so that errors.Is and
	// errors.As reach each of them
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return errors.Join(errs...)
	}
}

// globals are the process-wide OpenTelemetry settings that setting up telemetry
// replaces.
type globals struct {
	tracer      trace.TracerProvider
	meter       metric.MeterProvider
	propagators propagation.TextMapPropagator
}

func saveGlobals() globals {
	return globals{
		tracer:      otel.GetTracerProvider(),
		meter:       otel.GetMeterProvider(),
		propagators: otel.GetTextMapPropagator(),
	}
}

// restore puts the settings back. A provider that was never set is the SDK's
// delegating default, which forwards to the first real provider ever set, so
// after a failed setup it forwards to one that has been shut down: it records
// nothing, as before.
//
// Only what has changed is set again: the SDK refuses, and complains about, the
// default delegating provider being set to itself.
func (g globals) restore() {
	if !same(otel.GetTracerProvider(), g.tracer) {
		otel.SetTracerProvider(g.tracer)
	}
	if !same(otel.GetMeterProvider(), g.meter) {
		otel.SetMeterProvider(g.meter)
	}
	if !same(otel.GetTextMapPropagator(), g.propagators) {
		otel.SetTextMapPropagator(g.propagators)
	}
}

// same reports whether two values are equal, and false for a type that cannot
// be compared, which only costs a harmless second set.
func same(a, b any) (equal bool) {
	defer func() {
		if recover() != nil {
			equal = false
		}
	}()
	return a == b
}
