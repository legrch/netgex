package telemetry

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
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
	assert.True(t, globalsMu.TryLock(), "a lock of the publications is held by a setter of a global")
	globalsMu.Unlock()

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
	go first.Publish(context.Background())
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
}

// A setter that does not return, by a panic of the error handler of the
// application, does not leave the object marked as installed: the next server writes it.
func TestService_FailedInstallationIsTriedAgainByTheNextServer(t *testing.T) {
	setGlobals(t)
	original := setMeterProvider
	t.Cleanup(func() { setMeterProvider = original })
	setMeterProvider = func(metric.MeterProvider) { panic("error handler") }

	first := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	require.PanicsWithValue(t, "error handler", func() { first.Publish(context.Background()) })
	require.NoError(t, first.Shutdown(context.Background()))

	setMeterProvider = original
	second := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	second.Publish(context.Background())
	assert.Same(t, process.meter, otel.GetMeterProvider(), "the object was taken for installed after the setter panicked")
	require.NoError(t, second.Shutdown(context.Background()))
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
