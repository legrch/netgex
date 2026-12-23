package telemetry

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/legrch/netgex/config"
)

// The exporters read these variables themselves, and they win over the
// configuration under test: a developer's own could send the data of a test to a
// real collector.
func TestMain(m *testing.M) {
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		if strings.HasPrefix(name, "OTEL_") || strings.HasPrefix(name, "PYROSCOPE_") {
			_ = os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}

// A backend the service does not know is a start-up error, not silence.
func TestService_PreRunRefusesAnUnknownBackend(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*config.Config)
		want      string
	}{
		{"tracing", func(c *config.Config) {
			c.Telemetry.Tracing.Enabled, c.Telemetry.Tracing.Backend = true, "zipkin"
		}, "unsupported tracing backend: zipkin"},
		{"metrics", func(c *config.Config) {
			c.Telemetry.Metrics.Enabled, c.Telemetry.Metrics.Backend = true, "statsd"
		}, "unsupported metrics backend: statsd"},
		{"profiling", func(c *config.Config) {
			c.Telemetry.Profiling.Enabled, c.Telemetry.Profiling.Backend = true, "perf"
		}, "unsupported profiling backend: perf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewConfig()
			tc.configure(cfg)
			s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
			require.ErrorContains(t, s.PreRun(context.Background()), tc.want)
		})
	}
}

// Run has nothing to do but must not return early: the server takes the return of a
// process as its end.
func TestService_RunWaitsForItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), config.NewConfig(), prometheus.NewRegistry())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		require.Empty(t, done, "Run returned with its context alive")
		cancel()
		require.NoError(t, <-done)
	})
}

// What a service publishes is retired when it stops: the tracer and meter
// providers become ones that do nothing, and so does the propagator, which would
// otherwise go on carrying the baggage and the trace of a call into every request
// the application makes after the server is gone. The default logger stays as it
// is, the configured one to the end.
func TestService_ShutdownRetiresTheGlobals(t *testing.T) {
	known := setGlobals(t)
	s := otelService(t)

	s.Publish(context.Background())
	require.NotSame(t, known.tracer, otel.GetTracerProvider(), "Publish did not replace the tracer provider")
	tracerIsNoop, meterIsNoop := isNoop()
	require.False(t, tracerIsNoop)
	require.False(t, meterIsNoop)
	require.Contains(t, injected(t), "traceparent")
	require.Contains(t, injected(t), "baggage")
	published, writer, flags := slog.Default(), log.Writer(), log.Flags()
	require.NotSame(t, known.logger, published, "Publish did not replace the default logger")

	require.NoError(t, s.Shutdown(context.Background()))

	tracerIsNoop, meterIsNoop = isNoop()
	assert.True(t, tracerIsNoop, "the tracer provider was not retired")
	assert.True(t, meterIsNoop, "the meter provider was not retired")
	assert.Empty(t, injected(t), "the propagator still carries the trace and the baggage")
	assert.Same(t, published, slog.Default(), "the default logger was touched by the shutdown")
	assert.Equal(t, writer, log.Writer(), "the log package was touched by the shutdown")
	assert.Equal(t, flags, log.Flags(), "the log package was touched by the shutdown")
}

// A service that was never published has nothing to retire, and does not touch
// what is there.
func TestService_ShutdownWithoutPublishLeavesTheGlobalsAlone(t *testing.T) {
	known := setGlobals(t)
	s := otelService(t)

	require.NoError(t, s.Shutdown(context.Background()))

	assert.Same(t, known.tracer, otel.GetTracerProvider())
	assert.Equal(t, known.propagator, otel.GetTextMapPropagator())
	assert.Same(t, known.logger, slog.Default())
}

// spyingStop records which tracer provider is the global one at the moment it is
// stopped, and stops the provider it stands for.
type spyingStop struct {
	provider interface{ Shutdown(context.Context) error }
	global   bool // the process-wide tracer provider does nothing
}

func (s *spyingStop) Shutdown(ctx context.Context) error {
	s.global = process.tracer.current.Load() == process.tracer.noop
	return s.provider.Shutdown(ctx)
}

// The globals are retired before the providers they point at stop: a global that
// points at a provider being stopped is what the whole thing is about.
func TestService_GlobalsAreRetiredBeforeTheProvidersStop(t *testing.T) {
	setGlobals(t)
	s := otelService(t)
	s.Publish(context.Background())
	published := otel.GetTracerProvider()

	spy := &spyingStop{provider: s.tracer}
	s.tracer = spy
	require.NoError(t, s.Shutdown(context.Background()))

	assert.True(t, spy.global, "the tracer provider %v was still recording when it was stopped", published)
}

// slowStop does not return before its context ends, as a provider that cannot
// reach its collector does not.
type slowStop struct{}

func (slowStop) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// recordingStop notes whether its context had ended when it was asked to stop.
type recordingStop struct {
	called atomic.Bool
	ended  atomic.Bool
}

func (r *recordingStop) Shutdown(ctx context.Context) error {
	r.called.Store(true)
	r.ended.Store(ctx.Err() != nil)
	return nil
}

// A provider that takes all the time there is does not leave the next one with
// a context that has ended: the meter still flushes.
func TestService_ShutdownGivesEveryProviderItsTurn(t *testing.T) {
	s := quietService()
	meter := &recordingStop{}
	s.tracer, s.meter = slowStop{}, meter

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	err := s.Shutdown(ctx)

	require.ErrorIs(t, err, context.DeadlineExceeded, "the slow provider's error was lost")
	assert.True(t, meter.called.Load(), "the meter provider was not stopped")
	assert.False(t, meter.ended.Load(), "the meter provider was stopped with a context that had ended")
	assert.Less(t, time.Since(began), 2*shutdownGrace, "the shutdown was not bounded")
}

// Every provider gets a time of its own when the context has ended on arrival.
func TestService_ShutdownWithAnExpiredContextGivesEveryProviderATime(t *testing.T) {
	s := quietService()
	tracer, meter := &recordingStop{}, &recordingStop{}
	s.tracer, s.meter = tracer, meter

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, s.Shutdown(expired))

	assert.False(t, tracer.ended.Load(), "the tracer provider got a context that had ended")
	assert.False(t, meter.ended.Load(), "the meter provider got a context that had ended")
}

// The grace is short enough to fit, twice, in the allowance of the server's
// shutdown beyond the close timeout.
func TestShutdownGraceFitsTheServersAllowance(t *testing.T) {
	assert.LessOrEqual(t, 2*shutdownGrace, 2*time.Second)
	assert.Greater(t, shutdownGrace, time.Duration(0))
}

// A start that is abandoned in the middle of its publication publishes no more,
// and retires what it has published: the context ends while a change is under way.
func TestService_PublishAbandonedInTheMiddleRetiresWhatItPublished(t *testing.T) {
	setGlobals(t)
	s := quietService()
	var retired, later atomic.Bool
	blocking, release := make(chan struct{}), make(chan struct{})
	s.afterPreRun(kindPropagator, func() func() { return func() { retired.Store(true) } })
	s.afterPreRun(kindPropagator, func() func() {
		close(blocking)
		<-release
		return func() { retired.Store(true) }
	})
	s.afterPreRun(kindPropagator, func() func() { later.Store(true); return func() {} })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Publish(ctx) }()
	<-blocking
	cancel()
	close(release)
	<-done

	assert.True(t, retired.Load(), "what was published before the cancellation was not retired")
	assert.False(t, later.Load(), "a change was published after the context ended")
	assert.Empty(t, s.retire, "published changes are left behind")
}

// panicOn is a log handler that runs how when it is given the message msg.
type panicOn struct {
	slog.Handler
	msg string
	how func()
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h panicOn) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.how()
	}
	return h.Handler.Handle(ctx, r)
}

func (h panicOn) WithAttrs(attrs []slog.Attr) slog.Handler {
	return panicOn{Handler: h.Handler.WithAttrs(attrs), msg: h.msg, how: h.how}
}

func (h panicOn) WithGroup(name string) slog.Handler {
	return panicOn{Handler: h.Handler.WithGroup(name), msg: h.msg, how: h.how}
}

// providerStopped reports whether the provider of s has been stopped: a stopped
// SDK provider hands out tracers that record nothing.
func providerStopped(t *testing.T, s *Service) bool {
	t.Helper()
	require.NotNil(t, s.tracer, "the trace provider was not registered for cleanup")
	provider, ok := s.tracer.(*sdktrace.TracerProvider)
	require.True(t, ok)
	_, span := provider.Tracer("probe").Start(context.Background(), "probe")
	defer span.End()
	return !span.IsRecording()
}

// A PreRun that ends without finishing, by a panic or by runtime.Goexit, stops
// the providers it had started, as one that returns an error does: the server
// does not call Shutdown on a process that was not prepared. The provider is
// registered for it as soon as it exists, before anything that can fail after it.
func TestService_PreRunThatDoesNotFinishStopsItsProviders(t *testing.T) {
	ends := map[string]func(){
		"panic":  func() { panic("a logger that panics") },
		"goexit": runtime.Goexit,
	}
	for name, how := range ends {
		t.Run(name, func(t *testing.T) {
			endpoint := httptest.NewServer(&collector{})
			t.Cleanup(endpoint.Close)
			cfg := config.NewConfig()
			cfg.Telemetry.OTEL.Enabled = true
			cfg.Telemetry.OTEL.SampleRate = 1
			cfg.Telemetry.OTEL.Endpoint = strings.TrimPrefix(endpoint.URL, "http://")
			handler := panicOn{Handler: slog.NewTextHandler(io.Discard, nil), msg: "OTLP tracing initialized", how: how}
			s := NewService(slog.New(handler), cfg, prometheus.NewRegistry())

			done := make(chan any, 1)
			go func() {
				defer func() { done <- recover() }()
				_ = s.PreRun(context.Background())
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("PreRun did not end")
			}

			assert.True(t, providerStopped(t, s), "the trace provider of a PreRun that did not finish is still running")
		})
	}
}

// A provider gets a context made when its turn comes, not the one the caller
// has, which can end inside the call and cut the flush off.
func TestService_ShutdownContextOfAProviderDoesNotEndWithTheCallers(t *testing.T) {
	s := quietService()
	var err error
	s.tracer = stopFunc(func(ctx context.Context) error {
		time.Sleep(150 * time.Millisecond)
		err = ctx.Err()
		return err
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
	assert.NoError(t, err, "the context of the provider ended with the caller's")
}

// stopFunc is a provider that stops by running a function.
type stopFunc func(context.Context) error

func (f stopFunc) Shutdown(ctx context.Context) error { return f(ctx) }

// A server that stops writes nothing to the process-wide state, so the provider an
// application installs while it stops stays, whichever of the two comes first:
// there is no compare-and-swap to make a write on the way out safe.
func TestService_ShutdownNeverOverwritesWhatTheApplicationInstalls(t *testing.T) {
	setGlobals(t)
	for range 300 {
		s := fakeServer(tracenoop.NewTracerProvider())
		s.Publish(context.Background())

		own, ownMeter, ownPropagator := newMarked(), metricnoop.NewMeterProvider(), propagation.Baggage{}
		start := make(chan struct{})
		var installed sync.WaitGroup
		installed.Add(1)
		go func() {
			defer installed.Done()
			<-start
			otel.SetTracerProvider(own)
			otel.SetMeterProvider(ownMeter)
			otel.SetTextMapPropagator(ownPropagator)
		}()
		close(start)
		require.NoError(t, s.Shutdown(context.Background()))
		installed.Wait()

		require.Same(t, own, otel.GetTracerProvider(), "the application's tracer provider was replaced")
		require.Equal(t, ownMeter, otel.GetMeterProvider(), "the application's meter provider was replaced")
		require.Equal(t, ownPropagator, otel.GetTextMapPropagator(), "the application's propagator was replaced")
	}
}

// stateOnLog is a log handler that notes, for every record, whether the provider has
// been stopped by then.
type stateOnLog struct {
	slog.Handler
	stopped *atomic.Bool
	seen    *[]bool
	mu      *sync.Mutex
}

func (h stateOnLog) Handle(context.Context, slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.seen = append(*h.seen, h.stopped.Load())
	return nil
}

type stoppable struct{ stopped *atomic.Bool }

func (s stoppable) Shutdown(context.Context) error { s.stopped.Store(true); return nil }

// The service stops its providers before it writes a line about it: the log handler is
// code of the application, and what is to be stopped is stopped first.
func TestService_ShutdownStopsTheProvidersBeforeItLogs(t *testing.T) {
	var stopped atomic.Bool
	var seen []bool
	logger := slog.New(stateOnLog{Handler: slog.NewTextHandler(io.Discard, nil), stopped: &stopped, seen: &seen, mu: new(sync.Mutex)})
	s := NewService(logger, config.NewConfig(), prometheus.NewRegistry())
	s.tracer = stoppable{&stopped}

	require.NoError(t, s.Shutdown(context.Background()))

	require.NotEmpty(t, seen, "the service wrote nothing, which this test needs")
	for _, wasStopped := range seen {
		assert.True(t, wasStopped, "a line was written before the provider was stopped")
	}
}

// A preparation that fails after the tracing provider has started must not leave
// the provider running: the server does not call Shutdown on a process whose
// preparation failed.
func TestService_FailedPreRunStopsWhatItStarted(t *testing.T) {
	setGlobals(t)

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.Tracing.Backend = "otlp"
	cfg.Telemetry.Tracing.Endpoint = "127.0.0.1:1"
	cfg.Telemetry.Profiling.Enabled = true
	cfg.Telemetry.Profiling.Backend = "no-such-backend"
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	err := s.PreRun(context.Background())

	require.ErrorContains(t, err, "unsupported profiling backend")
	require.NotNil(t, s.tracer, "tracing had not started, so this tests nothing")
	_, span := s.traces.Tracer("test").Start(context.Background(), "after the failure")
	assert.False(t, span.IsRecording(), "the tracing provider is still running")
}

// A failed preparation touches nothing process-wide: it neither replaces a
// provider that is already there nor leaves its own behind.
func TestService_FailedPreRunLeavesTheGlobalProvidersAlone(t *testing.T) {
	for name, tune := range failingSetups {
		t.Run(name, func(t *testing.T) {
			setGlobals(t)
			tracer, meter, propagators := tracenoop.NewTracerProvider(), metricnoop.NewMeterProvider(), propagation.Baggage{}
			otel.SetTracerProvider(tracer)
			otel.SetMeterProvider(meter)
			otel.SetTextMapPropagator(propagators)

			s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), failingConfig(tune), prometheus.NewRegistry())
			require.ErrorContains(t, s.PreRun(context.Background()), "unsupported profiling backend")

			assert.Equal(t, tracer, otel.GetTracerProvider(), "the tracer provider was replaced")
			assert.Equal(t, meter, otel.GetMeterProvider(), "the meter provider was replaced")
			assert.Equal(t, propagators, otel.GetTextMapPropagator(), "the propagators were replaced")
		})
	}
}

// onMessage is a log handler that runs a function when a message is logged.
type onMessage struct {
	slog.Handler
	message string
	run     func()
}

func (h onMessage) Handle(ctx context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler takes the record by value
	if record.Message == h.message {
		h.run()
	}
	return h.Handler.Handle(ctx, record)
}

// A server that fails to start after another has installed its providers does
// not undo them: the other server's providers are installed while this one is
// still starting, as when two servers start in one process.
func TestService_FailedPreRunDoesNotOverwriteAHealthyServer(t *testing.T) {
	setGlobals(t)
	healthy := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = healthy.Shutdown(context.Background()) })

	logger := slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "tracing initialized successfully",
		run:     func() { otel.SetTracerProvider(healthy) },
	})
	s := NewService(logger, failingConfig(failingSetups["legacy tracing"]), prometheus.NewRegistry())

	require.Error(t, s.PreRun(context.Background()))

	assert.Same(t, healthy, otel.GetTracerProvider())
}

var failingSetups = map[string]func(*config.Config){
	"legacy tracing": func(cfg *config.Config) {
		cfg.Telemetry.Tracing.Enabled = true
		cfg.Telemetry.Tracing.Backend = "otlp"
		cfg.Telemetry.Tracing.Endpoint = "127.0.0.1:1"
	},
	"legacy metrics": func(cfg *config.Config) {
		cfg.Telemetry.Metrics.Enabled = true
		cfg.Telemetry.Metrics.Backend = "otlp"
		cfg.Telemetry.Metrics.Endpoint = "127.0.0.1:1"
	},
	"unified": func(cfg *config.Config) {
		cfg.Telemetry.OTEL.Enabled = true
		cfg.Telemetry.OTEL.TracesEnabled = true
		cfg.Telemetry.OTEL.MetricsEnabled = true
		cfg.Telemetry.OTEL.Endpoint = "127.0.0.1:1"
	},
}

// failingConfig is a configuration whose last step, profiling, fails.
func failingConfig(tune func(*config.Config)) *config.Config {
	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Profiling.Enabled = true
	cfg.Telemetry.Profiling.Backend = "no-such-backend"
	tune(cfg)
	return cfg
}

const bindingChild = "NETGEX_TELEMETRY_BINDING_CHILD"

// The SDK binds the default providers to the first provider ever set, once. A
// tracer taken before a failed setup must stay free to follow the one that is
// set later, not be bound to the failed one. The binding happens once per
// process, so this runs in a process of its own.
func TestService_FailedPreRunDoesNotBindTheDefaultProviders(t *testing.T) {
	if os.Getenv(bindingChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestService_FailedPreRunDoesNotBindTheDefaultProviders$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), bindingChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestService_FailedPreRunDoesNotBindTheDefaultProviders ", "the child did not run the test")
		return
	}

	early := otel.Tracer("early") // from the default provider, before anything is set

	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)),
		failingConfig(failingSetups["legacy tracing"]), prometheus.NewRegistry())
	require.Error(t, s.PreRun(context.Background()))

	recorder := tracetest.NewSpanRecorder()
	later := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(later)

	_, span := early.Start(context.Background(), "after the failure")
	span.End()
	assert.Len(t, recorder.Ended(), 1, "a tracer taken earlier is bound to the provider of the failed setup")
}

type failingStop struct{ err error }

func (f failingStop) Shutdown(context.Context) error { return f.err }

// Several failures to stop are all there to be found, one is returned as it is.
func TestService_ShutdownKeepsTheIdentityOfItsErrors(t *testing.T) {
	traceErr, meterErr := errors.New("trace flush failed"), errors.New("meter flush failed")
	newService := func() *Service {
		return NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), config.NewConfig(), prometheus.NewRegistry())
	}

	both := newService()
	both.tracer, both.meter = failingStop{traceErr}, failingStop{meterErr}
	err := both.Shutdown(context.Background())
	require.ErrorIs(t, err, traceErr)
	require.ErrorIs(t, err, meterErr)

	one := newService()
	one.tracer = failingStop{traceErr}
	err = one.Shutdown(context.Background())
	require.ErrorIs(t, err, traceErr)
	_, joined := err.(interface{ Unwrap() []error })
	assert.False(t, joined, "a single error was wrapped in a join")

	require.NoError(t, newService().Shutdown(context.Background()))
}

// batchWorkers counts the goroutines of the SDK's batch span processors.
func batchWorkers() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	count := 0
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "trace.NewBatchSpanProcessor") {
			count++
		}
	}
	return count
}

// The SDK's providers give up before they stop their workers when the context
// they are given has ended: the worker then runs for good. A shutdown with an
// expired context stops it all the same.
func TestService_ShutdownWithAnExpiredContextStopsTheWorkers(t *testing.T) {
	before := batchWorkers()
	s, _ := startTracing(t, false)
	// The stack may not name the processor until the worker has started to run.
	require.Eventually(t, func() bool { return batchWorkers() > before }, 5*time.Second, time.Millisecond,
		"the test does not see the worker of the provider")

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Shutdown(expired)

	require.Eventually(t, func() bool { return batchWorkers() == before }, 5*time.Second, 20*time.Millisecond,
		"the worker of the provider is still running")
}

// A failed start rolls back what it had started, and does not leak a worker each
// time, even when the close timeout is so short that its context has ended.
func TestService_FailedPreRunStopsItsWorkersWhateverTheCloseTimeout(t *testing.T) {
	before := batchWorkers()
	for range 3 {
		cfg := failingConfig(failingSetups["legacy tracing"])
		cfg.CloseTimeout = time.Nanosecond
		s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
		require.Error(t, s.PreRun(context.Background()))
	}

	require.Eventually(t, func() bool { return batchWorkers() == before }, 5*time.Second, 20*time.Millisecond,
		"failed starts leaked the worker of their providers")
}
