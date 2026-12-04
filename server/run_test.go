package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// A process told to stop must find the server already reporting NOT_SERVING,
// also when the caller cancels during startup.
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
