package telemetry

import (
	"context"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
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
	meter      any
	propagator propagation.TextMapPropagator
	logger     *slog.Logger
	logWriter  io.Writer
	logFlags   int
}

// setGlobals puts known providers in place of the process-wide ones and returns
// them, with the means to put whatever was there before back.
func setGlobals(t *testing.T) globals {
	t.Helper()
	before := globals{
		tracer: otel.GetTracerProvider(), propagator: otel.GetTextMapPropagator(),
		logger: slog.Default(), logWriter: log.Writer(), logFlags: log.Flags(),
	}
	meter := otel.GetMeterProvider()
	t.Cleanup(func() {
		otel.SetTracerProvider(before.tracer)
		otel.SetMeterProvider(meter)
		otel.SetTextMapPropagator(before.propagator)
		slog.SetDefault(before.logger)
		log.SetOutput(before.logWriter)
		log.SetFlags(before.logFlags)
	})

	known := globals{
		tracer:     newMarked(),
		propagator: propagation.Baggage{},
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	otel.SetTracerProvider(known.tracer)
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	known.meter = otel.GetMeterProvider()
	otel.SetTextMapPropagator(known.propagator)
	slog.SetDefault(known.logger)
	known.logWriter, known.logFlags = log.Writer(), log.Flags()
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
	cfg.Telemetry.OTEL.Endpoint = strings.TrimPrefix(endpoint.URL, "http://")
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s
}

// What a service publishes it gives back when it stops: whatever ends a run, a
// process that failed a moment after the publication, the process does not
// keep providers that have been stopped.
func TestService_ShutdownGivesTheGlobalsBack(t *testing.T) {
	known := setGlobals(t)
	s := otelService(t)

	s.Publish()
	require.NotSame(t, known.tracer, otel.GetTracerProvider(), "Publish did not replace the tracer provider")
	require.NotEqual(t, known.meter, otel.GetMeterProvider(), "Publish did not replace the meter provider")
	require.NotEqual(t, known.propagator, otel.GetTextMapPropagator(), "Publish did not replace the propagator")
	require.NotSame(t, known.logger, slog.Default(), "Publish did not replace the default logger")

	require.NoError(t, s.Shutdown(context.Background()))

	assert.Same(t, known.tracer, otel.GetTracerProvider(), "the tracer provider was not given back")
	assert.Equal(t, known.meter, otel.GetMeterProvider(), "the meter provider was not given back")
	assert.Equal(t, known.propagator, otel.GetTextMapPropagator(), "the propagator was not given back")
	assert.Same(t, known.logger, slog.Default(), "the default logger was not given back")
	assert.Equal(t, known.logWriter, log.Writer(), "the log package still writes to the logger of the stopped server")
	assert.Equal(t, known.logFlags, log.Flags(), "the log package kept the flags set with the logger")
}

// A service that was never published has nothing to give back, and does not
// touch what is there.
func TestService_ShutdownWithoutPublishLeavesTheGlobalsAlone(t *testing.T) {
	known := setGlobals(t)
	s := otelService(t)

	require.NoError(t, s.Shutdown(context.Background()))

	assert.Same(t, known.tracer, otel.GetTracerProvider())
	assert.Same(t, known.logger, slog.Default())
}

// spyingStop records which tracer provider is the global one at the moment it is
// stopped, and stops the provider it stands for.
type spyingStop struct {
	provider interface{ Shutdown(context.Context) error }
	global   trace.TracerProvider
}

func (s *spyingStop) Shutdown(ctx context.Context) error {
	s.global = otel.GetTracerProvider()
	return s.provider.Shutdown(ctx)
}

// The process gets its providers back before the ones it was using stop: a
// global that points at a provider being stopped is what the whole thing is about.
func TestService_GlobalsAreGivenBackBeforeTheProvidersStop(t *testing.T) {
	known := setGlobals(t)
	s := otelService(t)
	s.Publish()
	published := otel.GetTracerProvider()
	require.NotSame(t, known.tracer, published)

	spy := &spyingStop{provider: s.tracer}
	s.tracer = spy
	require.NoError(t, s.Shutdown(context.Background()))

	assert.Same(t, known.tracer, spy.global, "the tracer provider was still the global one when it was stopped")
}

// What the application set in the meantime is the application's.
func TestService_GlobalsTheApplicationSetItselfAreLeftAlone(t *testing.T) {
	setGlobals(t)
	s := otelService(t)
	s.Publish()

	own, ownLogger := newMarked(), slog.New(slog.NewTextHandler(io.Discard, nil))
	otel.SetTracerProvider(own)
	slog.SetDefault(ownLogger)
	require.NoError(t, s.Shutdown(context.Background()))

	assert.Same(t, own, otel.GetTracerProvider(), "the application's tracer provider was replaced")
	assert.Same(t, ownLogger, slog.Default(), "the application's logger was replaced")
}

// Two servers of one process stopped in the order they were started: the one
// that stops last does not give the process back the provider of the one that
// stopped before it.
func TestService_ServersStoppedOutOfOrderDoNotRestoreAStoppedProvider(t *testing.T) {
	known := setGlobals(t)
	first, second := otelService(t), otelService(t)
	first.Publish()
	second.Publish()
	require.Same(t, second.traces, otel.GetTracerProvider())

	require.NoError(t, first.Shutdown(context.Background()))
	assert.Same(t, second.traces, otel.GetTracerProvider(), "the second server lost the global provider")

	require.NoError(t, second.Shutdown(context.Background()))
	assert.Same(t, known.tracer, otel.GetTracerProvider(), "the process got a stopped provider back")
	assert.Same(t, known.logger, slog.Default(), "the process got a stopped logger back")
}

// ... and in the opposite order, each gives back what the other one left.
func TestService_ServersStoppedInReverseOrderGiveBackTheEarlierOne(t *testing.T) {
	known := setGlobals(t)
	first, second := otelService(t), otelService(t)
	first.Publish()
	second.Publish()

	require.NoError(t, second.Shutdown(context.Background()))
	assert.Same(t, first.traces, otel.GetTracerProvider(), "the first server's provider is not global again")

	require.NoError(t, first.Shutdown(context.Background()))
	assert.Same(t, known.tracer, otel.GetTracerProvider())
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

func quietService() *Service {
	return NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), config.NewConfig(), prometheus.NewRegistry())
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
