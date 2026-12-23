package telemetry

import (
	"context"
	"fmt"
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
	"time"
	"weak"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/legrch/netgex/config"
)

// marked is a tracer provider that can be told from any other by its address.
type marked struct{ trace.TracerProvider }

func newMarked() *marked { return &marked{tracenoop.NewTracerProvider()} }

// globals is the process-wide state a server publishes.
type globals struct {
	tracer     trace.TracerProvider
	propagator propagation.TextMapPropagator
	logger     *slog.Logger
}

// resetProcess makes the process-wide objects publish nothing and want installing
// again. They are the same objects: the SDK binds the proxies it hands out to the
// first one set, for good.
func resetProcess() {
	delegatesMu.Lock()
	defer delegatesMu.Unlock()
	process.tracer.current.Store(process.tracer.noop)
	process.meter.current.Store(process.meter.noop)
	process.propagator.current.Store(process.propagator.noop)
	process.tracer.install.Store(newInstallation())
	process.meter.install.Store(newInstallation())
	process.propagator.install.Store(newInstallation())
}

// setGlobals puts known providers in place of the process-wide ones, and sees to
// it that whatever was there is back when the test ends.
func setGlobals(t *testing.T) globals {
	t.Helper()
	tracer, meter, propagator := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
	resetProcess() // a process that has published nothing
	t.Cleanup(func() {
		resetProcess()
		otel.SetTracerProvider(tracer)
		otel.SetMeterProvider(meter)
		otel.SetTextMapPropagator(propagator)
		slog.SetDefault(logger)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})

	known := globals{
		tracer:     newMarked(),
		propagator: propagation.Baggage{},
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	otel.SetTracerProvider(known.tracer)
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	otel.SetTextMapPropagator(known.propagator)
	slog.SetDefault(known.logger)
	return known
}

// otelService prepares a service with every process-wide thing it can publish:
// the traces, the metrics and the propagator of the unified configuration, and
// the default logger.
func otelService(t *testing.T) *Service {
	t.Helper()
	endpoint := httptest.NewServer(&collector{})
	t.Cleanup(endpoint.Close)

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = true
	cfg.Telemetry.Logging.Backend = backendGlobal
	cfg.Telemetry.OTEL.Enabled = true
	cfg.Telemetry.OTEL.SampleRate = 1
	cfg.Telemetry.OTEL.Endpoint = strings.TrimPrefix(endpoint.URL, "http://")
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s
}

// injected returns what the process-wide propagator writes for a context that
// carries a trace and baggage.
func injected(t *testing.T) propagation.MapCarrier {
	t.Helper()
	return injectedWith(t, otel.GetTextMapPropagator())
}

// injectedWith is injected for a given propagator.
func injectedWith(t *testing.T, propagator propagation.TextMapPropagator) propagation.MapCarrier {
	t.Helper()
	member, err := baggage.NewMember("user", "alice")
	require.NoError(t, err)
	bag, err := baggage.New(member)
	require.NoError(t, err)
	ctx := baggage.ContextWithBaggage(context.Background(), bag)
	ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	}))

	carrier := propagation.MapCarrier{}
	propagator.Inject(ctx, carrier)
	return carrier
}

// isNoop reports whether the process-wide providers hand out nothing that records.
func isNoop() (tracer, meter bool) {
	return process.tracer.current.Load() == process.tracer.noop, process.meter.current.Load() == process.meter.noop
}

// delegateOf is the tracer provider the process-wide one stands for.
func delegateOf(t *testing.T) trace.TracerProvider {
	t.Helper()
	require.Same(t, process.tracer, otel.GetTracerProvider(), "the process-wide tracer provider is not the one of netgex")
	return process.tracer.current.Load().value
}

// What the application set in the meantime is the application's.
func TestService_GlobalsTheApplicationSetItselfAreLeftAlone(t *testing.T) {
	setGlobals(t)
	s := otelService(t)
	s.Publish(context.Background())

	own, ownMeter, ownPropagator := newMarked(), metricnoop.NewMeterProvider(), propagation.Baggage{}
	ownLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	otel.SetTracerProvider(own)
	otel.SetMeterProvider(ownMeter)
	otel.SetTextMapPropagator(ownPropagator)
	slog.SetDefault(ownLogger)
	require.NoError(t, s.Shutdown(context.Background()))

	assert.Same(t, own, otel.GetTracerProvider(), "the application's tracer provider was replaced")
	assert.Equal(t, ownMeter, otel.GetMeterProvider(), "the application's meter provider was replaced")
	assert.Equal(t, ownPropagator, otel.GetTextMapPropagator(), "the application's propagator was replaced")
	assert.Same(t, ownLogger, slog.Default(), "the application's logger was replaced")
}

// Two servers of one process, stopped in either order, leave providers that do
// nothing, and never a provider that has been stopped: the one that stops first
// leaves what the other one published alone, or, when it published last, gives it
// back, as a server that fails to start must not take the providers of one that runs.
func TestService_ServersStoppedInEitherOrderLeaveNoStoppedProvider(t *testing.T) {
	for name, firstToStop := range map[string]int{"in order": 0, "reverse": 1} {
		t.Run(name, func(t *testing.T) {
			setGlobals(t)
			servers := []*Service{otelService(t), otelService(t)}
			servers[0].Publish(context.Background())
			servers[1].Publish(context.Background())
			require.Same(t, servers[1].traces, delegateOf(t))

			require.NoError(t, servers[firstToStop].Shutdown(context.Background()))
			if firstToStop == 0 {
				assert.Same(t, servers[1].traces, delegateOf(t), "the second server lost its provider")
				assert.Contains(t, injected(t), "traceparent", "the second server lost its propagator")
				tracerIsNoop, meterIsNoop := isNoop()
				assert.False(t, tracerIsNoop, "the second server lost its provider")
				assert.False(t, meterIsNoop, "the second server lost its provider")
			} else {
				assert.Same(t, servers[0].traces, delegateOf(t), "the first server did not get the globals back")
				tracerIsNoop, meterIsNoop := isNoop()
				assert.False(t, tracerIsNoop, "the first server lost its provider")
				assert.False(t, meterIsNoop, "the first server lost its provider")
				assert.Contains(t, injected(t), "traceparent", "the first server lost its propagator")
			}

			require.NoError(t, servers[1-firstToStop].Shutdown(context.Background()))
			tracerIsNoop, meterIsNoop := isNoop()
			assert.True(t, tracerIsNoop, "a stopped provider is the global one")
			assert.True(t, meterIsNoop, "a stopped provider is the global one")
			assert.Empty(t, injected(t))
		})
	}
}

func quietService() *Service {
	return NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), config.NewConfig(), prometheus.NewRegistry())
}

// Servers that publish and stop at the same time, from many goroutines, leave no
// provider behind that does something once every one of them has stopped.
func TestService_ServersPublishingAndStoppingConcurrentlyLeaveNothingPublished(t *testing.T) {
	setGlobals(t)
	const servers, rounds = 4, 5
	for range rounds {
		group := make([]*Service, servers)
		for i := range group {
			group[i] = otelService(t)
		}
		var wg sync.WaitGroup
		for _, s := range group {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.Publish(context.Background())
				_ = s.Shutdown(context.Background())
			}()
		}
		wg.Wait()

		tracerIsNoop, meterIsNoop := isNoop()
		require.True(t, tracerIsNoop, "a provider is still published")
		require.True(t, meterIsNoop, "a provider is still published")
		require.Empty(t, injected(t))
	}
}

const (
	propagatorChild = "NETGEX_PROPAGATOR_CHILD"
	propagatorTest  = "TestService_PropagatorTakenBeforePublishIsSilentAfterShutdown"
)

// A propagator taken before the server published its own, which is the default
// one of the SDK, a proxy bound for good to the first propagator ever set, stops
// carrying anything when the server stops. It runs in a process of its own: the
// binding happens once per process.
func TestService_PropagatorTakenBeforePublishIsSilentAfterShutdown(t *testing.T) {
	if os.Getenv(propagatorChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+propagatorTest+"$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), propagatorChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: "+propagatorTest+" ", "the child did not run the test")
		return
	}

	early := otel.GetTextMapPropagator() // the default one, before anything is set
	earlyTracer := otel.Tracer("early")
	s := otelService(t)
	s.Publish(context.Background())
	require.Contains(t, injectedWith(t, early), "traceparent", "the early propagator does not reach the published one")
	_, span := earlyTracer.Start(context.Background(), "while published")
	require.True(t, span.IsRecording(), "the early tracer does not reach the published provider")
	span.End()

	require.NoError(t, s.Shutdown(context.Background()))

	_, span = earlyTracer.Start(context.Background(), "after the stop")
	assert.False(t, span.IsRecording(), "the early tracer still records after the server stopped")
	span.End()

	carrier := injectedWith(t, early)
	assert.NotContains(t, carrier, "traceparent", "the early propagator still carries the trace")
	assert.NotContains(t, carrier, "baggage", "the early propagator still carries the baggage")
	assert.Empty(t, early.Fields())
}

// fakeServer is a service that publishes the providers it is told to, cheaply.
func fakeServer(tracer trace.TracerProvider) *Service {
	s := quietService()
	s.afterPreRun(kindTracer, func() func() { return publishTracerProvider(tracer) })
	s.afterPreRun(kindMeter, func() func() { return publishMeterProvider(metricnoop.NewMeterProvider()) })
	s.afterPreRun(kindPropagator, func() func() { return publishPropagator(propagation.TraceContext{}) })
	return s
}

// countingProvider counts the spans it is asked to start.
type countingProvider struct {
	tracenoop.TracerProvider
	started atomic.Int64
}

func (p *countingProvider) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return countingTracer{provider: p}
}

type countingTracer struct {
	tracenoop.Tracer
	provider *countingProvider
}

func (t countingTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	t.provider.started.Add(1)
	return t.Tracer.Start(ctx, name, opts...)
}

// A tracer obtained from the process-wide provider, before or after the server
// stopped, records nothing once it has: the spans do not reach the provider that
// is being stopped.
func TestService_TracersOfAStoppedServerDoNotReachItsProvider(t *testing.T) {
	setGlobals(t)
	provider := &countingProvider{}
	s := fakeServer(provider)
	s.Publish(context.Background())
	handedOut := otel.Tracer("handed out while the server ran")
	_, span := handedOut.Start(context.Background(), "while it ran")
	span.End()
	require.EqualValues(t, 1, provider.started.Load(), "a span did not reach the provider while the server ran")

	require.NoError(t, s.Shutdown(context.Background()))

	_, span = handedOut.Start(context.Background(), "after the stop")
	span.End()
	_, span = otel.Tracer("taken after the stop").Start(context.Background(), "after the stop")
	span.End()
	assert.EqualValues(t, 1, provider.started.Load(), "a span reached the provider of a stopped server")
	_, meterIsNoop := isNoop()
	assert.True(t, meterIsNoop, "a meter is handed out by a stopped server")
}

// The instruments an SDK meter provider has handed out cannot export anything once
// it has been shut down, which is what stops the ones a retired provider leaves
// behind: its reader is gone.
func TestSDKInstrumentsOfAStoppedMeterProviderCannotBeCollected(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	counter, err := provider.Meter("probe").Int64Counter("calls")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)
	require.NoError(t, provider.Shutdown(context.Background()))

	counter.Add(context.Background(), 5) // does not fail
	var collected metricdata.ResourceMetrics
	require.ErrorIs(t, reader.Collect(context.Background(), &collected), sdkmetric.ErrReaderShutdown)
	assert.Empty(t, collected.ScopeMetrics)
}

// lockProbe is a log handler that notes, for the line it is asked about, whether
// the service had its locks free while it was written.
type lockProbe struct {
	slog.Handler
	service **Service
	free    *atomic.Int32
	asked   *atomic.Int32
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (p lockProbe) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "setting logger as global default" {
		p.asked.Add(1)
		if globalsMu.TryLock() {
			if (*p.service).mu.TryLock() {
				p.free.Add(1)
				(*p.service).mu.Unlock()
			}
			globalsMu.Unlock()
		}
	}
	return p.Handler.Handle(ctx, record)
}

func (p lockProbe) WithAttrs(attrs []slog.Attr) slog.Handler {
	p.Handler = p.Handler.WithAttrs(attrs)
	return p
}

// The line that says the logger became the default is written with no lock held:
// a log handler is code of the application.
func TestService_PublishSaysTheLoggerIsTheDefaultWithNoLockHeld(t *testing.T) {
	setGlobals(t)
	var service *Service
	free, asked := new(atomic.Int32), new(atomic.Int32)
	logger := slog.New(lockProbe{slog.NewTextHandler(io.Discard, nil), &service, free, asked})
	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = true
	cfg.Telemetry.Logging.Backend = backendGlobal
	service = NewService(logger, cfg, prometheus.NewRegistry())
	require.NoError(t, service.PreRun(context.Background()))
	t.Cleanup(func() { _ = service.Shutdown(context.Background()) })

	service.Publish(context.Background())

	assert.EqualValues(t, 1, asked.Load(), "the line was not written")
	assert.EqualValues(t, 1, free.Load(), "the line was written with a lock held")
}

// flushing is a provider that counts the flushes it is asked for.
type flushing struct {
	tracenoop.TracerProvider
	flushed atomic.Int32
}

func (f *flushing) ForceFlush(context.Context) error { f.flushed.Add(1); return nil }

type flushingMeter struct {
	metricnoop.MeterProvider
	flushed atomic.Int32
}

func (f *flushingMeter) ForceFlush(context.Context) error { f.flushed.Add(1); return nil }

// The providers a server makes global pass ForceFlush on to the SDK providers, as
// the application that holds the global one would call it on the SDK's, until they
// are retired.
func TestService_PublishedProvidersForwardForceFlush(t *testing.T) {
	setGlobals(t)
	tracer, meter := &flushing{}, &flushingMeter{}
	retireTracer, retireMeter := publishTracerProvider(tracer), publishMeterProvider(meter)
	require.Equal(t, installed, process.install(context.Background(), kindTracer, func() bool { return true }))
	require.Equal(t, installed, process.install(context.Background(), kindMeter, func() bool { return true }))

	flusher, ok := otel.GetTracerProvider().(interface{ ForceFlush(context.Context) error })
	require.True(t, ok, "the global tracer provider cannot be flushed")
	require.NoError(t, flusher.ForceFlush(context.Background()))
	meterFlusher, ok := otel.GetMeterProvider().(interface{ ForceFlush(context.Context) error })
	require.True(t, ok, "the global meter provider cannot be flushed")
	require.NoError(t, meterFlusher.ForceFlush(context.Background()))
	assert.EqualValues(t, 1, tracer.flushed.Load())
	assert.EqualValues(t, 1, meter.flushed.Load())

	retireTracer()
	retireMeter()
	require.NoError(t, flusher.ForceFlush(context.Background()))
	require.NoError(t, meterFlusher.ForceFlush(context.Background()))
	assert.EqualValues(t, 1, tracer.flushed.Load(), "a retired provider flushed the one that stops")
	assert.EqualValues(t, 1, meter.flushed.Load(), "a retired provider flushed the one that stops")
}

// stuckWriter is the output of package log, holding the lock of the package while it
// is written to, which is what a log handler that writes through package log does
// when it is called by the package itself.
type stuckWriter struct{ entered, release chan struct{} }

func (w stuckWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return len(p), nil
}

// A server whose logger cannot be made the default, because package log is held
// for good, is stuck there alone: slog.SetDefault is called with no lock of the
// process held, so another server publishes its providers meanwhile.
func TestService_StuckDefaultLoggerDoesNotBlockAnotherServersPublication(t *testing.T) {
	setGlobals(t)
	writer := stuckWriter{make(chan struct{}), make(chan struct{})}
	log.SetOutput(writer)
	go log.Print("holds the lock of package log")
	<-writer.entered

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = true
	cfg.Telemetry.Logging.Backend = backendGlobal
	stuck := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, stuck.PreRun(context.Background()))
	t.Cleanup(func() { _ = stuck.Shutdown(context.Background()) })
	stuckDone := make(chan struct{})
	go func() { defer close(stuckDone); stuck.Publish(context.Background()) }()
	time.Sleep(200 * time.Millisecond) // it is in SetDefault by now

	other, published := quietService(), new(atomic.Bool)
	other.afterPreRun(kindPropagator, func() func() { published.Store(true); return func() {} })
	otherDone := make(chan struct{})
	go func() { defer close(otherDone); other.Publish(context.Background()) }()

	select {
	case <-otherDone:
		assert.True(t, published.Load())
	case <-time.After(5 * time.Second):
		t.Error("a server stuck in slog.SetDefault blocks the publication of another")
	}
	close(writer.release)
	<-stuckDone
	<-otherDone
}

const handlerChild = "NETGEX_REENTRANT_HANDLER_CHILD"

// OpenTelemetry binds the instruments taken before anything was set when a provider
// is first set, and reports an invalid one to the error handler of the application
// there, with its own lock held. A handler that calls OpenTelemetry again waits for
// that lock for good: the setter never returns. That deadlock is OpenTelemetry's
// own, and stays there: no lock of netgex is held while a global is set, so another
// server publishes and the server that is stuck still shuts down. It runs in a
// process of its own, which is left with OpenTelemetry stuck.
func TestService_ReentrantErrorHandlerDeadlocksOnlyOpenTelemetry(t *testing.T) {
	if os.Getenv(handlerChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestService_ReentrantErrorHandlerDeadlocksOnlyOpenTelemetry$",
			"-test.count=1", "-test.v", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), handlerChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestService_ReentrantErrorHandlerDeadlocksOnlyOpenTelemetry ",
			"the child did not run the test")
		return
	}

	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { otel.Meter("reentrant") }))
	_, _ = otel.Meter("package").Int64Counter("an invalid name") // buffered until a provider is set

	stuck := otelService(t)
	stuckDone := make(chan struct{})
	go func() { defer close(stuckDone); stuck.Publish(context.Background()) }()
	select {
	case <-stuckDone:
		t.Fatal("OpenTelemetry did not wait: the test proves nothing")
	case <-time.After(500 * time.Millisecond):
	}

	if assert.True(t, globalsMu.TryLock(), "the lock of the publications is held by a setter of a global") {
		globalsMu.Unlock()
	}
	if assert.True(t, stuck.mu.TryLock(), "the lock of the service is held by a setter of a global") {
		stuck.mu.Unlock()
	}

	other, published := quietService(), new(atomic.Bool)
	other.afterPreRun(kindPropagator, func() func() { published.Store(true); return func() {} })
	otherDone := make(chan struct{})
	go func() { defer close(otherDone); other.Publish(context.Background()) }()
	select {
	case <-otherDone:
		assert.True(t, published.Load())
	case <-time.After(5 * time.Second):
		t.Fatal("a server stuck in OpenTelemetry blocks the publication of another")
	}

	shutdown := make(chan error, 1)
	go func() { shutdown <- stuck.Shutdown(context.Background()) }()
	select {
	case err := <-shutdown:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a server stuck in OpenTelemetry cannot be shut down")
	}
}

// The tracer and the meter of the process keep their scope: what a caller does to the
// options or the attributes it passed, once it has the tracer, does not change it.
func TestProcessProviders_HandlesKeepTheirScopeWhenTheCallerReusesItsOptions(t *testing.T) {
	setGlobals(t)
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer publishTracerProvider(tp)()
	defer publishMeterProvider(mp)()

	attrs := []attribute.KeyValue{attribute.String("scope", "mine")}
	traceOpts := []trace.TracerOption{trace.WithInstrumentationVersion("1.0.0"), trace.WithInstrumentationAttributes(attrs...)}
	meterOpts := []metric.MeterOption{metric.WithInstrumentationVersion("1.0.0"), metric.WithInstrumentationAttributes(attrs...)}
	tracer := process.tracer.Tracer("scoped", traceOpts...)
	meter := process.meter.Meter("scoped", meterOpts...)

	// The caller reuses everything it passed
	traceOpts[0] = trace.WithInstrumentationVersion("2.0.0")
	meterOpts[0] = metric.WithInstrumentationVersion("2.0.0")
	attrs[0] = attribute.String("scope", "changed")

	_, span := tracer.Start(context.Background(), "span")
	span.End()
	counter, err := meter.Int64Counter("calls")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)

	ended := recorder.Ended()
	require.Len(t, ended, 1)
	scope := ended[0].InstrumentationScope()
	assert.Equal(t, "1.0.0", scope.Version)
	assert.Equal(t, attribute.NewSet(attribute.String("scope", "mine")), scope.Attributes)

	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))
	require.Len(t, collected.ScopeMetrics, 1)
	assert.Equal(t, "1.0.0", collected.ScopeMetrics[0].Scope.Version)
	assert.Equal(t, attribute.NewSet(attribute.String("scope", "mine")), collected.ScopeMetrics[0].Scope.Attributes)
}

// A tracer with instrumentation attributes is used from many goroutines at once, while
// the caller reuses the attributes it passed: no data race.
func TestProcessTracer_ConcurrentStartWithInstrumentationAttributes(t *testing.T) {
	setGlobals(t)
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	defer publishTracerProvider(tp)()

	attrs := []attribute.KeyValue{attribute.String("a", "1"), attribute.String("b", "2")}
	tracer := process.tracer.Tracer("concurrent", trace.WithInstrumentationAttributes(attrs...))

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				_, span := tracer.Start(context.Background(), "span")
				span.End()
			}
		}()
	}
	for i := range 200 {
		attrs[i%2] = attribute.String("reused", "yes")
	}
	wg.Wait()
}

// The servers of a process make their loggers the default one at a time: two that start
// together do not interleave in slog.SetDefault. The lock that does it is held for
// nothing else, and never with the lock of the publications, so a server stuck there
// blocks no publication.
func TestService_DefaultLoggersAreSetOneAtATime(t *testing.T) {
	setGlobals(t)
	var inside, overlapped atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	original := slogSetDefault
	slogSetDefault = func(logger *slog.Logger) {
		if inside.Add(1) > 1 {
			overlapped.Add(1)
		}
		entered <- struct{}{}
		<-release
		inside.Add(-1)
		original(logger)
	}
	t.Cleanup(func() { slogSetDefault = original })

	newService := func() *Service {
		cfg := config.NewConfig()
		cfg.Telemetry.Logging.Enabled = true
		cfg.Telemetry.Logging.Backend = backendGlobal
		s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
		require.NoError(t, s.PreRun(context.Background()))
		t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
		return s
	}
	first, second := newService(), newService()
	var wg sync.WaitGroup
	for _, s := range []*Service{first, second} {
		wg.Add(1)
		go func() { defer wg.Done(); s.Publish(context.Background()) }()
	}

	<-entered
	select {
	case <-entered:
		t.Error("two servers were in slog.SetDefault at once")
	case <-time.After(300 * time.Millisecond):
	}
	if assert.True(t, globalsMu.TryLock(), "the lock of the publications is held while the default logger is set") {
		globalsMu.Unlock()
	}
	if setDefaultMu.TryLock() {
		setDefaultMu.Unlock()
		t.Error("the lock of the default logger is not held by the server in slog.SetDefault")
	}
	other, published := quietService(), new(atomic.Bool)
	other.afterPreRun(kindPropagator, func() func() { published.Store(true); return func() {} })
	other.Publish(context.Background())
	assert.True(t, published.Load(), "a publication waited for the default logger")
	close(release)
	wg.Wait()
	assert.Zero(t, overlapped.Load(), "two servers were in slog.SetDefault at once")
}

// A tracer without instrumentation attributes costs a span no allocation beyond the
// SDK's own: the options for the SDK's tracer are built once, not on every call. With
// attributes, a copy of them is the one more.
func TestProcessTracer_StartAllocatesNoMoreThanTheSDK(t *testing.T) {
	setGlobals(t)
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	defer publishTracerProvider(tp)()

	start := func(tracer trace.Tracer) float64 {
		return testing.AllocsPerRun(200, func() {
			_, span := tracer.Start(context.Background(), "span")
			span.End()
		})
	}
	plain := process.tracer.Tracer("plain", trace.WithInstrumentationVersion("1"), trace.WithSchemaURL("https://example.test/1"))
	sdk := tp.Tracer("plain", trace.WithInstrumentationVersion("1"), trace.WithSchemaURL("https://example.test/1"))
	assert.LessOrEqual(t, start(plain), start(sdk), "the process-wide tracer allocates more than the SDK's")
}

// publisher is a service that publishes a tracer provider and a meter provider.
func publisher(tp trace.TracerProvider, mp metric.MeterProvider) *Service {
	s := quietService()
	s.afterPreRun(kindTracer, func() func() { return publishTracerProvider(tp) })
	s.afterPreRun(kindMeter, func() func() { return publishMeterProvider(mp) })
	return s
}

// Only what a server published is installed: one that publishes nothing global
// writes no global, which another server may have been about to set differently.
func TestService_PublishInstallsOnlyWhatTheServerPublished(t *testing.T) {
	known := setGlobals(t)
	s := quietService()
	s.afterPreRun(kindMeter, func() func() { return publishMeterProvider(sdkmetric.NewMeterProvider()) })
	s.Publish(context.Background())

	assert.Same(t, process.meter, otel.GetMeterProvider())
	assert.Same(t, known.tracer, otel.GetTracerProvider(), "a tracer provider that was not published was installed")
	assert.Equal(t, known.propagator, otel.GetTextMapPropagator(), "a propagator that was not published was installed")
	require.NoError(t, s.Shutdown(context.Background()))
}

// The workers of a server take their instruments from the process-wide meter
// provider, which follows the server that published last: this is the model. A server
// that published before is not recorded by it while the later one runs, and is again
// once the later one stops.
func TestService_WorkersTakeTheInstrumentsOfTheServerThatPublishedLast(t *testing.T) {
	setGlobals(t)
	readerA, readerB := sdkmetric.NewManualReader(), sdkmetric.NewManualReader()
	a := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerA)))
	b := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerB)))
	a.Publish(context.Background())
	b.Publish(context.Background()) // before the worker of a takes its instrument

	counter, err := otel.Meter("worker").Int64Counter("worker_total")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)
	assert.Equal(t, 1, countOf(t, readerB, "worker_total"), "the instrument is not the one of the server that published last")
	assert.Equal(t, 0, countOf(t, readerA, "worker_total"))

	require.NoError(t, b.Shutdown(context.Background()))
	counter, err = otel.Meter("worker").Int64Counter("worker_total")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)
	assert.Equal(t, 1, countOf(t, readerA, "worker_total"), "the first server did not get the globals back")
	require.NoError(t, a.Shutdown(context.Background()))
}

func countOf(t *testing.T, reader sdkmetric.Reader, name string) int {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == name {
				total := 0
				for _, p := range sum.DataPoints {
					total += int(p.Value)
				}
				return total
			}
		}
	}
	return 0
}

// A tracer and a meter kept from a time when no server ran record when one runs
// again: they follow, whatever the delegate was when they were taken.
func TestService_TracerAndMeterKeptWhileNoServerRanFollowTheNextOne(t *testing.T) {
	setGlobals(t)
	first := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	first.Publish(context.Background())
	require.NoError(t, first.Shutdown(context.Background())) // no server runs now

	tracer := otel.GetTracerProvider().Tracer("kept")
	meter := otel.GetMeterProvider().Meter("kept")

	recorder, reader := tracetest.NewSpanRecorder(), sdkmetric.NewManualReader()
	next := publisher(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)),
		sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	next.Publish(context.Background())

	_, span := tracer.Start(context.Background(), "after")
	span.End()
	assert.Len(t, recorder.Ended(), 1, "a tracer kept while no server ran does not record")
	counter, err := meter.Int64Counter("kept_total")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)
	assert.Equal(t, 1, countOf(t, reader, "kept_total"), "a meter kept while no server ran does not record")
	require.NoError(t, next.Shutdown(context.Background()))
}

// collectable is a tracer provider that is large enough to be tracked by the collector.
type collectable struct {
	trace.TracerProvider
	pad [256]byte //nolint:unused // makes the value big enough to be tracked by the collector
}

// Tracer returns a tracer that holds the provider, as the tracers of the SDK do.
func (c *collectable) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return &holdingTracer{provider: c}
}

type holdingTracer struct {
	tracenoop.Tracer
	provider *collectable
}

const replayChild = "NETGEX_REPLAY_CHILD"

// A package that takes meters, and instruments from them, before any provider is set
// has them handed to the first provider that is: once, in the setter, and the
// instruments the provider refuses go to the error handler of the application. The
// handover goes through the wrappers of netgex and reaches the SDK for every one, two
// meters with invalid instruments among them included. It runs in a process of its
// own, because only the first provider ever set takes the handover.
func TestService_InstrumentsTakenBeforeTheProviderIsSetAreHandedOver(t *testing.T) {
	if os.Getenv(replayChild) == "" {
		reexec(t, "TestService_InstrumentsTakenBeforeTheProviderIsSetAreHandedOver", replayChild)
		return
	}

	var handled atomic.Int32
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { handled.Add(1) }))

	// Two meters, each with invalid instruments and valid ones, which are in a map:
	// the order the handover goes in is not the order they were made
	var valid []metric.Int64Counter
	for _, scope := range []string{"one", "two"} {
		meter := otel.Meter(scope)
		for i := range 6 {
			_, _ = meter.Int64Counter(fmt.Sprintf("an invalid name %d", i))
			counter, err := meter.Int64Counter(fmt.Sprintf("valid_%s_%d", scope, i))
			require.NoError(t, err)
			valid = append(valid, counter)
		}
	}

	// An observable instrument and its callback, taken before the provider is set, are
	// handed over too, through the wrappers of netgex
	observed, err := otel.Meter("observed").Int64ObservableGauge("observed_before_gauge")
	require.NoError(t, err)
	_, err = otel.Meter("observed").RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(observed, 5)
		return nil
	}, observed)
	require.NoError(t, err)

	reader := sdkmetric.NewManualReader()
	s := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	s.Publish(context.Background())
	gauge, ok := gaugeOf(t, reader, "observed_before_gauge")
	assert.True(t, ok, "the observable instrument taken before the provider was set reports nothing")
	assert.EqualValues(t, 5, gauge)
	for _, counter := range valid {
		counter.Add(context.Background(), 1)
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	names := map[string]bool{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			names[m.Name] = true
		}
	}
	assert.Len(t, names, len(valid)+1, "instruments taken before the provider was set were left disconnected: %v", names)
	assert.Positive(t, handled.Load(), "the handler of the application was not called, which this test needs")
}

// reexec runs the test in a process of its own, and checks it passed there.
func reexec(t *testing.T, name, env string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+name+"$", "-test.count=1", "-test.v", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), env+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: "+name+" ", "the child did not run the test")
}

// gaugeOf collects the value a gauge reports, and false when it reports none.
func gaugeOf(t *testing.T, reader sdkmetric.Reader, name string) (int64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == name && len(g.DataPoints) > 0 {
				return g.DataPoints[0].Value, true
			}
		}
	}
	return 0, false
}

// fakeMeterProvider is a meter provider that is large enough to be tracked by the
// collector.
type fakeMeterProvider struct {
	metric.MeterProvider
	pad [256]byte //nolint:unused // makes the value big enough to be tracked by the collector
}

// Meter returns a meter that holds the provider, as the meters of the SDK do.
func (f *fakeMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return &holdingMeter{provider: f}
}

type holdingMeter struct {
	metricnoop.Meter
	provider *fakeMeterProvider
}

// A tracer or a meter that is held while no server runs keeps no provider of a
// server that has stopped alive.
func TestHandles_IdleHandlesDoNotKeepAStoppedServersProvidersAlive(t *testing.T) {
	setGlobals(t)
	tp := &collectable{TracerProvider: tracenoop.NewTracerProvider()}
	mp := &fakeMeterProvider{MeterProvider: metricnoop.NewMeterProvider()}
	weakTracer, weakMeter := weak.Make(tp), weak.Make(mp)

	retireTracer, retireMeter := publishTracerProvider(tp), publishMeterProvider(mp)
	tracer := process.tracer.Tracer("held")
	meter := process.meter.Meter("held")
	_, span := tracer.Start(context.Background(), "while it runs") // a handle that was used
	span.End()
	_, err := meter.Int64Counter("held_total")
	require.NoError(t, err)

	retireTracer()
	retireMeter()
	for range 5 {
		runtime.GC()
	}
	assert.Nil(t, weakTracer.Value(), "an idle tracer keeps the tracer provider of a stopped server alive")
	assert.Nil(t, weakMeter.Value(), "an idle meter keeps the meter provider of a stopped server alive")
	runtime.KeepAlive(tracer)
	runtime.KeepAlive(meter)
}

// BenchmarkProcessTracerStart measures a span through the process-wide tracer, which
// asks the current provider for its tracer on every call, against the SDK's own.
func BenchmarkProcessTracerStart(b *testing.B) {
	provider := sdktrace.NewTracerProvider()
	b.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	b.Run("sdk", func(b *testing.B) {
		tracer := provider.Tracer("bench")
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, span := tracer.Start(context.Background(), "span")
				span.End()
			}
		})
	})
	b.Run("process", func(b *testing.B) {
		retire := publishTracerProvider(provider)
		b.Cleanup(retire)
		tracer := process.tracer.Tracer("bench")
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, span := tracer.Start(context.Background(), "span")
				span.End()
			}
		})
	})
}

// A prepared service has not touched the process-wide providers: they are made
// the process-wide ones by Publish, which the server calls once every one of its
// processes has been prepared.
func TestService_PublishMakesTheProvidersGlobal(t *testing.T) {
	setGlobals(t)
	tracer := tracenoop.NewTracerProvider()
	otel.SetTracerProvider(tracer)
	otel.SetMeterProvider(metricnoop.NewMeterProvider())

	s, _ := startTracing(t, true)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	assert.Equal(t, tracer, otel.GetTracerProvider(), "PreRun replaced the tracer provider")

	s.Publish(context.Background())
	assert.NotEqual(t, tracer, otel.GetTracerProvider(), "Publish did not replace it")
}
