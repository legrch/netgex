package interceptor

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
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

const panicNilChild = "NETGEX_PANICNIL_CHILD"

// A panic is recovered whatever its value: under GODEBUG=panicnil=1, panic(nil)
// makes recover return nil, and a check of that value would let the call go on
// as if it had returned.
func TestRecovery_PanicNil(t *testing.T) {
	var seen []any
	registry := prometheus.NewRegistry()
	recovery := NewRecovery(slog.New(slog.NewTextHandler(io.Discard, nil)), registry,
		func(_ context.Context, _ string, p any) {
			seen = append(seen, p)
			panic("the panic handler fails too") // and it is not a panic(nil) either
		})
	recovery.Expect(map[string]grpc.ServiceInfo{"netgex.test.Calls": {Methods: []grpc.MethodInfo{{Name: "Unary"}}}})

	if os.Getenv(panicNilChild) != "" {
		var got any = "not nil"
		func() {
			defer func() { got = recover() }()
			panic(nil)
		}()
		require.Nil(t, got, "this process does not have GODEBUG=panicnil=1")
	}

	resp, err := recovery.Unary()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: served},
		func(context.Context, any) (any, error) { panic(nil) })
	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err), "a unary call that panicked with nil was not recovered")

	err = recovery.Stream()(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: served},
		func(any, grpc.ServerStream) error { panic(nil) })
	assert.Equal(t, codes.Internal, status.Code(err), "a stream that panicked with nil was not recovered")

	assert.Len(t, seen, 2, "the panic handler was not told")
	assert.Equal(t, map[string]float64{served: 2, "unknown": 0}, panicCounts(t, registry))
}

// The same, in a process that has the setting; it has to be there from start-up.
func TestRecovery_PanicNilWithTheOldSemantics(t *testing.T) {
	if os.Getenv(panicNilChild) != "" {
		t.Skip("this is the child process")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecovery_PanicNil$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GODEBUG=panicnil=1", panicNilChild+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "PASS")
}
