package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/internal/gateway"
	grpcserver "github.com/legrch/netgex/internal/grpc"
)

// collector records what an OTLP exporter sends to it.
type collector struct {
	mu       sync.Mutex
	received bytes.Buffer
}

func (c *collector) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.Copy(&c.received, r.Body)
}

func (c *collector) saw(text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Contains(c.received.String(), text)
}

// The unified OpenTelemetry configuration, set only through the public options
// as examples/otel does, records the spans of calls.
func TestServer_OpenTelemetryRecordsCallSpans(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	r := start(t, WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithServices(calls{func() error { return nil }}))
	conn := dial(t, r.grpcAddress)
	require.NoError(t, callUnary(t, conn))
	require.NoError(t, r.stop(t)) // flushes the spans

	assert.True(t, c.saw(unaryMethod), "the call produced no span")
}

// With the Prometheus backend, a call is counted under its method.
func TestServer_CallMetrics(t *testing.T) {
	r := start(t, WithMetricsBackend("prometheus", ""), WithServices(calls{func() error { return nil }}))
	require.NoError(t, callUnary(t, dial(t, r.grpcAddress)))

	_, body := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, body, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="success"} 1`)
	assert.Contains(t, body, `netgex_grpc_request_duration_seconds_count{method="`+unaryMethod+`"} 1`)
	require.NoError(t, r.stop(t))
}

// WithCallSpans(false) stops the span of every call but leaves the provider up,
// so the spans the application starts itself still reach the collector.
func TestServer_CallSpansCanBeSwitchedOff(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	r := start(t, WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true), WithCallSpans(false),
		WithServices(calls{func() error { return nil }}))
	awaitPublished(t, previous)
	require.NoError(t, callUnary(t, dial(t, r.grpcAddress)))
	_, own := otel.Tracer("application").Start(context.Background(), "span-of-the-application")
	own.End()
	require.NoError(t, r.stop(t)) // flushes the spans

	assert.True(t, c.saw("span-of-the-application"), "the provider is not running")
	assert.False(t, c.saw(unaryMethod), "the call produced a span")
}

// A call that an interceptor of the application rejects, an authentication
// interceptor for one, is still counted and traced: telemetry sits ahead of the
// application's interceptors in the chain.
func TestServer_RejectedCallsAreMeasured(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	reject := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, status.Error(codes.Unauthenticated, "no credentials")
	}
	rejectStream := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
		return status.Error(codes.Unauthenticated, "no credentials")
	}
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	r := start(t, WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithMetricsBackend("prometheus", ""), WithTracingBackend("otlp", strings.TrimPrefix(endpoint.URL, "http://")),
		WithGRPCUnaryInterceptors(reject), WithGRPCStreamInterceptors(rejectStream),
		WithServices(calls{func() error { return nil }}))
	conn := dial(t, r.grpcAddress)
	require.Equal(t, codes.Unauthenticated, status.Code(callUnary(t, conn)))
	require.Equal(t, codes.Unauthenticated, status.Code(callStream(t, conn)))

	_, body := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, body, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="Unauthenticated"} 1`)
	assert.Contains(t, body, `netgex_grpc_stream_requests_total{method="`+streamMethod+`",status="Unauthenticated"} 1`)
	require.NoError(t, r.stop(t)) // flushes the spans
	assert.True(t, c.saw(unaryMethod), "the rejected call produced no span")
	assert.True(t, c.saw(streamMethod), "the rejected stream produced no span")
}

// A panic in an interceptor of the application becomes an Internal error below
// telemetry and request logging: the call has its metric, its span with an error
// status and its completion line, and the panic is counted once.
func TestServer_PanicsInApplicationInterceptorsAreMeasured(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	boom := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) { panic("boom") }
	boomStream := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error { panic("boom") }

	logs := &logBuffer{}
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	r := start(t, WithLogger(logs.logger()), WithRequestLogging(true),
		WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithMetricsBackend("prometheus", ""), WithTracingBackend("otlp", strings.TrimPrefix(endpoint.URL, "http://")),
		WithGRPCUnaryInterceptors(boom), WithGRPCStreamInterceptors(boomStream),
		WithServices(calls{func() error { return nil }}))
	conn := dial(t, r.grpcAddress)
	assertRecovered(t, callUnary(t, conn))
	assertRecovered(t, callStream(t, conn))

	_, body := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, body, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="Internal"} 1`)
	assert.Contains(t, body, `netgex_grpc_stream_requests_total{method="`+streamMethod+`",status="Internal"} 1`)
	assert.Contains(t, body, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 1`, "counted once, not twice and not never")
	assert.Contains(t, body, `netgex_grpc_panics_total{method="`+streamMethod+`"} 1`)

	require.NoError(t, r.stop(t)) // flushes the spans
	assert.True(t, c.saw(unaryMethod), "the call produced no span")
	assert.True(t, c.saw("internal error"), "the span does not carry the error status")

	for _, method := range []string{unaryMethod, streamMethod} {
		assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+method, "code=Internal"),
			"one completion line for %s", method)
		assert.Equal(t, 1, countLines(logs.String(), `msg="panic in interceptor or handler"`, "method="+method),
			"the panic is logged once for %s", method)
	}
}

// countLines counts the log lines that contain every one of the parts.
func countLines(text string, parts ...string) int {
	count := 0
lines:
	for _, line := range strings.Split(text, "\n") {
		for _, part := range parts {
			if !strings.Contains(line, part) {
				continue lines
			}
		}
		count++
	}
	return count
}

// A server that fails to start, over an address that another server holds, has
// prepared its telemetry by then, and must not leave its providers, which are
// about to be stopped, as the process-wide ones: the first server's tracer goes
// on working for the whole process.
func TestServer_FailedStartLeavesTheGlobalProvidersAlone(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)
	collectorAddress := strings.TrimPrefix(endpoint.URL, "http://")

	a := start(t, WithTelemetry(), WithOTEL(collectorAddress, true), WithServices(calls{func() error { return nil }}))
	published := awaitPublished(t, previous)

	// B prepares its telemetry before it fails on the gRPC address of A
	b := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(a.grpcAddress),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithTelemetry(), WithOTEL(collectorAddress, true),
	)
	err := b.Run(context.Background())

	require.ErrorIs(t, err, syscall.EADDRINUSE)
	assert.Same(t, published, otel.GetTracerProvider(), "the failed server replaced the tracer provider")

	_, span := otel.Tracer("application").Start(context.Background(), "span-after-the-failed-start")
	span.End()
	require.NoError(t, a.stop(t)) // flushes the spans
	assert.True(t, c.saw("span-after-the-failed-start"), "the tracer no longer goes through the running server")
}

// awaitPublished waits for a server to make its tracer provider the global one,
// which it does after the listeners accept, and returns it.
func awaitPublished(t *testing.T, previous trace.TracerProvider) trace.TracerProvider {
	t.Helper()
	require.Eventually(t, func() bool { return otel.GetTracerProvider() != previous },
		5*time.Second, 10*time.Millisecond, "the server did not publish its tracer provider")
	return otel.GetTracerProvider()
}

// failingGateway registers on the gRPC server and fails to register on the gateway.
type failingGateway struct{ calls }

func (failingGateway) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return errors.New("cannot register")
}

// Whatever can fail in starting is done before the providers are published: a
// gateway that cannot register its handlers fails the start of the second server,
// and the first one keeps the process-wide providers.
func TestServer_FailedGatewayRegistrationLeavesTheGlobalProvidersAlone(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)
	collectorAddress := strings.TrimPrefix(endpoint.URL, "http://")

	a := start(t, WithTelemetry(), WithOTEL(collectorAddress, true), WithServices(calls{func() error { return nil }}))
	published := awaitPublished(t, previous)

	b := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithTelemetry(), WithOTEL(collectorAddress, true),
		WithServices(failingGateway{calls{func() error { return nil }}}),
	)
	err := b.Run(context.Background())

	require.ErrorContains(t, err, "cannot register")
	assert.Same(t, published, otel.GetTracerProvider(), "the failed server replaced the tracer provider")
	require.NoError(t, a.stop(t))
}

// dialingGateway is a registrar that talks to the gRPC server while it is
// registered, as one that waits for the server's readiness does: it needs the
// server to be serving by then.
type dialingGateway struct {
	calls
	err chan error
}

func (d dialingGateway) RegisterHTTP(_ context.Context, _ *runtime.ServeMux, grpcAddress string, _ []grpc.DialOption) error {
	conn, err := grpc.NewClient(grpcAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err == nil {
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
	}
	d.err <- err
	return err
}

// A registrar may use the gRPC server: the gateway registers once it serves.
func TestServer_GatewayRegistrarCanCallTheGRPCServer(t *testing.T) {
	outcome := make(chan error, 1)
	r := start(t, WithServices(dialingGateway{calls{func() error { return nil }}, outcome}))

	require.NoError(t, receive(t, outcome), "the registrar could not reach the gRPC server")
	require.Eventually(t, func() bool {
		resp, err := noKeepAlive.Get(r.httpURL + "/health") //nolint:noctx // bounded by the client timeout
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond, "the gateway does not serve")
	require.NoError(t, r.stop(t))
}

// A process that fails as soon as the providers are the process-wide ones.
type failingAfterPublish struct {
	published func() bool
	err       error
}

func (failingAfterPublish) PreRun(context.Context) error   { return nil }
func (failingAfterPublish) Shutdown(context.Context) error { return nil }
func (f failingAfterPublish) Run(ctx context.Context) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	// One deadline for the whole wait: a timer made at each poll would never run out
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !f.published() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return errors.New("the providers were not published")
		}
	}
	return f.err
}

// A server that fails the moment its providers have been published does not
// leave the process with providers that have been stopped: they are retired
// before they stop, and what is global once Run returns does nothing. The
// default logger is the configured one to the end, as it always was.
func TestServer_ProcessFailingAfterThePublicationRetiresTheGlobals(t *testing.T) {
	previous, previousLogger := otel.GetTracerProvider(), slog.Default()
	writer, flags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		slog.SetDefault(previousLogger)
		log.SetOutput(writer) // SetDefault redirects the log package, and so undoing it does not
		log.SetFlags(flags)
	})

	endpoint := httptest.NewServer(&collector{})
	t.Cleanup(endpoint.Close)

	failure := errors.New("worker failed")
	var publishedLogger atomic.Pointer[slog.Logger]
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithProcesses(failingAfterPublish{
			published: func() bool {
				if otel.GetTracerProvider() == previous || slog.Default() == previousLogger {
					return false
				}
				publishedLogger.Store(slog.Default())
				return true
			},
			err: failure,
		}),
	)
	srv.cfg.Telemetry.Logging.Enabled = true
	srv.cfg.Telemetry.Logging.Backend = "global"

	// The test must end whatever the server does
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := srv.Run(ctx)

	require.ErrorIs(t, err, failure)
	_, isNoop := otel.GetTracerProvider().Tracer("probe").(tracenoop.Tracer)
	assert.True(t, isNoop, "the process was left with the tracer provider of a stopped server")
	_, isNoop = otel.GetMeterProvider().Meter("probe").(metricnoop.Meter)
	assert.True(t, isNoop, "the process was left with the meter provider of a stopped server")
	assert.Same(t, publishedLogger.Load(), slog.Default(), "the shutdown changed the default logger")
}

// The level of the default logger is the application's own setting, applied at
// the start as it always was, whatever becomes of the start.
func TestServer_LogLevelIsSetAtTheStart(t *testing.T) {
	previous := slog.SetLogLoggerLevel(slog.LevelWarn)
	t.Cleanup(func() { slog.SetLogLoggerLevel(previous) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv := NewServer( // no logger of its own: it takes the default one, and its level
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
	)
	srv.cfg.LogLevel = "debug"

	require.NoError(t, srv.Run(ctx))

	assert.Equal(t, slog.LevelDebug, slog.SetLogLoggerLevel(slog.LevelWarn), "the level of LOG_LEVEL was not applied")
}

// The start has not succeeded until the gateway has registered its handlers, and
// providers are published only by a start that has: one that was abandoned, or
// that a process has failed already, publishes nothing. The channels are read
// together with the stop in one select, so any one of several ready cases may be
// picked, and each case is run many times.
func TestWaitForStop_PublishesOnlyAStartThatSucceeded(t *testing.T) {
	srv := NewServer(WithLogger(quietLogger()))
	registered := func() <-chan struct{} {
		ch := make(chan struct{})
		close(ch)
		return ch
	}

	t.Run("succeeded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		published := make(chan struct{}, 1)
		done := make(chan []error, 1)
		go func() {
			done <- srv.waitForStop(ctx, make(chan error, 1), new(atomic.Bool), registered(),
				func(context.Context, *atomic.Bool) { published <- struct{}{} })
		}()

		receive(t, published)
		cancel()
		assert.Empty(t, receive(t, done))
	})

	t.Run("abandoned", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var publications int
		for range 200 {
			srv.waitForStop(ctx, make(chan error, 1), new(atomic.Bool), registered(),
				func(context.Context, *atomic.Bool) { publications++ })
		}
		assert.Zero(t, publications, "an abandoned start was published")
	})

	t.Run("failed", func(t *testing.T) {
		failure := errors.New("process failed")
		var publications int
		for range 200 {
			errCh, failed := make(chan error, 1), new(atomic.Bool)
			failed.Store(true) // as a process does, before it queues its error
			errCh <- failure
			errs := srv.waitForStop(context.Background(), errCh, failed, registered(),
				func(context.Context, *atomic.Bool) { publications++ })
			require.Equal(t, []error{failure}, errs)
		}
		assert.Zero(t, publications, "a start with a failed process was published")
	})

	t.Run("not registered", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var publications int
		srv.waitForStop(ctx, make(chan error, 1), new(atomic.Bool), make(chan struct{}),
			func(context.Context, *atomic.Bool) { publications++ })
		assert.Zero(t, publications)
	})
}

// recordingGateway notes that the gateway registered it.
type recordingGateway struct {
	calls
	registered chan struct{}
}

func (r recordingGateway) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	close(r.registered)
	return nil
}

// The gateway of a server waits for the gRPC server of that server to serve before
// it registers: the two are started at the same time, and a registrar is allowed
// to call the gRPC server.
func TestServer_GatewayWaitsForTheGRPCServerToServe(t *testing.T) {
	registrar := recordingGateway{calls{func() error { return nil }}, make(chan struct{})}
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithServices(registrar),
	)
	built := srv.buildProcesses()
	var grpcServer *grpcserver.Server
	var gatewayServer *gateway.Server
	for _, process := range built.processes {
		switch p := process.(type) {
		case *grpcserver.Server:
			grpcServer = p
		case *gateway.Server:
			gatewayServer = p
		}
	}
	require.NotNil(t, grpcServer)
	require.NotNil(t, gatewayServer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, p := range []Process{grpcServer, gatewayServer} {
		require.NoError(t, p.PreRun(ctx))
		t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	}
	go func() { _ = gatewayServer.Run(ctx) }()

	select {
	case <-registrar.registered:
		t.Fatal("the gateway registered before the gRPC server served")
	case <-time.After(300 * time.Millisecond):
	}

	go func() { _ = grpcServer.Run(ctx) }()
	receive(t, registrar.registered)
}

// The metrics record the code the caller gets: a context error returned by a
// handler, or by an interceptor of the application, is Canceled or
// DeadlineExceeded on the wire, and in the metric too, not Unknown.
func TestServer_MetricsRecordTheCodeOfTheWire(t *testing.T) {
	canceled := func() error { return fmt.Errorf("lookup: %w", context.Canceled) }
	deadline := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, context.DeadlineExceeded
	}
	deadlineStream := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
		return context.DeadlineExceeded
	}

	t.Run("handler", func(t *testing.T) {
		r := start(t, WithMetricsBackend("prometheus", ""), WithServices(calls{canceled}))
		conn := dial(t, r.grpcAddress)
		require.Equal(t, codes.Canceled, status.Code(callUnary(t, conn)))
		require.Equal(t, codes.Canceled, status.Code(callStream(t, conn)))

		_, body := get(t, r.metricsURL+"/metrics")
		assert.Contains(t, body, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="Canceled"} 1`)
		assert.Contains(t, body, `netgex_grpc_stream_requests_total{method="`+streamMethod+`",status="Canceled"} 1`)
		require.NoError(t, r.stop(t))
	})

	t.Run("interceptor", func(t *testing.T) {
		r := start(t, WithMetricsBackend("prometheus", ""), WithServices(calls{func() error { return nil }}),
			WithGRPCUnaryInterceptors(deadline), WithGRPCStreamInterceptors(deadlineStream))
		conn := dial(t, r.grpcAddress)
		require.Equal(t, codes.DeadlineExceeded, status.Code(callUnary(t, conn)))
		require.Equal(t, codes.DeadlineExceeded, status.Code(callStream(t, conn)))

		_, body := get(t, r.metricsURL+"/metrics")
		assert.Contains(t, body, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="DeadlineExceeded"} 1`)
		assert.Contains(t, body, `netgex_grpc_stream_requests_total{method="`+streamMethod+`",status="DeadlineExceeded"} 1`)
		require.NoError(t, r.stop(t))
	})
}
