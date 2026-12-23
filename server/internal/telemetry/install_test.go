package telemetry

import (
	"context"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/legrch/netgex/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// publisher is a service that publishes a tracer provider and a meter provider.
func publisher(tp trace.TracerProvider, mp metric.MeterProvider) *Service {
	s := quietService()
	s.afterPreRun(kindTracer, func() func() { return publishTracerProvider(tp) })
	s.afterPreRun(kindMeter, func() func() { return publishMeterProvider(mp) })
	return s
}

// holdMeterSetter replaces the setter of the global meter provider with one that
// stops where it is until released, and returns the channel that tells it is there.
func holdMeterSetter(t *testing.T) (entered <-chan struct{}, release func()) {
	t.Helper()
	original := setMeterProvider
	in, out := make(chan struct{}), make(chan struct{})
	var once sync.Once
	setMeterProvider = func(mp metric.MeterProvider) {
		once.Do(func() { close(in); <-out })
		original(mp)
	}
	var released sync.Once
	release = func() { released.Do(func() { close(out) }) }
	t.Cleanup(func() { release(); setMeterProvider = original })
	return in, release
}

// A server that needs a global another is still writing does not return from
// Publish, so that its workers do not start, until it is written: they would take
// their instruments from OpenTelemetry's default provider, not from the process-wide
// one. No lock of netgex is held meanwhile.
func TestService_SecondPublisherWaitsForTheInstallationToFinish(t *testing.T) {
	setGlobals(t)
	entered, release := holdMeterSetter(t)

	first := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	second := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	var wg sync.WaitGroup
	wg.Add(2)
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	go func() { defer wg.Done(); first.Publish(context.Background()); close(firstDone) }()
	<-entered
	go func() { defer wg.Done(); second.Publish(context.Background()); close(secondDone) }()

	select {
	case <-secondDone:
		t.Fatal("a server returned from Publish while the global meter provider was still being installed")
	case <-time.After(300 * time.Millisecond):
	}
	if assert.True(t, globalsMu.TryLock(), "a lock of the publications is held by a setter of a global") {
		globalsMu.Unlock()
	}

	release()
	for _, done := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Publish did not return once the installation had finished")
		}
	}
	wg.Wait()
	assert.Same(t, process.meter, otel.GetMeterProvider(), "the global meter provider is not the one of netgex")
	require.NoError(t, first.Shutdown(context.Background()))
	require.NoError(t, second.Shutdown(context.Background()))
}

// A server that waits for an installation gives up when its context ends, and
// leaves nothing published.
func TestService_PublisherWaitingForTheInstallationGivesUpWithItsContext(t *testing.T) {
	setGlobals(t)
	entered, release := holdMeterSetter(t)

	first := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	firstDone := make(chan struct{})
	go func() { defer close(firstDone); first.Publish(context.Background()) }()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	waiting := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	done := make(chan struct{})
	go func() { defer close(done); waiting.Publish(ctx) }()
	select {
	case <-done:
		t.Fatal("Publish returned while it had to wait")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish did not give up when its context ended")
	}
	waiting.mu.Lock()
	assert.Empty(t, waiting.retire, "what the abandoned publication published is still published")
	waiting.mu.Unlock()
	release()
	<-firstDone // the first publisher is over before the globals are put back
	require.NoError(t, first.Shutdown(context.Background()))
}

// A setter that does not return leaves the object marked as failed, and is not tried
// again: the servers that follow find it done, and run with their own providers only.
func TestService_FailedInstallationIsNotRepeated(t *testing.T) {
	setGlobals(t)
	original := setMeterProvider
	t.Cleanup(func() { setMeterProvider = original })
	var attempts atomic.Int32
	setMeterProvider = func(metric.MeterProvider) { attempts.Add(1); panic("the setter") }

	first := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	require.PanicsWithValue(t, "the setter", func() { first.Publish(context.Background()) })
	require.NoError(t, first.Shutdown(context.Background()))
	assert.True(t, process.meter.install.Load().failed.Load(), "the installation is not marked as failed")

	second := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	returned := make(chan struct{})
	go func() { defer close(returned); second.Publish(context.Background()) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("a server waits for an installation that failed")
	}
	assert.EqualValues(t, 1, attempts.Load(), "a setter that failed was tried again")
	assert.Same(t, process.meter.noop, process.meter.current.Load(),
		"a server that found the installation failed left its meter provider published in the slot")
	second.mu.Lock()
	assert.Len(t, second.retire, 1, "only the tracer provider, whose installation worked, is published")
	second.mu.Unlock()
	require.NoError(t, second.Shutdown(context.Background()))
}

// The server that is installing is the one that is current while OpenTelemetry hands
// over what was taken before any provider was set, and a server that waits for it
// and is abandoned was never current, so it takes none of it.
func TestService_AbandonedWaiterIsNeverCurrentWhileTheHandoverRuns(t *testing.T) {
	setGlobals(t)
	original := setMeterProvider
	t.Cleanup(func() { setMeterProvider = original })
	in, out := make(chan struct{}), make(chan struct{})
	var currentAtHandover atomic.Pointer[delegate[metric.MeterProvider]]
	setMeterProvider = func(mp metric.MeterProvider) {
		close(in)
		<-out
		currentAtHandover.Store(process.meter.current.Load()) // what the handover would create instruments with
		original(mp)
	}

	installerProvider := sdkmetric.NewMeterProvider()
	installer := publisher(tracenoop.NewTracerProvider(), installerProvider)
	installerDone := make(chan struct{})
	go func() { defer close(installerDone); installer.Publish(context.Background()) }()
	<-in

	ctx, cancel := context.WithCancel(context.Background())
	waiter := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	waiterDone := make(chan struct{})
	go func() { defer close(waiterDone); waiter.Publish(ctx) }()
	time.Sleep(100 * time.Millisecond) // it waits
	assert.Same(t, metric.MeterProvider(installerProvider), process.meter.current.Load().value,
		"a server that waits for the installation is current before it is over")
	cancel()
	<-waiterDone
	close(out)
	<-installerDone

	assert.Same(t, metric.MeterProvider(installerProvider), currentAtHandover.Load().value,
		"the handover ran with the provider of a server that was not the installer")
	require.NoError(t, installer.Shutdown(context.Background()))
	require.NoError(t, waiter.Shutdown(context.Background()))
}

// A server whose context has ended claims no installation and waits for none, also
// when the one it waited for ends at the moment the context does.
func TestSlot_NoNewWorkAfterCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("before claiming", func(t *testing.T) {
		s := newSlot[trace.TracerProvider](tracenoop.NewTracerProvider())
		var called atomic.Bool
		var published atomic.Bool
		got := s.ensureInstalled(canceled, func() bool { published.Store(true); return true }, func() { called.Store(true) })
		assert.Equal(t, installAbandoned, got)
		assert.False(t, called.Load(), "a setter was called for a server that has gone")
		assert.False(t, published.Load(), "a delegate was published for a server that has gone")
		assert.False(t, s.install.Load().claimed.Load(), "an installation was claimed for a server that has gone")
	})

	t.Run("after waking from a wait", func(t *testing.T) {
		// The installation ends and the context has ended by the time the waiter looks:
		// it does not report a start that goes on. The context here is one whose end is
		// seen by Err alone, so that it is the installation that wakes the waiter
		s := newSlot[trace.TracerProvider](tracenoop.NewTracerProvider())
		inst := s.install.Load()
		inst.claimed.Store(true)
		ctx := &silentlyEnding{}
		result := make(chan installResult, 1)
		var published atomic.Bool
		go func() {
			result <- s.ensureInstalled(ctx, func() bool { published.Store(true); return true }, func() {})
		}()
		time.Sleep(50 * time.Millisecond) // it waits
		ctx.end()
		close(inst.done)
		select {
		case went := <-result:
			assert.Equal(t, installAbandoned, went, "a server whose context ended while it waited went on")
			assert.False(t, published.Load(), "a server whose context ended while it waited published")
		case <-time.After(5 * time.Second):
			t.Fatal("the waiter did not wake")
		}
	})
}

// endingAfterClaim is a context that is alive for its first look and ended for every
// look after it, the second of which, when gate is set, waits for the gate: the
// context of a server that is canceled between the check before it claims the
// installation and the check after.
type endingAfterClaim struct {
	looks atomic.Int32
	gate  chan struct{}
}

func (*endingAfterClaim) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*endingAfterClaim) Done() <-chan struct{}       { return nil }
func (*endingAfterClaim) Value(any) any               { return nil }
func (c *endingAfterClaim) Err() error {
	switch looks := c.looks.Add(1); {
	case looks == 1:
		return nil
	case looks == 2 && c.gate != nil:
		<-c.gate
	}
	return context.Canceled
}

// A server whose context ends after it claimed the installation gives the claim back
// without publishing or writing anything: what OpenTelemetry would hand over would
// be bound to a provider that is about to stop. The next server claims it, and one
// that was waiting for the first takes over.
func TestSlot_ClaimerThatIsCanceledGivesTheInstallationBack(t *testing.T) {
	t.Run("the next server claims it", func(t *testing.T) {
		s := newSlot[trace.TracerProvider](tracenoop.NewTracerProvider())
		var published, written atomic.Bool

		got := s.ensureInstalled(&endingAfterClaim{}, func() bool { published.Store(true); return true }, func() { written.Store(true) })

		assert.Equal(t, installAbandoned, got)
		assert.False(t, published.Load(), "a delegate was published for a server that had gone")
		assert.False(t, written.Load(), "a global was written for a server that had gone")
		assert.False(t, s.install.Load().claimed.Load(), "the installation stayed claimed")

		var nextPublished, nextWritten atomic.Bool
		got = s.ensureInstalled(context.Background(), func() bool { nextPublished.Store(true); return true }, func() { nextWritten.Store(true) })
		assert.Equal(t, installed, got)
		assert.True(t, nextPublished.Load() && nextWritten.Load(), "the next server did not install")
	})

	t.Run("a waiter takes over", func(t *testing.T) {
		s := newSlot[trace.TracerProvider](tracenoop.NewTracerProvider())
		claimer := &endingAfterClaim{gate: make(chan struct{})}
		claimerResult := make(chan installResult, 1)
		var claimerPublished atomic.Bool
		go func() {
			claimerResult <- s.ensureInstalled(claimer, func() bool { claimerPublished.Store(true); return true }, func() {})
		}()
		require.Eventually(t, func() bool { return s.install.Load().claimed.Load() }, 5*time.Second, time.Millisecond)

		var waiterPublished, waiterWrote atomic.Bool
		waiterResult := make(chan installResult, 1)
		go func() {
			waiterResult <- s.ensureInstalled(context.Background(),
				func() bool { waiterPublished.Store(true); return true }, func() { waiterWrote.Store(true) })
		}()
		time.Sleep(100 * time.Millisecond) // it waits for the claimer
		close(claimer.gate)

		assert.Equal(t, installAbandoned, receive(t, claimerResult))
		assert.Equal(t, installed, receive(t, waiterResult))
		assert.False(t, claimerPublished.Load(), "the claimer that had gone published")
		assert.True(t, waiterPublished.Load() && waiterWrote.Load(), "the waiter did not take over")
	})
}

// silentlyEnding is a context that reports its end through Err and never closes Done.
type silentlyEnding struct{ ended atomic.Bool }

func (*silentlyEnding) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*silentlyEnding) Done() <-chan struct{}       { return nil }
func (*silentlyEnding) Value(any) any               { return nil }
func (c *silentlyEnding) end()                      { c.ended.Store(true) }
func (c *silentlyEnding) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

// The context ends while the logger is being made the default: the server that
// finds out retires what it published, and starts nothing.
func TestService_ContextEndedWhileInstallingPublishesNothing(t *testing.T) {
	known := setGlobals(t)
	ctx, cancel := context.WithCancel(context.Background())
	original := setMeterProvider
	t.Cleanup(func() { setMeterProvider = original })
	setMeterProvider = func(mp metric.MeterProvider) { original(mp); cancel() } // ends as it installs

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = true
	cfg.Telemetry.Logging.Backend = backendGlobal
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	s.afterPreRun(kindMeter, func() func() { return publishMeterProvider(sdkmetric.NewMeterProvider()) })

	s.Publish(ctx)

	assert.Same(t, known.logger, slog.Default(), "the default logger was replaced for a server that had gone")
	s.mu.Lock()
	assert.Empty(t, s.retire, "what the abandoned server published is still published")
	s.mu.Unlock()
	assert.Same(t, process.meter.noop, process.meter.current.Load(), "the meter provider of a server that has gone is current")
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

// A delegate that is retired is unlinked from the chain, also when a server that
// published after it is still running: otherwise the providers of every server that
// stopped under a running one stay reachable for as long as it runs.
func TestSlot_RetiredDelegatesAreNotKeptReachable(t *testing.T) {
	setGlobals(t)
	const rounds = 20
	var weaks []weak.Pointer[collectable]
	var retirePrevious func()
	for range rounds {
		p := &collectable{TracerProvider: tracenoop.NewTracerProvider()}
		weaks = append(weaks, weak.Make(p))
		retire := publishTracerProvider(p) // before the previous one stops
		if retirePrevious != nil {
			retirePrevious()
		}
		retirePrevious = retire
	}

	for range 5 {
		runtime.GC()
	}
	var alive atomic.Int32
	for _, w := range weaks[:rounds-1] {
		if w.Value() != nil {
			alive.Add(1)
		}
	}
	assert.Zero(t, alive.Load(), "retired providers are still reachable from the chain of delegates")
	retirePrevious()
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

func observeAs(meter metric.Meter, gauge metric.Int64ObservableGauge, value int64) (metric.Registration, error) {
	return meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(gauge, value)
		return nil
	}, gauge)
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

// An observable instrument belongs to the meter of the server that was current when
// it was created: a callback registered after another server published is registered
// there, and reports.
func TestProcessMeter_CallbackIsRegisteredOnTheMeterThatMadeTheInstrument(t *testing.T) {
	setGlobals(t)
	readerA, readerB := sdkmetric.NewManualReader(), sdkmetric.NewManualReader()
	a := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerA)))
	b := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerB)))
	a.Publish(context.Background())

	meter := otel.GetMeterProvider().Meter("observed")
	gauge, err := meter.Int64ObservableGauge("observed_gauge")
	require.NoError(t, err)
	b.Publish(context.Background()) // before the callback is registered

	reg, err := observeAs(meter, gauge, 7)
	require.NoError(t, err)
	value, ok := gaugeOf(t, readerA, "observed_gauge")
	assert.True(t, ok, "the callback was not registered on the meter that made the instrument")
	assert.EqualValues(t, 7, value)
	_, ok = gaugeOf(t, readerB, "observed_gauge")
	assert.False(t, ok, "the callback was registered on the meter of another server")
	require.NoError(t, reg.Unregister())

	require.NoError(t, b.Shutdown(context.Background()))
	require.NoError(t, a.Shutdown(context.Background()))
}

// One callback cannot observe the instruments of different servers, or of none: it is
// an error, and the registration returned with it can be used.
func TestProcessMeter_CallbackOverInstrumentsOfDifferentDelegatesIsAnError(t *testing.T) {
	setGlobals(t)
	a := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	b := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	meter := process.meter.Meter("mixed")

	idle, err := meter.Int64ObservableGauge("made_while_nothing_ran")
	require.NoError(t, err)
	a.Publish(context.Background())
	gaugeA, err := meter.Int64ObservableGauge("made_under_a")
	require.NoError(t, err)
	b.Publish(context.Background())
	gaugeB, err := meter.Int64ObservableGauge("made_under_b")
	require.NoError(t, err)

	callback := func(context.Context, metric.Observer) error { return nil }
	for name, instruments := range map[string][]metric.Observable{
		"mixed":       {gaugeA, gaugeB},
		"no delegate": {idle},
		"foreign":     {metricnoop.Int64ObservableGauge{}},
	} {
		reg, err := meter.RegisterCallback(callback, instruments...)
		require.Error(t, err, name)
		require.NotNil(t, reg, "%s: a nil registration is returned with the error", name)
		require.NoError(t, reg.Unregister(), name)
	}

	reg, err := meter.RegisterCallback(callback, gaugeA)
	require.NoError(t, err)
	require.NoError(t, reg.Unregister())
	require.NoError(t, b.Shutdown(context.Background()))
	require.NoError(t, a.Shutdown(context.Background()))
}

// One callback cannot observe instruments of meters that differ in more than the name:
// the version, the schema URL and the attributes are part of the scope. It is
// rejected before anything is registered.
func TestProcessMeter_CallbackOverInstrumentsOfDifferentScopesIsRejected(t *testing.T) {
	setGlobals(t)
	reader := sdkmetric.NewManualReader()
	s := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	s.Publish(context.Background())
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	v1 := process.meter.Meter("scoped", metric.WithInstrumentationVersion("1"))
	for name, other := range map[string]metric.Meter{
		"version":    process.meter.Meter("scoped", metric.WithInstrumentationVersion("2")),
		"schema URL": process.meter.Meter("scoped", metric.WithInstrumentationVersion("1"), metric.WithSchemaURL("https://example.test/1")),
		"attributes": process.meter.Meter("scoped", metric.WithInstrumentationVersion("1"),
			metric.WithInstrumentationAttributes(attribute.String("k", "v"))),
	} {
		gauge1, err := v1.Int64ObservableGauge("gauge_" + strings.ReplaceAll(name, " ", "_") + "_1")
		require.NoError(t, err)
		gauge2, err := other.Int64ObservableGauge("gauge_" + strings.ReplaceAll(name, " ", "_") + "_2")
		require.NoError(t, err)

		var called atomic.Int32
		reg, err := v1.RegisterCallback(func(_ context.Context, o metric.Observer) error {
			called.Add(1)
			o.ObserveInt64(gauge1, 1)
			o.ObserveInt64(gauge2, 1)
			return nil
		}, gauge1, gauge2)
		require.Error(t, err, name)
		require.NotNil(t, reg, name)

		// The SDK registers what it accepts of a callback and reports the rest: a
		// callback that was rejected must be one it was never given
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		assert.Zero(t, called.Load(), "%s: a callback that was rejected is installed", name)
		require.NoError(t, reg.Unregister(), name)
	}

	// An instrument that another meter made is not observed by this one, whatever
	// the scope of the rest
	elsewhere, err := process.meter.Meter("elsewhere").Int64ObservableGauge("gauge_elsewhere")
	require.NoError(t, err)
	var elsewhereCalled atomic.Int32
	reg, err := v1.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		elsewhereCalled.Add(1)
		o.ObserveInt64(elsewhere, 1)
		return nil
	}, elsewhere)
	require.Error(t, err, "an instrument of another meter was accepted")
	require.NoError(t, reader.Collect(context.Background(), new(metricdata.ResourceMetrics)))
	assert.Zero(t, elsewhereCalled.Load(), "a callback over the instrument of another meter is installed")
	require.NoError(t, reg.Unregister())

	// The same scope, listed twice over, is one scope
	same, err := process.meter.Meter("scoped", metric.WithInstrumentationVersion("1")).Int64ObservableGauge("gauge_same")
	require.NoError(t, err)
	var called atomic.Int32
	reg, err = v1.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		called.Add(1)
		o.ObserveInt64(same, 1)
		return nil
	}, same)
	require.NoError(t, err)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.EqualValues(t, 1, called.Load())
	require.NoError(t, reg.Unregister())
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

// receive waits for a value, failing the test instead of hanging it.
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived")
		panic("unreachable")
	}
}

// A server that is canceled after it claimed the installation, while it waits for the
// lock of the publications, publishes nothing, and so writes nothing: the claim is
// given back and the next server installs. A write that followed its publication
// regardless would bind what OpenTelemetry hands over to a provider about to stop.
func TestService_CanceledWhileWaitingForThePublicationLockWritesNothing(t *testing.T) {
	setGlobals(t)
	var written atomic.Int32
	original := setTracerProvider
	setTracerProvider = func(tp trace.TracerProvider) { written.Add(1); original(tp) }
	t.Cleanup(func() { setTracerProvider = original })

	canceled := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	globalsMu.Lock() // the claimer is held where it would publish
	held := true
	defer func() {
		if held {
			globalsMu.Unlock()
		}
	}()
	done := make(chan struct{})
	go func() { defer close(done); canceled.Publish(ctx) }()
	require.Eventually(t, func() bool { return process.tracer.install.Load().claimed.Load() },
		5*time.Second, time.Millisecond, "the server did not claim the installation")
	time.Sleep(50 * time.Millisecond) // it is at the lock
	cancel()
	globalsMu.Unlock()
	held = false
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish did not return")
	}

	assert.Zero(t, written.Load(), "a global was written for a server that had gone")
	assert.False(t, process.tracer.install.Load().claimed.Load(), "the installation stayed claimed")
	require.NoError(t, canceled.Shutdown(context.Background()))

	next := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	next.Publish(context.Background())
	assert.EqualValues(t, 1, written.Load(), "the next server did not install the tracer provider")
	assert.Same(t, process.tracer, otel.GetTracerProvider())
	require.NoError(t, next.Shutdown(context.Background()))
}

// An observable instrument the SDK returns with an error, as it does for a name it does
// not accept, is a working one: it is wrapped like any other, and a callback of the
// meter that made it is registered.
func TestProcessMeter_ObservableThatComesWithAnErrorStillRegistersACallback(t *testing.T) {
	setGlobals(t)
	s := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	s.Publish(context.Background())
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	meter := process.meter.Meter("invalid_names")

	i64c, err1 := meter.Int64ObservableCounter("_")
	i64u, err2 := meter.Int64ObservableUpDownCounter("_")
	i64g, err3 := meter.Int64ObservableGauge("_")
	f64c, err4 := meter.Float64ObservableCounter("_")
	f64u, err5 := meter.Float64ObservableUpDownCounter("_")
	f64g, err6 := meter.Float64ObservableGauge("_")
	for _, err := range []error{err1, err2, err3, err4, err5, err6} {
		require.Error(t, err, "the SDK accepted a name it should not; this test needs one it rejects")
	}
	callback := func(context.Context, metric.Observer) error { return nil }
	for name, instrument := range map[string]metric.Observable{
		"int64 counter": i64c, "int64 up-down counter": i64u, "int64 gauge": i64g,
		"float64 counter": f64c, "float64 up-down counter": f64u, "float64 gauge": f64g,
	} {
		require.NotNil(t, instrument, name)
		reg, err := meter.RegisterCallback(callback, instrument)
		require.NoError(t, err, "%s: the callback of the meter that made the instrument was refused", name)
		require.NoError(t, reg.Unregister(), name)
	}
}
