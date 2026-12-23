package telemetry

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
)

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

		assert.Equal(t, installAbandoned, testkit.Receive(t, claimerResult))
		assert.Equal(t, installed, testkit.Receive(t, waiterResult))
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
