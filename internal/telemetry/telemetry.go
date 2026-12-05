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
	"github.com/legrch/netgex/internal/safelog"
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
	publish []change
	// retire are those functions, once Publish has made the changes
	retire []func()
	// defaultLogger is the logger Publish makes the default one, with the global
	// logging backend; nil otherwise
	defaultLogger *slog.Logger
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
	// whose preparation failed. A panic does the same, and so does runtime.Goexit,
	// neither of which is an error that is returned, so the cleanup depends on
	// PreRun having finished, not on its result. Nothing has been published to the
	// process-wide OpenTelemetry state by then: that happens in Publish, once the
	// whole server is up, so there is nothing to take back, and a failure cannot
	// overwrite what another server installed in the meantime.
	completed := false
	defer func() {
		if completed && err == nil {
			return
		}
		s.mu.Lock()
		s.publish = nil
		s.mu.Unlock()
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

	completed = true
	return nil
}

// Publish makes the providers the process-wide OpenTelemetry ones, and the
// logger the default one with the global logging backend, until Shutdown retires
// them. It is called once the whole server has been prepared, not at the end of
// PreRun: a server that fails to start after this service was prepared, over a
// port that is taken, would otherwise leave the globals, which the SDK binds the
// first time they are set, pointing at providers that are about to be stopped.
//
// It runs with the lock of the publications of the process held, and looks at ctx
// between one change and the next: a start that is abandoned in the middle retires
// what it has published and publishes no more. A change that is under way is not
// interrupted, so the Shutdown that follows an abandoned start still has something
// to retire.
//
// The changes are the delegates of the process-wide providers, which call nothing.
// The setters of the globals, slog.SetDefault and the OpenTelemetry ones, run after
// the locks are released: both call code of the application, the first through a
// lock of package log that a handler that writes through package log may hold for
// good (see docs/telemetry.md), the second through the error handler of the
// application, which may call OpenTelemetry again; no other server of the process
// may wait for either.
func (s *Service) Publish(ctx context.Context) {
	abandoned := func() bool { return ctx.Err() != nil }

	kinds := s.publishChanges(abandoned)
	if abandoned() {
		return
	}
	// Only what this server published is installed, and it is installed when this
	// returns, by this server or by the one that was first: a worker that starts next
	// takes its tracers and instruments from globals that stay as they are
	if !process.install(ctx, kinds) || abandoned() {
		s.unpublish()
		return
	}
	if s.defaultLogger != nil {
		slog.SetDefault(s.defaultLogger)
		s.logger.Info("setting logger as global default")
	}
}

// publishChanges is Publish while it holds the locks. It returns the kinds of
// objects the server published.
func (s *Service) publishChanges(abandoned func() bool) (published kind) {
	globalsMu.Lock()
	defer globalsMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	// Checked again here, with the lock held: it may have been waited for
	for _, change := range s.publish {
		if abandoned() {
			break
		}
		s.retire = append(s.retire, change.set())
		published |= change.kinds
	}
	s.publish = nil

	if abandoned() {
		s.retireLocked()
		return 0
	}
	return published
}

// unpublish retires what Publish made, newest first: the providers it set hand out
// providers that do nothing from then on. Nothing is written to the process-wide
// state, which the application, or another server, may have replaced since: what
// this server set is the only thing it stops. The default logger is never touched:
// the configured logger stays to the end, as it always did. It runs before the
// providers are stopped: a global must never be a provider that records into one
// that is no longer running.
func (s *Service) unpublish() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.retireLocked()
	s.publish = nil
}

// retireLocked retires what has been published, newest first. The process-wide
// lock and s.mu are held.
func (s *Service) retireLocked() {
	for i := len(s.retire) - 1; i >= 0; i-- {
		s.retire[i]()
	}
	s.retire = nil
}

// change is a change to the process-wide OpenTelemetry state, with the kinds of
// objects it publishes.
type change struct {
	kinds kind
	set   func() (retire func())
}

// afterPreRun queues a change to the process-wide OpenTelemetry state, which
// Publish makes once everything PreRun sets up has succeeded. set returns the
// function that retires the change.
//
// It matters because the SDK binds its default providers to the first provider
// ever set, once, and cannot unbind them: a provider published and then stopped
// by a later failure would stay behind every tracer taken before it was set.
func (s *Service) afterPreRun(kinds kind, set func() (release func())) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.publish = append(s.publish, change{kinds, set})
}

// Run is a no-op for telemetry service as it's passive
func (*Service) Run(ctx context.Context) error {
	// Telemetry Service doesn't need to run actively
	<-ctx.Done()
	return nil
}

// providerContext returns the context a provider is stopped with: it ends after
// the time that is left of ctx or shutdownGrace, whichever is longer, counted from
// now, and it does not end when ctx is canceled. A ctx with no deadline that has
// not ended is used as it is.
func providerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	grace := shutdownGrace
	if ctx.Err() == nil {
		deadline, ok := ctx.Deadline()
		if !ok {
			return ctx, func() {}
		}
		grace = max(grace, time.Until(deadline))
	}
	return context.WithTimeout(context.WithoutCancel(ctx), grace)
}

// logSafely writes an informational line, and survives a logger that panics.
func (s *Service) logSafely(msg string) {
	safelog.Call(func() { s.logger.Info(msg) })
}

// Shutdown gracefully terminates telemetry components
func (s *Service) Shutdown(ctx context.Context) error {
	// First the process-wide providers of this service are retired: the rollback
	// of a failed start runs this, and releases before it logs
	s.unpublish()
	s.logSafely("shutting down telemetry services")

	var errs []error
	stop := func(name string, provider interface{ Shutdown(context.Context) error }) {
		if provider == nil {
			return
		}
		// The SDK's providers look at the context before they stop their workers:
		// one that has ended already makes Shutdown mark the provider as shut down
		// and return, and the batch processor goes on running for good, with
		// nothing left that could stop it. A context that ends inside the call
		// stops the flush half way. So each provider gets a context of its own, made
		// when its turn comes: the time that is left, or the grace, whichever is
		// longer, since an earlier provider may have taken all of it.
		providerCtx, cancel := providerContext(ctx)
		defer cancel()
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
