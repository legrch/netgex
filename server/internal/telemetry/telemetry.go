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
	"github.com/legrch/netgex/internal/safe"
	"github.com/legrch/netgex/server/internal/errjoin"
	"github.com/legrch/netgex/server/internal/rpc"
)

// Names of the backends the configuration can select.
const (
	backendPrometheus = "prometheus"
	backendOTLP       = "otlp"
	backendGlobal     = "global"
	backendNone       = "none"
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
	// recorded as rpc.UnknownMethod
	served rpc.Methods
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
	s.setupLogging()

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
// Each kind of object is published on its own, under the lock of the publications
// of the process, and looks at ctx before it publishes: a start that is abandoned in
// the middle retires what it has published and publishes no more. A change that is
// under way is not interrupted, so the Shutdown that follows an abandoned start still
// has something to retire. The first server of the process publishes a kind and then
// writes it into the OpenTelemetry globals; any other waits for that write and then
// publishes (see ensureInstalled), so one that is abandoned while it waits was never
// current. A kind whose write failed is not published by the servers that follow.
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

	for _, k := range []kind{kindTracer, kindMeter, kindPropagator} {
		if !s.has(k) {
			continue
		}
		if process.install(ctx, k, func() bool { return s.publishKind(k, abandoned) }) == installAbandoned {
			s.unpublish()
			return
		}
	}
	if abandoned() {
		s.unpublish()
		return
	}
	if s.defaultLogger != nil {
		setDefaultLogger(s.defaultLogger)
		s.logger.Info("setting logger as global default")
	}
}

// has reports whether the server has something of kind k to publish.
func (s *Service) has(k kind) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.publish {
		if c.kinds == k {
			return true
		}
	}
	return false
}

// publishKind publishes the changes of kind k while it holds the locks, unless ctx
// has ended: it is checked again here, with the lock held, as it may have been
// waited for. It reports whether it published, that is, reached the change.
func (s *Service) publishKind(k kind, abandoned func() bool) (published bool) {
	globalsMu.Lock()
	defer globalsMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	rest := s.publish[:0]
	for _, c := range s.publish {
		switch {
		case c.kinds != k:
			rest = append(rest, c)
		case !abandoned():
			s.retire = append(s.retire, c.set())
			published = true
		}
	}
	s.publish = rest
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

// stopProfiler starts to stop the profiler, if there is one, and returns the channel of
// the result. Stop takes no context and waits for an upload that may take half a minute:
// it is left behind when the time of a provider is over.
func (s *Service) stopProfiler(ctx context.Context) <-chan error {
	// It panics when it is stopped twice, so one Shutdown takes it
	s.mu.Lock()
	profiler := s.profiler
	s.profiler = nil
	s.mu.Unlock()
	if profiler == nil {
		return nil
	}
	stopped, result := make(chan error, 1), make(chan error, 1)
	go func() { stopped <- profiler.Stop() }()
	go func() {
		limited, cancel := providerContext(ctx)
		defer cancel()
		select {
		case err := <-stopped:
			result <- err
		case <-limited.Done():
			result <- limited.Err()
		}
	}()
	return result
}

// Shutdown gracefully terminates telemetry components
func (s *Service) Shutdown(ctx context.Context) error {
	// First the process-wide providers of this service are retired: the rollback
	// of a failed start runs this, and releases before it logs
	s.unpublish()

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

	// The profiler stops at the same time, so that it does not add to their time
	profilerStopped := s.stopProfiler(ctx)

	stop("trace provider", s.tracer)
	stop("meter provider", s.meter)
	stop("OTEL provider", s.otelProvider)

	if profilerStopped != nil {
		if err := <-profilerStopped; err != nil {
			errs = append(errs, fmt.Errorf("profiler shutdown: %w", err))
		}
	}

	// One error is returned as it is; several are joined, so that errors.Is and
	// errors.As reach each of them
	err := errjoin.Join(errs...)
	safe.LogStopped(s.logger, "telemetry services", err)
	return err
}
