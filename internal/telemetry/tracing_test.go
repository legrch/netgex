package telemetry

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
)

// collector records what an OTLP trace exporter sends to it.
type collector struct {
	mu       sync.Mutex
	received bytes.Buffer
}

func (c *collector) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.Copy(&c.received, r.Body)
}

func (c *collector) saw(method string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Contains(c.received.String(), method)
}

func startTracing(t *testing.T, unified bool) (*Service, *collector) {
	t.Helper()
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)
	address := strings.TrimPrefix(endpoint.URL, "http://")

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.Tracing.Backend = "otlp"
	cfg.Telemetry.Tracing.Endpoint = address
	cfg.Telemetry.OTEL.Enabled = unified
	cfg.Telemetry.OTEL.MetricsEnabled = false
	cfg.Telemetry.OTEL.Endpoint = address

	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	s.Expect(map[string]grpc.ServiceInfo{"test.First": {Methods: []grpc.MethodInfo{
		{Name: "Early"}, {Name: "EarlyStream"}, {Name: "Late"}, {Name: "LateStream"},
	}}})
	require.NoError(t, s.PreRun(context.Background()))
	return s, c
}

func call(t *testing.T, s *Service, method string) {
	t.Helper()
	handler := func(context.Context, any) (any, error) { return nil, nil }
	_, err := s.TracingUnaryInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: method}, handler)
	require.NoError(t, err)

	stream := func(any, grpc.ServerStream) error { return nil }
	err = s.TracingStreamInterceptor()(nil, &wrappedServerStream{ctx: context.Background()},
		&grpc.StreamServerInfo{FullMethod: method + "Stream"}, stream)
	require.NoError(t, err)
}

// Two servers of one process each keep exporting the spans of their own calls,
// although the second one replaces the global provider and then shuts it down.
func TestService_CallSpansStayWithTheirServer(t *testing.T) {
	for name, unified := range map[string]bool{"tracing": false, "OpenTelemetry": true} {
		t.Run(name, func(t *testing.T) {
			previous := otel.GetTracerProvider()
			t.Cleanup(func() { otel.SetTracerProvider(previous) })

			first, firstCollector := startTracing(t, unified)
			second, secondCollector := startTracing(t, unified)

			call(t, first, "/test.First/Early")
			require.NoError(t, second.Shutdown(context.Background()))
			call(t, first, "/test.First/Late")
			require.NoError(t, first.Shutdown(context.Background()))

			for _, method := range []string{"Early", "EarlyStream", "Late", "LateStream"} {
				assert.True(t, firstCollector.saw("/test.First/"+method), "%s did not reach its own collector", method)
			}
			assert.False(t, secondCollector.saw("/test.First/"), "calls reached the other server's collector")
		})
	}
}

// With OpenTelemetry traces turned off, a server has no exporter, so it must not
// record its calls with whatever provider another server made global.
func TestService_NoCallSpansWithoutAnExporter(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.OTEL.Enabled = true
	cfg.Telemetry.OTEL.TracesEnabled = false
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())
}

// A client chooses the method of a call, so a method the server does not serve
// must not name a span or fill its rpc.method attribute.
func TestService_SpansOfUnservedMethodsAreNotNamedAfterThem(t *testing.T) {
	s, c := startTracing(t, false)

	call(t, s, "/invented.Service/Secret")
	require.NoError(t, s.Shutdown(context.Background()))

	assert.False(t, c.saw("/invented.Service/Secret"), "an unserved method named a span")
	assert.True(t, c.saw("unknown"))
}

// A preparation that fails after the tracing provider has started must not leave
// the provider running: the server does not call Shutdown on a process whose
// preparation failed.
func TestService_FailedPreRunStopsWhatItStarted(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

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

// The application can keep the provider and its own spans while the server stops
// recording a span for every call.
func TestService_CallSpansCanBeSwitchedOff(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Tracing.Enabled = true
	cfg.CallSpansDisabled = true
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())

	cfg.CallSpansDisabled = false
	assert.Len(t, s.GetUnaryInterceptors(), 1)
}
