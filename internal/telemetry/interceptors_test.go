package telemetry

import (
	"context"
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

// Only Prometheus metrics are recorded by interceptors.
func TestService_NoMetricsInterceptorsForAnotherBackend(t *testing.T) {
	s, _ := metricsService(t)
	s.config.Telemetry.Metrics.Backend = backendOTLP

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())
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
