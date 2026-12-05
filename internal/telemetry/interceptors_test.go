package telemetry

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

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
