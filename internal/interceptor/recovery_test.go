package interceptor

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const served = "/netgex.test.Calls/Unary"

func newRecovery(t *testing.T) (*Recovery, *prometheus.Registry) {
	t.Helper()
	registry := prometheus.NewRegistry()
	recovery := NewRecovery(slog.New(slog.NewTextHandler(io.Discard, nil)), registry, nil)
	recovery.Expect(map[string]grpc.ServiceInfo{
		"netgex.test.Calls": {Methods: []grpc.MethodInfo{{Name: "Unary"}}},
	})
	return recovery, registry
}

// panicCounts returns the value of netgex_grpc_panics_total for every method label.
func panicCounts(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	counts := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "netgex_grpc_panics_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			counts[metric.GetLabel()[0].GetValue()] = metric.GetCounter().GetValue()
		}
	}
	return counts
}

func boom(context.Context, any) (any, error) { panic("boom") }

// The recovery runs inside a deferred recover: if it panicked itself, the call
// would end the process after all. A method that is not valid UTF-8 cannot be
// a metric label, and a client chooses the method of a call.
func TestRecovery_DoesNotPanicOnAMethodItCannotLabel(t *testing.T) {
	recovery, registry := newRecovery(t)
	info := &grpc.UnaryServerInfo{FullMethod: "/netgex.test.Calls/\xff"}

	var err error
	require.NotPanics(t, func() {
		_, err = recovery.Unary()(context.Background(), nil, info, boom)
	})
	assert.Equal(t, codes.Internal, status.Code(err))

	require.NotPanics(t, func() {
		err = recovery.Stream()(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: info.FullMethod},
			func(any, grpc.ServerStream) error { panic("boom") })
	})
	assert.Equal(t, codes.Internal, status.Code(err))

	assert.Equal(t, map[string]float64{served: 0, "unknown": 2}, panicCounts(t, registry))
}

// A client that invents a method per call must not create a series per call.
func TestRecovery_CardinalityStaysBounded(t *testing.T) {
	recovery, registry := newRecovery(t)
	for i := range 50 {
		info := &grpc.UnaryServerInfo{FullMethod: "/invented/Method" + strconv.Itoa(i)}
		_, err := recovery.Unary()(context.Background(), nil, info, boom)
		require.Equal(t, codes.Internal, status.Code(err))
	}
	_, err := recovery.Unary()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: served}, boom)
	require.Equal(t, codes.Internal, status.Code(err))

	assert.Equal(t, map[string]float64{served: 1, "unknown": 50}, panicCounts(t, registry))
}

// stubStream is a ServerStream that only has a context.
type stubStream struct{ grpc.ServerStream }

func (stubStream) Context() context.Context { return context.Background() }
