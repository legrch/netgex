package interceptor

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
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

func nilPanickingHandler(context.Context, any) (any, error) { panic(nil) }

func nilPanickingStream() error { panic(nil) }

const panicNilChild = "NETGEX_PANICNIL_CHILD"

// A panic is recovered whatever its value: under GODEBUG=panicnil=1, panic(nil)
// makes recover return nil, and a check of that value would let the call go on
// as if it had returned.
func TestRecovery_PanicNil(t *testing.T) {
	var seen []any
	var logs strings.Builder
	registry := prometheus.NewRegistry()
	recovery := NewRecovery(slog.New(slog.NewTextHandler(&logs, nil)), registry,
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
		nilPanickingHandler)
	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err), "a unary call that panicked with nil was not recovered")

	err = recovery.Stream()(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: served},
		func(any, grpc.ServerStream) error { return nilPanickingStream() })
	assert.Equal(t, codes.Internal, status.Code(err), "a stream that panicked with nil was not recovered")

	// The log has the stack of the site of the panic, also where recover() gave
	// nothing to take it from
	assert.Contains(t, logs.String(), "nilPanickingHandler", "the stack of a unary panic is not in the log")
	assert.Contains(t, logs.String(), "nilPanickingStream", "the stack of a stream panic is not in the log")

	assert.Len(t, seen, 2, "the panic handler was not told")
	assert.Equal(t, map[string]float64{served: 2, "unknown": 0}, panicCounts(t, registry))
}

// The same, in a process that has the setting; it has to be there from start-up.
func TestRecovery_PanicNilWithTheOldSemantics(t *testing.T) {
	if os.Getenv(panicNilChild) != "" {
		t.Skip("this is the child process")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecovery_PanicNil$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "GODEBUG=panicnil=1", panicNilChild+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: TestRecovery_PanicNil ", "the child did not run the test")
}

// runtime.Goexit is not a panic: the deferred functions run and the goroutine
// ends. It is neither counted, logged nor reported to the panic handler.
func TestRecovery_GoexitIsNotAPanic(t *testing.T) {
	var logs strings.Builder
	var seen atomic.Int32
	registry := prometheus.NewRegistry()
	recovery := NewRecovery(slog.New(slog.NewTextHandler(&logs, nil)), registry,
		func(context.Context, string, any) { seen.Add(1) })
	recovery.Expect(map[string]grpc.ServiceInfo{"netgex.test.Calls": {Methods: []grpc.MethodInfo{{Name: "Unary"}}}})

	exits := map[string]func(){
		"unary": func() {
			_, _ = recovery.Unary()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: served},
				func(context.Context, any) (any, error) { runtime.Goexit(); return nil, nil })
		},
		"stream": func() {
			_ = recovery.Stream()(nil, stubStream{}, &grpc.StreamServerInfo{FullMethod: served},
				func(any, grpc.ServerStream) error { runtime.Goexit(); return nil })
		},
	}
	for name, call := range exits {
		t.Run(name, func(t *testing.T) {
			ended, reachedAfter := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(ended)
				call()
				close(reachedAfter) // not reached: the goroutine is gone
			}()
			<-ended
			select {
			case <-reachedAfter:
				t.Fatal("the call returned, but it had exited its goroutine")
			default:
			}
		})
	}

	assert.Equal(t, map[string]float64{served: 0, "unknown": 0}, panicCounts(t, registry), "a Goexit was counted as a panic")
	assert.Zero(t, seen.Load(), "the panic handler was told of a Goexit")
	assert.Empty(t, logs.String(), "a Goexit was logged as a panic")
}

// A panic caught by the innermost of several recoveries is recorded once:
// the ones around it see a call that returned.
func TestRecovery_APanicIsRecordedOnceThroughNestedRecoveries(t *testing.T) {
	var seen atomic.Int32
	registry := prometheus.NewRegistry()
	recovery := NewRecovery(slog.New(slog.NewTextHandler(io.Discard, nil)), registry,
		func(context.Context, string, any) { seen.Add(1) })
	recovery.Expect(map[string]grpc.ServiceInfo{"netgex.test.Calls": {Methods: []grpc.MethodInfo{{Name: "Unary"}}}})

	info := &grpc.UnaryServerInfo{FullMethod: served}
	// outer(middle(inner(handler))): three recoveries around one panic.
	inner := func(ctx context.Context, req any) (any, error) { return recovery.Unary()(ctx, req, info, boom) }
	middle := func(ctx context.Context, req any) (any, error) { return recovery.Unary()(ctx, req, info, inner) }
	_, err := recovery.Unary()(context.Background(), nil, info, middle)

	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Equal(t, map[string]float64{served: 1, "unknown": 0}, panicCounts(t, registry), "the panic was counted more than once")
	assert.EqualValues(t, 1, seen.Load())
}
