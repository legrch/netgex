package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/errjoin"
	"github.com/legrch/netgex/internal/rpcmethod"
)

// Names of the backends the configuration can select.
const (
	backendPrometheus = "prometheus"
	backendOTLP       = "otlp"
	backendGlobal     = "global"
)

// shutdownGrace is how long a provider gets to stop, flushing what it holds,
// when the context it would be given has ended already. It is shorter than the
// allowance the server gives a Shutdown beyond its close timeout, so that a
// provider whose turn comes after the deadline has passed still fits in it.
const shutdownGrace = time.Second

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
	// mu guards publish and released
	mu sync.Mutex
	// publish are the changes to the process-wide OpenTelemetry state that
	// PreRun prepares and Publish makes; each returns the function that retires it
	publish []func() (retire func())
	// retire are those functions, once Publish has made the changes
	retire []func()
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
	// whose preparation failed. Nothing has been published to the process-wide
	// OpenTelemetry state by then: that happens in Publish, once the whole server
	// is up, so there is nothing to take back, and a failure cannot overwrite what
	// another server installed in the meantime.
	defer func() {
		if err == nil {
			return
		}
		s.publish = nil
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.config.CloseTimeout)
		defer cancel()
		if shutdownErr := s.Shutdown(cleanup); shutdownErr != nil {
			err = errjoin.Join(err, shutdownErr)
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

// Publish makes the providers the process-wide OpenTelemetry ones, and the
// logger the default one with the global logging backend, until Shutdown retires
// them. It is called once the whole server has been prepared, not at the end of
// PreRun: a server that fails to start after this service was prepared, over a
// port that is taken, would otherwise leave the globals, which the SDK binds the
// first time they are set, pointing at providers that are about to be stopped.
//
// A start that is abandoned just as it publishes, because the context ended
// between the check and the call, publishes anyway: the Shutdown that follows
// retires what was published, so the window is harmless.
func (s *Service) Publish() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, set := range s.publish {
		s.retire = append(s.retire, set())
	}
	s.publish = nil
}

// unpublish retires what Publish made, newest first: each global that is still
// the one this service set becomes a provider that does nothing; one that the
// application, or another server, has set since is left alone. The default logger
// is never touched: the configured logger stays to the end, as it always did. It
// runs before the providers are stopped: a global must never point at a provider
// that is no longer running.
func (s *Service) unpublish() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := len(s.retire) - 1; i >= 0; i-- {
		s.retire[i]()
	}
	s.retire = nil
	s.publish = nil
}

// afterPreRun queues a change to the process-wide OpenTelemetry state, which
// Publish makes once everything PreRun sets up has succeeded. set returns the
// function that retires the change.
//
// It matters because the SDK binds its default providers to the first provider
// ever set, once, and cannot unbind them: a provider published and then stopped
// by a later failure would stay behind every tracer taken before it was set.
func (s *Service) afterPreRun(set func() (release func())) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.publish = append(s.publish, set)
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

	// First the process-wide providers of this service are retired
	s.unpublish()

	var errs []error
	stop := func(name string, provider interface{ Shutdown(context.Context) error }) {
		if provider == nil {
			return
		}
		// The SDK's providers look at the context before they stop their workers:
		// one that has ended already makes Shutdown mark the provider as shut down
		// and return, and the batch processor goes on running for good, with
		// nothing left that could stop it. So each provider is given a short time of
		// its own when the context has ended by its turn, which an earlier one
		// that took all the time left makes of it.
		providerCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			providerCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
			defer cancel()
		}
		if err := provider.Shutdown(providerCtx); err != nil {
			errs = append(errs, fmt.Errorf("%s shutdown: %w", name, err))
		}
	}

	stop("trace provider", s.tracer)
	stop("meter provider", s.meter)
	stop("OTEL provider", s.otelProvider)

	// Shutdown profiler
	if s.profiler != nil {
		if err := s.profiler.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("profiler shutdown: %w", err))
		}
	}

	// One error is returned as it is; several are joined, so that errors.Is and
	// errors.As reach each of them
	return errjoin.Join(errs...)
}
