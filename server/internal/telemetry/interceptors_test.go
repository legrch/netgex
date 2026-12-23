package telemetry

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/config"
)

const served = "/netgex.test.Calls/Unary"

func metricsService(t *testing.T) (*Service, *prometheus.Registry) {
	t.Helper()
	cfg := config.NewConfig()
	cfg.Telemetry.Metrics.Enabled = true
	registry := prometheus.NewRegistry()
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, registry)
	s.Expect(map[string]grpc.ServiceInfo{
		"netgex.test.Calls": {Methods: []grpc.MethodInfo{{Name: "Unary"}}},
	})
	return s, registry
}

// methodLabels returns the values of the method label of one metric family.
func methodLabels(t *testing.T, registry *prometheus.Registry, family string) []string {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	var labels []string
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, metric := range f.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "method" {
					labels = append(labels, label.GetValue())
				}
			}
		}
	}
	return labels
}

// labelSets returns the labels of every series of one metric family.
func labelSets(t *testing.T, registry *prometheus.Registry, family string) []map[string]string {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	var sets []map[string]string
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, metric := range f.GetMetric() {
			set := map[string]string{}
			for _, label := range metric.GetLabel() {
				set[label.GetName()] = label.GetValue()
			}
			sets = append(sets, set)
		}
	}
	return sets
}

// stubStream is a stream with nothing but a context.
type stubStream struct{ grpc.ServerStream }

func (stubStream) Context() context.Context { return context.Background() }

// A client chooses the method of a call. One that is not valid UTF-8 cannot be a
// metric label, and recording it must not panic in the middle of the call.
func TestMetricsInterceptors_DoNotPanicOnAMethodTheyCannotLabel(t *testing.T) {
	s, registry := metricsService(t)
	bad := "/netgex.test.Calls/\xff"

	unary := s.MetricsUnaryInterceptor()
	require.NotPanics(t, func() {
		_, _ = unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: bad},
			func(context.Context, any) (any, error) { return nil, nil })
		_, _ = unary(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: served},
			func(context.Context, any) (any, error) { return nil, nil })
	})

	stream := s.MetricsStreamInterceptor()
	require.NotPanics(t, func() {
		_ = stream(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: bad}, func(any, grpc.ServerStream) error { return nil })
	})

	assert.ElementsMatch(t, []string{"unknown", served}, methodLabels(t, registry, "netgex_grpc_requests_total"))
	assert.ElementsMatch(t, []string{"unknown", served}, methodLabels(t, registry, "netgex_grpc_request_duration_seconds"))
	assert.Equal(t, []string{"unknown"}, methodLabels(t, registry, "netgex_grpc_stream_requests_total"))
}

// The interceptors the server installs record a failed call under its code.
func TestService_CallMetricsCarryTheCode(t *testing.T) {
	s, registry := metricsService(t)
	fail := status.Error(codes.NotFound, "no such thing")
	unary, stream := s.GetUnaryInterceptors(), s.GetStreamInterceptors()
	require.Len(t, unary, 1)
	require.Len(t, stream, 1)

	_, err := unary[0](context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: served},
		func(context.Context, any) (any, error) { return nil, fail })
	require.ErrorIs(t, err, fail)
	err = stream[0](nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: served},
		func(any, grpc.ServerStream) error { return fail })
	require.ErrorIs(t, err, fail)

	for _, family := range []string{"netgex_grpc_requests_total", "netgex_grpc_stream_requests_total"} {
		assert.Equal(t, []map[string]string{{"method": served, "status": "NotFound"}}, labelSets(t, registry, family), family)
	}
}

// A call that panics does not return through the interceptor, and its span must
// still be ended, or it is never exported.
func TestTracingInterceptors_EndTheSpanOfACallThatPanics(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	s, _ := metricsService(t)
	s.traces = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	require.PanicsWithValue(t, "unary", func() {
		_, _ = s.TracingUnaryInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: served},
			func(context.Context, any) (any, error) { panic("unary") })
	})
	require.PanicsWithValue(t, "stream", func() {
		_ = s.TracingStreamInterceptor()(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: served},
			func(any, grpc.ServerStream) error { panic("stream") })
	})

	assert.Len(t, recorder.Ended(), 2)
}

// The handler of a stream works inside the span of its call.
func TestTracingStreamInterceptor_HandlerSeesTheSpanOfTheCall(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	s, _ := metricsService(t)
	s.traces = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	var seen trace.SpanContext

	require.NoError(t, s.TracingStreamInterceptor()(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: served},
		func(_ any, ss grpc.ServerStream) error {
			seen = trace.SpanContextFromContext(ss.Context())
			return nil
		}))

	require.Len(t, recorder.Ended(), 1)
	assert.Equal(t, recorder.Ended()[0].SpanContext(), seen)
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
			setGlobals(t)

			first, firstCollector := startTracing(t, unified)
			second, secondCollector := startTracing(t, unified)
			// Both are published, so that the second one really takes the global
			// provider from the first and gives it back when it stops
			first.Publish(context.Background())
			second.Publish(context.Background())
			require.Same(t, second.traces, delegateOf(t), "the second server did not take the global provider")

			call(t, first, "/test.First/Early")
			require.NoError(t, second.Shutdown(context.Background()))
			assert.Same(t, first.traces, delegateOf(t), "the stopped second server's provider is still the global one")
			call(t, first, "/test.First/Late")
			require.NoError(t, first.Shutdown(context.Background()))

			for _, method := range []string{"Early", "EarlyStream", "Late", "LateStream"} {
				assert.True(t, firstCollector.saw("/test.First/"+method), "%s did not reach its own collector", method)
			}
			assert.False(t, secondCollector.saw("/test.First/"), "calls reached the other server's collector")
		})
	}
}

// The span of a call carries the code the caller gets: a context error is
// Canceled, as on the wire, not Unknown.
func TestService_SpansRecordTheCodeOfTheWire(t *testing.T) {
	s, c := startTracing(t, false)
	fail := func(context.Context, any) (any, error) { return nil, fmt.Errorf("lookup: %w", context.Canceled) }
	failStream := func(any, grpc.ServerStream) error { return fmt.Errorf("lookup: %w", context.DeadlineExceeded) }

	_, err := s.TracingUnaryInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/test.First/Early"}, fail)
	require.Error(t, err)
	err = s.TracingStreamInterceptor()(nil, &wrappedServerStream{ctx: context.Background()},
		&grpc.StreamServerInfo{FullMethod: "/test.First/EarlyStream"}, failStream)
	require.Error(t, err)
	require.NoError(t, s.Shutdown(context.Background())) // flushes the spans

	assert.True(t, c.saw("Canceled"), "the span of the unary call does not carry the code Canceled")
	assert.True(t, c.saw("DeadlineExceeded"), "the span of the stream does not carry the code DeadlineExceeded")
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
