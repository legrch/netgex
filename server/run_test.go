package server

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// worker runs until its context ends, and its Shutdown waits for that.
type worker struct{ done chan struct{} }

func (worker) PreRun(context.Context) error { return nil }

func (w worker) Run(ctx context.Context) error {
	<-ctx.Done()
	close(w.done)
	return nil
}

func (w worker) Shutdown(ctx context.Context) error {
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// observer notes what health says at the moment its context ends.
type observer struct {
	health *health.Server
	seen   chan healthpb.HealthCheckResponse_ServingStatus
}

func (observer) PreRun(context.Context) error   { return nil }
func (observer) Shutdown(context.Context) error { return nil }

func (o observer) Run(ctx context.Context) error {
	<-ctx.Done()
	resp, err := o.health.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil {
		return err
	}
	o.seen <- resp.GetStatus()
	return nil
}

// A process told to stop must find the server already reporting NOT_SERVING.
func TestServer_HealthTurnsBeforeProcessesStop(t *testing.T) {
	healthServer := health.NewServer()
	o := observer{health: healthServer, seen: make(chan healthpb.HealthCheckResponse_ServingStatus, 1)}
	r := start(t, WithHealthServer(healthServer), WithProcesses(o))

	require.NoError(t, r.stop(t))
	assert.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, receive(t, o.seen))
}

type failing struct{ err error }

func (failing) PreRun(context.Context) error   { return nil }
func (f failing) Run(context.Context) error    { return f.err }
func (failing) Shutdown(context.Context) error { return nil }

func TestServer_FailedProcessStopsTheOthers(t *testing.T) {
	w := worker{done: make(chan struct{})}
	boom := errors.New("boom")
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(w, failing{boom}),
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	select {
	case err := <-result:
		require.ErrorIs(t, err, boom)
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
	}
	select {
	case <-w.done:
	default:
		assert.Fail(t, "the worker's context was never canceled")
	}
}

// slowStop is a process that overruns the budget of its own shutdown.
type slowStop struct{ took time.Duration }

func (slowStop) PreRun(context.Context) error { return nil }
func (slowStop) Run(context.Context) error    { return nil }
func (p slowStop) Shutdown(context.Context) error {
	time.Sleep(p.took)
	return nil
}

// budget notes the state of the context its shutdown receives.
type budget struct{ got chan error }

func (budget) PreRun(context.Context) error { return nil }
func (budget) Run(context.Context) error    { return nil }
func (b budget) Shutdown(ctx context.Context) error {
	b.got <- ctx.Err()
	return nil
}

// A process stopped after a slow drain, such as the telemetry service that must
// flush what it has, still gets a live context.
func TestServer_LateShutdownGetsALiveContext(t *testing.T) {
	late := budget{got: make(chan error, 1)}
	s := NewServer(WithLogger(quietLogger()), WithCloseTimeout(200*time.Millisecond))

	// Processes stop last to first: the slow drain goes before the late one
	require.NoError(t, s.shutdown(context.Background(), []Process{late, slowStop{took: 400 * time.Millisecond}}, nil))

	assert.NoError(t, receive(t, late.got), "the context had expired before the process was asked to stop")
}

// Run must not report a clean stop while a call it admitted is still being
// served on a server that could not be stopped. A connection that never
// finishes its handshake keeps gRPC from stopping, even by force.
func TestServer_RunReportsAStopThatDidNotComplete(t *testing.T) {
	entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubborn := calls{func() error {
		defer close(exited)
		close(entered)
		<-release
		return nil
	}}
	r := start(t, WithCloseTimeout(300*time.Millisecond), WithServices(stubborn),
		WithGRPCServerOptions(grpc.ConnectionTimeout(time.Minute)))
	conn := dial(t, r.grpcAddress)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	receive(t, entered)

	silent, err := net.Dial("tcp", r.grpcAddress)
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	time.Sleep(100 * time.Millisecond)

	err = r.stop(t)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "forced stop did not complete")
	select {
	case <-exited:
		t.Fatal("the handler had finished, so the stop was not the one that leaves a call running")
	default:
	}
}
