package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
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

// cancelingService abandons the start: the gRPC server registers it in its
// PreRun, after the telemetry has been prepared, and it cancels the context of Run.
type cancelingService struct {
	calls
	cancel context.CancelFunc
}

func (c cancelingService) RegisterGRPC(s *grpc.Server) {
	c.cancel()
	c.calls.RegisterGRPC(s)
}

// A start that is abandoned after its providers were prepared does not make them
// the process-wide ones, to shut them down a moment later.
func TestServer_AbandonedStartLeavesTheGlobalProvidersAlone(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithServices(cancelingService{calls{func() error { return nil }}, cancel}),
	)

	require.NoError(t, srv.Run(ctx))

	assert.Same(t, previous, otel.GetTracerProvider(), "an abandoned start replaced the tracer provider")
}

// The level of the default logger is process-wide state as well: an abandoned
// start leaves it as it was.
func TestServer_AbandonedStartLeavesTheDefaultLogLevelAlone(t *testing.T) {
	previous := slog.SetLogLoggerLevel(slog.LevelWarn)
	t.Cleanup(func() { slog.SetLogLoggerLevel(previous) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer( // no logger of its own: it takes the default one, and its level
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithServices(cancelingService{calls{func() error { return nil }}, cancel}),
	)
	srv.cfg.LogLevel = "debug"

	require.NoError(t, srv.Run(ctx))

	assert.Equal(t, slog.LevelWarn, slog.SetLogLoggerLevel(slog.LevelWarn), "an abandoned start changed the log level")
}
