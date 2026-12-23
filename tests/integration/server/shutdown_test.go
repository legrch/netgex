package server_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

// A profile in progress holds up the pprof server's shutdown. The application's
// listeners must close without waiting for it.
func TestServer_ProfileDoesNotDelayTheApplication(t *testing.T) {
	pprofAddress := testkit.FreeAddress(t)
	r := start(t, server.WithPprofAddress(pprofAddress), server.WithCloseTimeout(3*time.Second))
	require.Eventually(t, func() bool { return listening(pprofAddress) }, 2*time.Second, 20*time.Millisecond)

	go func() {
		resp, err := http.Get("http://" + pprofAddress + "/debug/pprof/profile?seconds=30") //nolint:noctx // the server ends it
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	// The profile is under way once its handler is on a goroutine of the pprof server
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + pprofAddress + "/debug/pprof/goroutine?debug=2") //nolint:noctx // the server ends it
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		dump, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(dump), "pprof.Profile(")
	}, 5*time.Second, 20*time.Millisecond, "the profile did not start")
	r.cancel()

	for _, address := range []string{r.httpURL[len("http://"):], r.grpcAddress} {
		assert.Eventually(t, func() bool { return !listening(address) }, time.Second, 20*time.Millisecond,
			"listener %s is still open", address)
	}
	assert.True(t, listening(pprofAddress) || listening(r.metricsURL[len("http://"):]),
		"diagnostics stay available during the drain")
	require.Error(t, testkit.Receive(t, r.done), "the unfinished profile is still reported")
}

// idleConnection makes one request on a connection to address and keeps the
// connection, idle, as a client with keep-alive does.
func idleConnection(t *testing.T, address, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, address)
	require.NoError(t, err)
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	return conn, reader
}

// A stop gives every address back, and really stops each server, whatever the log
// handler does as each says it is shutting down: it ends the goroutine with
// runtime.Goexit. Each server stops, and releases its listener, before it logs.
// Closing a listener is not stopping a server: the gRPC server stops taking calls
// on a connection it has open, and the HTTP servers close their idle connections,
// only if their stop was begun.
func TestServer_StopDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	logger := slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when: func(r slog.Record) bool {
			return strings.HasPrefix(r.Message, "shutting down ") || strings.HasSuffix(r.Message, " shut down")
		},
	})
	pprofAddress := testkit.FreeAddress(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	svc := calls{func() error { once.Do(func() { close(started) }); <-release; return nil }}
	r := start(t, server.WithLogger(logger), server.WithPprof(true), server.WithPprofAddress(pprofAddress), server.WithServices(svc))
	grpcAddress, httpAddress, metricsAddress := r.grpcAddress, strings.TrimPrefix(r.httpURL, "http://"),
		strings.TrimPrefix(r.metricsURL, "http://")

	// A stream that stays open keeps the gRPC stop from finishing, so that it can
	// be looked at while it is under way
	conn := dial(t, grpcAddress)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	testkit.Receive(t, started)
	idle := map[string]struct {
		conn   net.Conn
		reader *bufio.Reader
	}{}
	for name, target := range map[string][2]string{
		"metrics": {metricsAddress, "/metrics"}, "gateway": {httpAddress, "/health"}, "pprof": {pprofAddress, "/debug/pprof/"},
	} {
		c, reader := idleConnection(t, target[0], target[1])
		idle[name] = struct {
			conn   net.Conn
			reader *bufio.Reader
		}{c, reader}
	}

	r.cancel()

	// The gRPC server is draining: a new call on the connection it has open is
	// refused, while the stream goes on. Without the stop, it would be answered
	require.Eventually(t, func() bool { return healthOf(t, conn, "") == healthpb.HealthCheckResponse_UNKNOWN },
		time.Second*3/2, 20*time.Millisecond, "the gRPC server did not begin to stop while its stream was open")

	// The stream ends, so that the stop goes on to the servers after gRPC, which have
	// closed the connections that were idle by the time it is over
	close(release)
	_ = r.stop(t)
	for name, c := range idle {
		require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		_, err := c.reader.ReadByte()
		require.ErrorIs(t, err, io.EOF, "%s: the idle connection was not closed by the stop", name)
	}

	assertPortsFree(t, grpcAddress, httpAddress, metricsAddress, pprofAddress)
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
	r := start(t, server.WithHealthServer(healthServer), server.WithProcesses(o))

	require.NoError(t, r.stop(t))
	assert.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, testkit.Receive(t, o.seen))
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
	r := start(t, server.WithCloseTimeout(append(closeTimeout, 300*time.Millisecond)[0]), server.WithServices(svc),
		server.WithGRPCServerOptions(grpc.Creds(creds), grpc.ConnectionTimeout(time.Minute)))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	stream, err := dial(t, r.grpcAddress).NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	testkit.Receive(t, svc.grpcEntered)

	creds.stall.Store(true)
	silent, err := net.Dial("tcp", r.grpcAddress)
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	testkit.Receive(t, creds.started)
	return r
}

// Run must not report a clean stop while a call it admitted is still being
// served on a server that could not be stopped.
func TestServer_RunReportsAStopThatDidNotComplete(t *testing.T) {
	svc := newStuck(t)
	r := startStuck(t, svc)

	err := r.stop(t)

	require.ErrorIs(t, err, server.ErrForcedStopIncomplete)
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
	testkit.Receive(t, svc.httpEntered)

	err := r.stop(t)

	require.ErrorIs(t, err, context.DeadlineExceeded, "the gateway drain timeout is missing")
	require.ErrorIs(t, err, server.ErrForcedStopIncomplete, "the incomplete gRPC stop is missing")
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
			testkit.Receive(t, started) // it is the stop that ends the worker, not a Run that never began
			cancel()

			require.NoError(t, testkit.Receive(t, result))
		})
	}
}

// An error other than those of a stop, returned after the stop, is a failure.
func TestServer_OtherErrorAfterTheStopIsAFailure(t *testing.T) {
	late := errors.New("failed while stopping")
	srv := newRunServer(t, workerEnding{err: func(context.Context) error { return late }})
	ctx, cancel := context.WithCancel(context.Background())
	cancelOnceStarted(srv, cancel)
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()

	require.ErrorIs(t, testkit.Receive(t, result), late)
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
func cancelOnceStarted(srv *server.Server, cancel context.CancelFunc) {
	var once sync.Once
	server.WithLogger(slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "starting process",
		run:     func() { once.Do(cancel) },
	}))(srv)
}

func runUntilCanceled(t *testing.T, srv *server.Server) error {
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
	server.WithCloseTimeout(200 * time.Millisecond)(srv)

	err := runUntilCanceled(t, srv)

	require.ErrorIs(t, err, server.ErrProcessStillRunning)
	assert.Contains(t, err.Error(), "process ")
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

// panickingWrapper panics in Unwrap, whatever the receiver.
type panickingWrapper struct{}

func (panickingWrapper) Error() string { return "panicking wrapper" }
func (panickingWrapper) Unwrap() error { panic("Unwrap") }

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

// Run holds to the short wait after a stop that did not complete: with a close
// timeout well above it, the wait for the processes does not take that long.
func TestServer_RunDoesNotWaitAFullCloseTimeoutAfterAnIncompleteStop(t *testing.T) {
	const closeTimeout = 5 * time.Second
	svc := newStuck(t)
	r := startStuck(t, svc, closeTimeout)

	began := time.Now()
	err := r.stop(t)
	elapsed := time.Since(began)

	require.ErrorIs(t, err, server.ErrForcedStopIncomplete)
	require.ErrorIs(t, err, server.ErrProcessStillRunning)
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
	metricsAddress, pprofAddress := testkit.FreeAddress(t), testkit.FreeAddress(t)
	probe := probing{
		urls:  []string{"http://" + metricsAddress + "/metrics", "http://" + pprofAddress + "/debug/pprof/"},
		codes: make(chan int, 2),
	}
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(testkit.FreeAddress(t)),
		server.WithHTTPAddress(testkit.FreeAddress(t)),
		server.WithMetricsAddress(metricsAddress),
		server.WithPprofAddress(pprofAddress),
		server.WithPprof(true),
		server.WithCloseTimeout(2*time.Second),
		server.WithProcesses(probe),
	)

	require.NoError(t, runUntilCanceled(t, srv))

	assert.Equal(t, http.StatusOK, testkit.Receive(t, probe.codes), "metrics were gone when the application stopped")
	assert.Equal(t, http.StatusOK, testkit.Receive(t, probe.codes), "pprof was gone when the application stopped")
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

// A process whose Shutdown never returns does not keep the others from stopping, and
// Run says that the stop is not complete.
func TestServer_RunReportsAShutdownThatNeverReturns(t *testing.T) {
	hung := newHolding(t, false, true)
	neighbor := prepared{stopped: make(chan struct{})}
	srv := newRunServer(t, neighbor, hung) // stopped last to first: hung goes first
	server.WithCloseTimeout(200 * time.Millisecond)(srv)

	err := runUntilCanceled(t, srv)

	require.ErrorIs(t, err, server.ErrShutdownTimeout)
	testkit.Receive(t, neighbor.stopped)
}
