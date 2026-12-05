package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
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
func startStuck(t *testing.T, svc *stuck, closeTimeout ...time.Duration) *running {
	t.Helper()
	creds := newStallingCreds()
	r := start(t, WithCloseTimeout(append(closeTimeout, 300*time.Millisecond)[0]), WithServices(svc),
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
// started, when set, is closed once Run has begun.
type workerEnding struct {
	err     func(context.Context) error
	started chan struct{}
}

func (workerEnding) PreRun(context.Context) error   { return nil }
func (workerEnding) Shutdown(context.Context) error { return nil }
func (w workerEnding) Run(ctx context.Context) error {
	if w.started != nil {
		close(w.started)
	}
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
			started := make(chan struct{})
			srv := newRunServer(t, workerEnding{err: ending, started: started})
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() { result <- srv.Run(ctx) }()
			receive(t, started) // it is the stop that ends the worker, not a Run that never began
			cancel()

			require.NoError(t, receive(t, result))
		})
	}
}

// A worker that holds the context of the caller, and returns its error once it has
// ended, has been stopped by it: that is context.Canceled for a cancellation and
// context.DeadlineExceeded for a deadline. The deadline of a worker's own, or an
// error of a context that has not ended, is a failure.
func TestServer_WorkerReturningTheCallersContextErrorIsAStop(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		for name, wrap := range map[string]func(error) error{
			"bare":    func(err error) error { return err },
			"wrapped": func(err error) error { return fmt.Errorf("worker: %w", err) },
		} {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				started := make(chan struct{})
				srv := newRunServer(t, workerEnding{err: func(context.Context) error { return wrap(ctx.Err()) }, started: started})
				result := make(chan error, 1)
				go func() { result <- srv.Run(ctx) }()
				receive(t, started)

				require.NoError(t, receive(t, result))
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "this test needs a deadline")
			})
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		srv := newRunServer(t, workerEnding{err: func(context.Context) error { return ctx.Err() }, started: started})
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		receive(t, started)
		cancel()

		require.NoError(t, receive(t, result))
	})

	t.Run("a DeadlineExceeded after the caller's deadline is taken for the stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		started := make(chan struct{})
		srv := newRunServer(t, workerEnding{
			err:     func(context.Context) error { return fmt.Errorf("own timeout: %w", context.DeadlineExceeded) },
			started: started,
		})
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		receive(t, started)

		require.NoError(t, receive(t, result))
	})

	t.Run("a deadline of the worker's own is a failure", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		srv := newRunServer(t, workerEnding{err: func(context.Context) error { return context.DeadlineExceeded }, started: started})
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		receive(t, started)
		cancel()

		require.ErrorIs(t, receive(t, result), context.DeadlineExceeded)
	})
}

// When a process really fails, the neighbors that end because of it with
// context.Canceled are not part of the error: it stays the one failure.
func TestServer_NeighborsCanceledByAFailureAreNotReported(t *testing.T) {
	boom := errors.New("boom")
	srv := newRunServer(t,
		workerEnding{err: func(ctx context.Context) error { return ctx.Err() }},
		failing{boom},
		workerEnding{err: func(context.Context) error { return http.ErrServerClosed }},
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
	srv := newRunServer(t, workerEnding{err: func(context.Context) error { return late }})
	ctx, cancel := context.WithCancel(context.Background())
	cancelOnceStarted(srv, cancel)
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()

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
	s.collectRunErrors(&running, make(chan error), 50*time.Millisecond, make([]atomic.Bool, 1))
	assert.Less(t, time.Since(began), 5*time.Second)
}

// holding is a process whose Run, or Shutdown, or both, ignore their contexts
// until the test lets them go.
type holding struct {
	release        chan struct{}
	run, shutdown  bool
	stopped        chan struct{}
	shutdownCalled chan struct{}
}

func newHolding(t *testing.T, run, shutdown bool) *holding {
	t.Helper()
	h := &holding{
		release: make(chan struct{}), run: run, shutdown: shutdown,
		stopped: make(chan struct{}), shutdownCalled: make(chan struct{}),
	}
	t.Cleanup(func() { close(h.release) })
	return h
}

func (*holding) PreRun(context.Context) error { return nil }
func (h *holding) Run(ctx context.Context) error {
	if h.run {
		<-h.release
		return nil
	}
	<-ctx.Done()
	return nil
}
func (h *holding) Shutdown(context.Context) error {
	close(h.shutdownCalled)
	if h.shutdown {
		<-h.release
	}
	close(h.stopped)
	return nil
}

// cancelOnceStarted makes srv cancel the context of its Run as soon as it has begun
// to start its processes: a context that is canceled before that is a start that is
// given up, which starts no process.
func cancelOnceStarted(srv *Server, cancel context.CancelFunc) {
	var once sync.Once
	srv.logger = slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "starting process",
		run:     func() { once.Do(cancel) },
	})
}

// onMessage is a log handler that runs a function when a message is logged.
type onMessage struct {
	slog.Handler
	message string
	run     func()
}

func (h onMessage) Handle(ctx context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler takes the record by value
	if record.Message == h.message {
		h.run()
	}
	return h.Handler.Handle(ctx, record)
}

func (h onMessage) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func runUntilCanceled(t *testing.T, srv *Server) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancelOnceStarted(srv, cancel)
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	select {
	case err := <-result:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

// A process whose Run is still going after it was stopped is a failure of the
// run, named by its index, not a line in the log.
func TestServer_RunReportsAProcessThatIsStillRunning(t *testing.T) {
	stubborn := newHolding(t, true, false)
	srv := newRunServer(t, stubborn)
	srv.cfg.CloseTimeout = 200 * time.Millisecond

	err := runUntilCanceled(t, srv)

	require.ErrorIs(t, err, ErrProcessStillRunning)
	assert.Contains(t, err.Error(), "process ")
}

// A Shutdown that ignores its context does not keep the others from stopping: it
// is given its budget, reported as a timeout, and the next process is stopped.
func TestServer_ShutdownThatIgnoresItsContextIsHeldToItsBudget(t *testing.T) {
	previous := shutdownSlack
	shutdownSlack = 100 * time.Millisecond
	t.Cleanup(func() { shutdownSlack = previous })

	hung := newHolding(t, false, true)
	neighbor := prepared{stopped: make(chan struct{})}
	srv := newRunServer(t, neighbor, hung) // stopped last to first: hung goes first
	srv.cfg.CloseTimeout = 200 * time.Millisecond

	err := runUntilCanceled(t, srv)

	require.ErrorIs(t, err, ErrShutdownTimeout)
	receive(t, neighbor.stopped) // the process after the hung one was still stopped
}

// If shutdown reaches the gRPC server before its Run reaches Serve, Serve
// returns ErrServerStopped. That is a clean stop, not a failure.
func TestServer_ServeAfterStopIsNotAFailure(t *testing.T) {
	srv := newRunServer(t, lateServe{})

	require.NoError(t, runUntilCanceled(t, srv))
}

// lateServe stops a gRPC server and only then serves with it, as a Run that is
// slow to reach Serve does when the stop has already begun.
type lateServe struct{}

func (lateServe) PreRun(context.Context) error   { return nil }
func (lateServe) Shutdown(context.Context) error { return nil }
func (lateServe) Run(ctx context.Context) error {
	<-ctx.Done()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = lis.Close() }()
	srv := grpc.NewServer()
	srv.Stop()
	return fmt.Errorf("server error: %w", srv.Serve(lis))
}

// An error that looks like those of a stop but comes before the stop is a real
// failure: a process that gives up with context.Canceled or http.ErrServerClosed
// on its own is not stopped.
func TestServer_CanceledBeforeTheStopIsAFailure(t *testing.T) {
	for name, early := range map[string]error{
		"context.Canceled":     context.Canceled,
		"http.ErrServerClosed": http.ErrServerClosed,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newRunServer(t, failing{early})

			result := make(chan error, 1)
			go func() { result <- srv.Run(context.Background()) }()

			require.ErrorIs(t, receive(t, result), early)
		})
	}
}

func TestEndedByStop(t *testing.T) {
	const stopping, running = true, false

	assert.True(t, endedByStop(stopping, context.Canceled), "the server has begun to stop")
	assert.True(t, endedByStop(stopping, http.ErrServerClosed))
	assert.True(t, endedByStop(stopping, fmt.Errorf("server error: %w", grpc.ErrServerStopped)))
	assert.False(t, endedByStop(running, context.Canceled), "nothing has stopped yet")
	assert.False(t, endedByStop(running, http.ErrServerClosed), "nothing has stopped yet")
	assert.False(t, endedByStop(stopping, net.ErrClosed), "net.ErrClosed is a failure")
	assert.False(t, endedByStop(stopping, errors.New("other")))
	assert.True(t, endedByStop(stopping, fmt.Errorf("a: %w", fmt.Errorf("b: %w", context.Canceled))))

	// What a client call returns when its context ends is a status with Canceled
	canceled := status.Error(codes.Canceled, "context canceled")
	assert.True(t, endedByStop(stopping, canceled), "a Canceled status after the stop")
	assert.True(t, endedByStop(stopping, fmt.Errorf("call: %w", canceled)))
	assert.False(t, endedByStop(running, canceled), "nothing has stopped yet")
	assert.False(t, endedByStop(stopping, status.Error(codes.Unavailable, "down")), "another code is a failure")
	assert.False(t, endedByStop(stopping, errors.Join(canceled, errors.New("flush failed"))),
		"a Canceled status joined to a failure is a failure")
	assert.False(t, endedByStop(stopping, (*poisoned)(nil)), "a status that panics when read is not a stop")

	// The shape first: an error that says Canceled and joins others hides them
	assert.False(t, endedByStop(stopping, canceledJoin{errs: []error{errors.New("flush failed")}}),
		"a Canceled status on a join is a failure")
	assert.False(t, endedByStop(stopping, fmt.Errorf("x: %w", canceledJoin{})), "wrapped, too")
	// Unwrap is code of the application as well
	assert.False(t, endedByStop(stopping, (*brokenWrapper)(nil)), "an Unwrap that panics is not a stop")
	assert.False(t, endedByStop(stopping, fmt.Errorf("x: %w", (*brokenWrapper)(nil))))
}

// panickingWrapper panics in Unwrap, whatever the receiver.
type panickingWrapper struct{}

func (panickingWrapper) Error() string { return "panicking wrapper" }
func (panickingWrapper) Unwrap() error { panic("Unwrap") }

// canceledWrapper wraps one error, which it may not have, and says it was canceled.
type canceledWrapper struct{ inner error }

func (canceledWrapper) Error() string              { return "canceled, and more" }
func (canceledWrapper) GRPCStatus() *status.Status { return status.New(codes.Canceled, "canceled") }
func (c canceledWrapper) Unwrap() error            { return c.inner }

// wrapperOf is a wrapper that says nothing of itself.
type wrapperOf struct{ inner error }

func (wrapperOf) Error() string   { return "wrapper" }
func (w wrapperOf) Unwrap() error { return w.inner }

// statusWrapper wraps one error and carries a status of its own.
type statusWrapper struct {
	st    *status.Status
	inner error
}

func (statusWrapper) Error() string                { return "status wrapper" }
func (w statusWrapper) GRPCStatus() *status.Status { return w.st }
func (w statusWrapper) Unwrap() error              { return w.inner }

// loop is a wrapper of itself.
type loop struct{}

func (loop) Error() string   { return "loop" }
func (l loop) Unwrap() error { return l }

// An error counts as the stop only when the whole chain has been walked and has
// shown nothing but wrappers of one error and, at its end, an error of a stop:
// whatever else is found anywhere in it, a join, a leaf of its own, a method that
// panics, makes it a failure, and so does anything said before that.
func TestOnlyAStop(t *testing.T) {
	canceled := status.Error(codes.Canceled, "canceled")
	boom := errors.New("boom")
	var deep error = context.Canceled
	for range maxStopChain + 1 {
		deep = fmt.Errorf("w: %w", deep)
	}

	for name, tc := range map[string]struct {
		err  error
		stop bool
	}{
		"canceled":                          {context.Canceled, true},
		"server closed":                     {http.ErrServerClosed, true},
		"server stopped":                    {grpc.ErrServerStopped, true},
		"canceled status":                   {canceled, true},
		"wrapped":                           {fmt.Errorf("a: %w", fmt.Errorf("b: %w", context.Canceled)), true},
		"wrapped status":                    {fmt.Errorf("a: %w", canceled), true},
		"wrapper of a status that stops":    {wrapperOf{canceled}, true},
		"canceled wrapper of nothing":       {canceledWrapper{}, true},
		"canceled wrapper of a stop":        {canceledWrapper{context.Canceled}, true},
		"wrapper of nothing":                {wrapperOf{}, false},
		"other":                             {boom, false},
		"other status":                      {status.Error(codes.Unavailable, "down"), false},
		"wrapped other":                     {fmt.Errorf("a: %w", boom), false},
		"net.ErrClosed":                     {net.ErrClosed, false},
		"join":                              {errors.Join(context.Canceled), false},
		"join with a failure":               {errors.Join(context.Canceled, boom), false},
		"failure joined first":              {errors.Join(boom, context.Canceled), false},
		"wrapped join":                      {fmt.Errorf("a: %w", errors.Join(context.Canceled, boom)), false},
		"two verbs":                         {fmt.Errorf("a: %w, %w", context.Canceled, boom), false},
		"canceled wrapper of a join":        {canceledWrapper{errors.Join(boom)}, false},
		"canceled wrapper of a failure":     {canceledWrapper{boom}, false},
		"canceled wrapper of a wrapped one": {canceledWrapper{fmt.Errorf("x: %w", boom)}, false},
		"stop that wraps a failure":         {wrapperOf{canceledWrapper{boom}}, false},
		"unreadable wrapper":                {panickingWrapper{}, false},
		"unreadable wrapper of a stop":      {fmt.Errorf("a: %w", panickingWrapper{}), false},
		"unreadable status":                 {(*poisoned)(nil), false},
		"unreadable status after a stop":    {fmt.Errorf("a: %w", (*poisoned)(nil)), false},
		"canceled join":                     {canceledJoin{errs: []error{boom}}, false},
		"wrapped canceled join":             {fmt.Errorf("x: %w", canceledJoin{}), false},
		"nil receiver":                      {(*brokenWrapper)(nil), false},
		"wrapped nil receiver":              {fmt.Errorf("x: %w", (*brokenWrapper)(nil)), false},
		"a loop":                            {loop{}, false},
		"a chain that is too long":          {deep, false},
		"nil":                               {nil, false},

		// A status that says what the error is outranks a cancellation under it
		"data loss over a cancellation":    {statusWrapper{status.New(codes.DataLoss, "lost"), context.Canceled}, false},
		"data loss over a canceled status": {statusWrapper{status.New(codes.DataLoss, "lost"), canceled}, false},
		"wrapped data loss over a cancellation": {
			fmt.Errorf("x: %w", statusWrapper{status.New(codes.DataLoss, "lost"), context.Canceled}), false,
		},
		"canceled status over a cancellation":  {statusWrapper{status.New(codes.Canceled, "gone"), context.Canceled}, true},
		"OK status over a cancellation":        {statusWrapper{status.New(codes.OK, ""), context.Canceled}, false},
		"no status over a cancellation":        {statusWrapper{nil, context.Canceled}, false},
		"wrapper over a data loss over a stop": {wrapperOf{statusWrapper{status.New(codes.DataLoss, "lost"), http.ErrServerClosed}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.stop, onlyAStop(tc.err))
		})
	}
}

// canceledJoin has a Canceled status and carries other errors.
type canceledJoin struct{ errs []error }

func (canceledJoin) Error() string              { return "canceled and more" }
func (canceledJoin) GRPCStatus() *status.Status { return status.New(codes.Canceled, "canceled") }
func (c canceledJoin) Unwrap() []error          { return c.errs }

// brokenWrapper panics in Unwrap when its receiver is nil.
type brokenWrapper struct{ inner error }

func (*brokenWrapper) Error() string   { return "broken" }
func (b *brokenWrapper) Unwrap() error { return b.inner }

// A stop joined to a failure is a failure: the flush error must not be lost
// because the error it travels with is an ordinary stop.
func TestEndedByStop_JoinedFailuresAreKept(t *testing.T) {
	flushErr := errors.New("flush failed")

	for name, stop := range map[string]error{
		"canceled":    context.Canceled,
		"server":      http.ErrServerClosed,
		"grpc":        grpc.ErrServerStopped,
		"wrapped":     fmt.Errorf("x: %w", context.Canceled),
		"joined last": nil,
	} {
		t.Run(name, func(t *testing.T) {
			joined := errors.Join(stop, flushErr)
			if stop == nil {
				joined = errors.Join(flushErr, context.Canceled)
			}
			assert.False(t, endedByStop(true, joined))
			assert.False(t, endedByStop(true, fmt.Errorf("wrapping: %w", joined)))
			assert.False(t, endedByStop(true, fmt.Errorf("both: %w, %w", stop, flushErr)))
		})
	}
}

// End to end: a worker that returns errors.Join(stop, flushErr) after the stop
// reports the flush error from Run.
func TestServer_JoinedFlushErrorAfterStopIsReturned(t *testing.T) {
	flushErr := errors.New("flush failed")
	for name, stop := range map[string]error{
		"canceled": context.Canceled,
		"closed":   http.ErrServerClosed,
		"stopped":  grpc.ErrServerStopped,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newRunServer(t, workerEnding{err: func(context.Context) error { return errors.Join(stop, flushErr) }})

			require.ErrorIs(t, runUntilCanceled(t, srv), flushErr)
		})
	}
}

// A dropped error is logged: at debug when it is the bare error of a stop, and
// at info when something wraps it.
func TestServer_DroppedErrorsAreLoggedByTheirKind(t *testing.T) {
	var logs logBuffer
	s := NewServer(WithLogger(logs.logger()))

	s.logDropped(1, context.Canceled)
	s.logDropped(2, http.ErrServerClosed)
	assert.Empty(t, logs.String(), "a routine end was logged above debug")

	s.logDropped(3, fmt.Errorf("worker: %w", context.Canceled))
	assert.Contains(t, logs.String(), "process ended by the stop")
	assert.Contains(t, logs.String(), "index=3")
}

// Run holds to the short wait after a stop that did not complete: with a close
// timeout well above it, the wait for the processes does not take that long.
func TestServer_RunDoesNotWaitAFullCloseTimeoutAfterAnIncompleteStop(t *testing.T) {
	const closeTimeout = 5 * time.Second
	svc := newStuck(t)
	r := startStuck(t, svc, closeTimeout)

	began := time.Now()
	err := r.stop(t)
	elapsed := time.Since(began)

	require.ErrorIs(t, err, ErrForcedStopIncomplete)
	require.ErrorIs(t, err, ErrProcessStillRunning)
	// The drain, the forced stop and the short wait: 5 s + 1 s + 1 s = 7 s. Waiting
	// a whole close timeout for the processes would take 11 s. The bound is
	// between the two, with two seconds to spare on a slow machine.
	assert.Less(t, elapsed, 9*time.Second, "Run waited a full close timeout for processes after an incomplete stop")
}

// probing looks at the diagnostic servers while it is stopped.
type probing struct {
	urls  []string
	codes chan int
}

func (probing) PreRun(context.Context) error { return nil }
func (probing) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (p probing) Shutdown(context.Context) error {
	for _, url := range p.urls {
		code := -1
		if resp, err := noKeepAlive.Get(url); err == nil { //nolint:noctx // bounded by the client timeout
			code = resp.StatusCode
			_ = resp.Body.Close()
		}
		p.codes <- code
	}
	return nil
}

// The diagnostic servers stop last: while the application drains, and while its
// own processes stop, the metrics can be scraped and a profile taken.
func TestServer_DiagnosticServersStopLast(t *testing.T) {
	metricsAddress, pprofAddress := freeAddress(t), freeAddress(t)
	probe := probing{
		urls:  []string{"http://" + metricsAddress + "/metrics", "http://" + pprofAddress + "/debug/pprof/"},
		codes: make(chan int, 2),
	}
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(metricsAddress),
		WithPprofAddress(pprofAddress),
		WithPprof(true),
		WithCloseTimeout(2*time.Second),
		WithProcesses(probe),
	)

	require.NoError(t, runUntilCanceled(t, srv))

	assert.Equal(t, http.StatusOK, receive(t, probe.codes), "metrics were gone when the application stopped")
	assert.Equal(t, http.StatusOK, receive(t, probe.codes), "pprof was gone when the application stopped")
}

// Processes stop in reverse order of their start: the HTTP gateway first, then
// gRPC, telemetry and the application's own, and the diagnostic servers last.
func TestServer_StopOrder(t *testing.T) {
	srv := NewServer(WithLogger(quietLogger()), WithTelemetry(), WithPprof(true), WithProcesses(worker{}))

	processes := srv.buildProcesses().processes

	names := make([]string, len(processes))
	for i := len(processes) - 1; i >= 0; i-- { // the order of stopping
		names[len(processes)-1-i] = fmt.Sprintf("%T", processes[i])
	}
	assert.Equal(t, []string{
		"*gateway.Server", "*grpc.Server", "*telemetry.Service", "server.worker", "*pprof.Server", "*metrics.Server",
	}, names)
}

// selfWrapping wraps itself: errors.Is on it never returns.
type selfWrapping struct{}

func (selfWrapping) Error() string   { return "self wrapping" }
func (s selfWrapping) Unwrap() error { return s }

// panickingIsError panics when it is asked whether it is another error.
type panickingIsError struct{}

func (panickingIsError) Error() string { return "panicking Is" }
func (panickingIsError) Is(error) bool { panic("Is") }

// wide is a join of many errors, each one a join again: a tree no walk can
// finish.
func wide(depth int) error {
	if depth == 0 {
		return errors.New("leaf")
	}
	return errors.Join(wide(depth-1), wide(depth-1))
}

func TestChainHas(t *testing.T) {
	target := errors.New("target")

	assert.True(t, chainHas(target, target))
	assert.True(t, chainHas(fmt.Errorf("a: %w", fmt.Errorf("b: %w", target)), target))
	assert.True(t, chainHas(errors.Join(errors.New("other"), fmt.Errorf("a: %w", target)), target))
	assert.False(t, chainHas(errors.New("other"), target))
	assert.False(t, chainHas(nil, target))
	assert.False(t, chainHas(selfWrapping{}, target), "a chain that wraps itself does not end")
	assert.False(t, chainHas(panickingIsError{}, target), "the Is method of the application is not asked")
	assert.False(t, chainHas(fmt.Errorf("a: %w", (*brokenWrapper)(nil)), target), "an Unwrap that panics ends the walk")

	// The budget is one for the whole walk: a tree that has no end, and a join of a
	// million leaves, are asked no more often than the budget, counted in the
	// Unwrap calls they receive
	asked := new(atomic.Int64)
	var endless func() []error
	endless = func() []error { return []error{countedNode{asked, endless}, countedNode{asked, endless}} }
	assert.False(t, chainHas(countedNode{asked, endless}, target))
	assert.LessOrEqual(t, asked.Load(), int64(maxChainNodes), "the tree was walked beyond the budget")

	asked.Store(0)
	leaves := make([]error, 1_000_000)
	for i := range leaves {
		leaves[i] = countedLeaf{asked}
	}
	assert.False(t, chainHas(errors.Join(leaves...), target))
	assert.LessOrEqual(t, asked.Load(), int64(maxChainNodes), "the siblings were walked beyond the budget")
	assert.False(t, chainHas(wide(20), target), "a tree of a million errors is not walked")
}

// countedNode is a join that counts the times it is asked what it wraps.
type countedNode struct {
	asked *atomic.Int64
	kids  func() []error
}

func (countedNode) Error() string { return "node" }
func (n countedNode) Unwrap() []error {
	n.asked.Add(1)
	return n.kids()
}

// countedLeaf is a wrapper of nothing that counts the times it is asked.
type countedLeaf struct{ asked *atomic.Int64 }

func (countedLeaf) Error() string { return "leaf" }
func (l countedLeaf) Unwrap() error {
	l.asked.Add(1)
	return nil
}

// stoppedBadly is a process whose Shutdown returns what the test says, and that
// stops running when it is shut down.
type stoppedBadly struct {
	err  error
	done chan struct{}
	once sync.Once
}

func (*stoppedBadly) PreRun(context.Context) error { return nil }
func (s *stoppedBadly) Run(context.Context) error {
	<-s.done
	return nil
}
func (s *stoppedBadly) Shutdown(context.Context) error {
	s.once.Do(func() { close(s.done) })
	return s.err
}

// What Run does with the error a process returns from Shutdown is bounded and
// cannot panic: one that wraps itself does not hang it, and one whose Is panics
// does not end the process. Both come back in the error of Run.
func TestServer_ShutdownErrorsOfTheApplicationAreInspectedSafely(t *testing.T) {
	for name, failure := range map[string]error{
		"self wrapping":    selfWrapping{},
		"panicking Is":     panickingIsError{},
		"panicking Unwrap": panickingWrapper{},
		"a tree":           wide(20),
	} {
		t.Run(name, func(t *testing.T) {
			srv := newRunServer(t, &stoppedBadly{err: failure, done: make(chan struct{})})
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() { result <- srv.Run(ctx) }()
			time.Sleep(300 * time.Millisecond)
			cancel()

			select {
			case err := <-result:
				require.Error(t, err, "the error of the shutdown was lost")
			case <-time.After(15 * time.Second):
				t.Fatal("Run did not return")
			}
		})
	}
}

// panickingService panics when it is registered: the gRPC server prepares after
// the diagnostic servers have bound their addresses, and binds its own.
type panickingService struct{ calls }

func (panickingService) RegisterGRPC(*grpc.Server) { panic("cannot register") }

// A panic in the preparation of a start does not leave the addresses that were
// bound: the processes prepared before it are stopped, and the gRPC server
// releases its own, before the panic goes on.
func TestServer_PanicInPreRunReleasesTheAddresses(t *testing.T) {
	addresses := map[string]string{
		"grpc": freeAddress(t), "metrics": freeAddress(t), "pprof": freeAddress(t), "http": freeAddress(t),
	}
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(addresses["grpc"]),
		WithHTTPAddress(addresses["http"]),
		WithMetricsAddress(addresses["metrics"]),
		WithPprofAddress(addresses["pprof"]), WithPprof(true),
		WithCloseTimeout(time.Second),
		WithServices(panickingService{calls{func() error { return nil }}}),
	)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = srv.Run(context.Background())
	}()

	require.Equal(t, "cannot register", recovered, "the panic did not go on")
	for name, address := range addresses {
		listener, err := net.Listen("tcp", address)
		if assert.NoError(t, err, "the address of the %s server is still bound", name) {
			_ = listener.Close()
		}
	}
}
