package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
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
	require.Empty(t, s.shutdown(context.Background(), []Process{late, slowStop{took: 400 * time.Millisecond}}))

	assert.NoError(t, receive(t, late.got), "the context had expired before the process was asked to stop")
}

// stallingCreds lets connections through until stall is set; from then on the
// handshake of a connection is held open, as a client that stays silent holds
// it, and started says so. A test waits for that signal instead of a pause.
type stallingCreds struct {
	credentials.TransportCredentials
	stall   atomic.Bool
	started chan struct{}
}

func newStallingCreds() *stallingCreds {
	return &stallingCreds{TransportCredentials: insecure.NewCredentials(), started: make(chan struct{}, 8)}
}

func (c *stallingCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	if !c.stall.Load() {
		return c.TransportCredentials.ServerHandshake(conn)
	}
	c.started <- struct{}{}
	_, err := conn.Read(make([]byte, 1))
	return nil, nil, err
}

// stuck is a service whose stream handler ignores its context and whose
// gateway route never answers, so that neither server can drain.
type stuck struct {
	calls
	grpcEntered, httpEntered chan struct{}
	release                  chan struct{}
	exited                   chan struct{}
}

func newStuck(t *testing.T) *stuck {
	t.Helper()
	s := &stuck{
		grpcEntered: make(chan struct{}), httpEntered: make(chan struct{}),
		release: make(chan struct{}), exited: make(chan struct{}),
	}
	s.calls = calls{func() error {
		defer close(s.exited)
		close(s.grpcEntered)
		<-s.release
		return nil
	}}
	t.Cleanup(func() { close(s.release) })
	return s
}

func (s *stuck) RegisterHTTP(_ context.Context, mux *runtime.ServeMux, _ string, _ []grpc.DialOption) error {
	return mux.HandlePath(http.MethodGet, "/slow", func(http.ResponseWriter, *http.Request, map[string]string) {
		close(s.httpEntered)
		<-s.release
	})
}

// startStuck runs a server that cannot be stopped: a call is in a handler that
// ignores its context, and a connection holds its handshake open, which keeps
// gRPC from stopping, even by force.
func startStuck(t *testing.T, svc *stuck) *running {
	t.Helper()
	creds := newStallingCreds()
	r := start(t, WithCloseTimeout(300*time.Millisecond), WithServices(svc),
		WithGRPCServerOptions(grpc.Creds(creds), grpc.ConnectionTimeout(time.Minute)))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	stream, err := dial(t, r.grpcAddress).NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	receive(t, svc.grpcEntered)

	creds.stall.Store(true)
	silent, err := net.Dial("tcp", r.grpcAddress)
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	receive(t, creds.started)
	return r
}

// Run must not report a clean stop while a call it admitted is still being
// served on a server that could not be stopped.
func TestServer_RunReportsAStopThatDidNotComplete(t *testing.T) {
	svc := newStuck(t)
	r := startStuck(t, svc)

	err := r.stop(t)

	require.ErrorIs(t, err, ErrForcedStopIncomplete)
	assert.Contains(t, err.Error(), "a handler may still be running")
	select {
	case <-svc.exited:
		t.Fatal("the handler had finished, so the stop was not the one that leaves a call running")
	default:
	}
}

// The first failure must not hide the next: a gateway that ran out of time to
// drain, and then a gRPC server that could not be stopped, are both in the error.
func TestServer_RunReportsEveryShutdownFailure(t *testing.T) {
	svc := newStuck(t)
	r := startStuck(t, svc)

	go func() {
		if resp, err := noKeepAlive.Get(r.httpURL + "/slow"); err == nil { //nolint:noctx // bounded by the client timeout
			_ = resp.Body.Close()
		}
	}()
	receive(t, svc.httpEntered)

	err := r.stop(t)

	require.ErrorIs(t, err, context.DeadlineExceeded, "the gateway drain timeout is missing")
	require.ErrorIs(t, err, ErrForcedStopIncomplete, "the incomplete gRPC stop is missing")
}

// prepared is a process that notes whether it has been stopped again.
type prepared struct{ stopped chan struct{} }

func (prepared) PreRun(context.Context) error { return nil }
func (prepared) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}
func (p prepared) Shutdown(context.Context) error {
	close(p.stopped)
	return nil
}

type unpreparable struct{ err error }

func (u unpreparable) PreRun(context.Context) error { return u.err }
func (unpreparable) Run(context.Context) error      { return nil }
func (unpreparable) Shutdown(context.Context) error { return nil }

// A process that was prepared before another one failed to prepare is stopped
// again: preparing may have started providers or workers.
func TestServer_FailedPreRunStopsThePreparedProcesses(t *testing.T) {
	first := prepared{stopped: make(chan struct{})}
	boom := errors.New("cannot prepare")
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(first, unpreparable{boom}),
	)

	err := srv.Run(context.Background())

	require.ErrorIs(t, err, boom)
	require.EqualError(t, err, "pre-run error: cannot prepare", "a clean cleanup must leave the error as it is")
	receive(t, first.stopped)
}

// Every process that fails is reported, not only the one seen first: the others
// have their error queued by the time the server has stopped.
func TestServer_RunReportsEveryProcessFailure(t *testing.T) {
	first, second := errors.New("first process failed"), errors.New("second process failed")
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(failing{first}, failing{second}),
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	err := receive(t, result)
	require.ErrorIs(t, err, first)
	require.ErrorIs(t, err, second)
}

// With one failure there is nothing to join: the error is returned as it is.
func TestServer_RunReturnsASingleFailureUnjoined(t *testing.T) {
	boom := errors.New("boom")
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(failing{boom}),
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	err := receive(t, result)
	require.ErrorIs(t, err, boom)
	_, joined := err.(interface{ Unwrap() []error })
	assert.False(t, joined, "one failure was wrapped in a join")
}

func TestJoinErrors(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")
	assert.NoError(t, joinErrors(nil))
	assert.NoError(t, joinErrors([]error{nil, nil}))
	assert.Same(t, a, joinErrors([]error{nil, a}))
	joined := joinErrors([]error{a, nil, b})
	require.ErrorIs(t, joined, a)
	assert.ErrorIs(t, joined, b)
}

// workerEnding is a process that returns what its context says when it ends, as
// a worker that does `case <-ctx.Done(): return ctx.Err()` does.
type workerEnding struct{ err func(context.Context) error }

func (workerEnding) PreRun(context.Context) error   { return nil }
func (workerEnding) Shutdown(context.Context) error { return nil }
func (w workerEnding) Run(ctx context.Context) error {
	<-ctx.Done()
	return w.err(ctx)
}

func newRunServer(t *testing.T, processes ...Process) *Server {
	t.Helper()
	return NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(processes...),
	)
}

// A process that returns context.Canceled, or http.ErrServerClosed, because it
// was stopped has not failed: a clean stop returns nil, as 1.2.0 did.
func TestServer_CleanStopIsNotAFailure(t *testing.T) {
	for name, ending := range map[string]func(context.Context) error{
		"context.Canceled":     func(ctx context.Context) error { return ctx.Err() },
		"wrapped Canceled":     func(ctx context.Context) error { return fmt.Errorf("worker: %w", ctx.Err()) },
		"http.ErrServerClosed": func(context.Context) error { return http.ErrServerClosed },
	} {
		t.Run(name, func(t *testing.T) {
			srv := newRunServer(t, workerEnding{ending})
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() { result <- srv.Run(ctx) }()
			cancel()

			require.NoError(t, receive(t, result))
		})
	}
}

// When a process really fails, the neighbors that end because of it with
// context.Canceled are not part of the error: it stays the one failure.
func TestServer_NeighborsCanceledByAFailureAreNotReported(t *testing.T) {
	boom := errors.New("boom")
	srv := newRunServer(t,
		workerEnding{func(ctx context.Context) error { return ctx.Err() }},
		failing{boom},
		workerEnding{func(context.Context) error { return http.ErrServerClosed }},
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	err := receive(t, result)
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, http.ErrServerClosed)
	_, joined := err.(interface{ Unwrap() []error })
	assert.False(t, joined, "the error is not a single failure")
}

// An error other than those of a stop, returned after the stop, is a failure.
func TestServer_OtherErrorAfterTheStopIsAFailure(t *testing.T) {
	late := errors.New("failed while stopping")
	srv := newRunServer(t, workerEnding{func(context.Context) error { return late }})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	cancel()

	require.ErrorIs(t, receive(t, result), late)
}

// After a stop that did not complete, the processes are not waited for as long as
// the close timeout: they are not going to return.
func TestServer_RunWaitAfterAnIncompleteStop(t *testing.T) {
	s := NewServer(WithLogger(quietLogger()), WithCloseTimeout(30*time.Second))
	incomplete := fmt.Errorf("grpc: %w", ErrForcedStopIncomplete)

	assert.Equal(t, 30*time.Second, s.runWait(nil))
	assert.Equal(t, 30*time.Second, s.runWait([]error{errors.New("other")}))
	assert.Equal(t, forcedStopRunWait, s.runWait([]error{errors.New("other"), incomplete}))

	short := NewServer(WithLogger(quietLogger()), WithCloseTimeout(100*time.Millisecond))
	assert.Equal(t, 100*time.Millisecond, short.runWait([]error{incomplete}))

	// And the wait is the one it is given
	var running sync.WaitGroup
	running.Add(1)
	t.Cleanup(running.Done)
	began := time.Now()
	s.collectRunErrors(&running, make(chan error), 50*time.Millisecond)
	assert.Less(t, time.Since(began), 5*time.Second)
}
