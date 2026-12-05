package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// A caller that gives up while the telemetry is being published, here in the line
// the server writes once the logger is the default, gets the start rolled back, and
// no process is started.
func TestServer_ContextCanceledWhilePublishingStartsNoProcess(t *testing.T) {
	restoreGlobals(t)
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	srv.telemetryEnabled = true
	srv.cfg.Telemetry.Logging.Enabled = true
	srv.cfg.Telemetry.Logging.Backend = "global"

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv.logger = slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "setting logger as global default",
		run:     func() { once.Do(func() { close(entered); <-release }) },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	receive(t, entered)
	cancel()
	close(release)

	require.NoError(t, receive(t, result))
	assert.True(t, worker.prepared.Load(), "the process was not prepared, which this test needs")
	assert.False(t, worker.started.Load(), "a process was started after the context had ended")
	assert.True(t, worker.stopped.Load(), "the prepared process was not rolled back")
}

// A publication that does not return, by a panic or by runtime.Goexit, leaves every
// process prepared: they are stopped again before it goes on.
func TestServer_PublishThatDoesNotReturnStopsEveryPreparedProcess(t *testing.T) {
	for name, publish := range map[string]func(context.Context){
		"panic":  func(context.Context) { panic("publishing") },
		"Goexit": func(context.Context) { goruntime.Goexit() },
	} {
		t.Run(name, func(t *testing.T) {
			worker := new(lifecycle)
			srv := newRunServer(t, worker)
			srv.logger = quietLogger()

			result := make(chan any, 1)
			go func() {
				var panicked any
				defer func() { result <- panicked }()
				defer func() { panicked = recover() }()
				srv.publish(context.Background(), []Process{worker}, publish)
			}()
			recovered := receive(t, result)

			if name == "panic" {
				assert.Equal(t, "publishing", recovered, "the panic did not go on")
			}
			assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
		})
	}
}

// goexiting is a log handler that ends the goroutine it is called on, as a handler
// that calls runtime.Goexit does, for the records it is told to.
type goexiting struct {
	slog.Handler
	when func(slog.Record) bool
}

func (h goexiting) Handle(ctx context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler takes the record by value
	if h.when(record) {
		goruntime.Goexit()
	}
	return h.Handler.Handle(ctx, record)
}

func (h goexiting) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

// registrarPanicking registers on the gRPC server by panicking, as code of the
// application may.
type registrarPanicking struct{}

func (registrarPanicking) RegisterGRPC(*grpc.Server) { panic("registration") }

func (registrarPanicking) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

// runRecovering runs the server on a goroutine, and reports what it panicked with,
// whether the goroutine ended, and whether it ended with a panic or in another way.
func runRecovering(t *testing.T, srv *Server) (recovered any) {
	t.Helper()
	result := make(chan any, 1)
	go func() {
		var panicked any
		defer func() { result <- panicked }() // also when the goroutine is ended by Goexit
		defer func() { panicked = recover() }()
		_ = srv.Run(context.Background())
	}()
	return receive(t, result)
}

// assertPortsFree checks that the addresses can be bound again.
func assertPortsFree(t *testing.T, addresses ...string) {
	t.Helper()
	for _, address := range addresses {
		l, err := net.Listen("tcp", address)
		if assert.NoError(t, err, "the listener of %s was left open", address) {
			require.NoError(t, l.Close())
		}
	}
}

// A start that fails after some of the servers have bound their addresses gives
// them back whatever the log handler of the application does: it ends the goroutine
// of the rollback, for the records of errors, with runtime.Goexit. The gRPC server
// panics in its registration after the metrics server has bound its address.
func TestServer_RollbackDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	srv := newRunServer(t, new(lifecycle))
	WithServices(registrarPanicking{})(srv)
	srv.logger = slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when:    func(r slog.Record) bool { return r.Level >= slog.LevelError },
	})

	recovered := runRecovering(t, srv)

	assert.Equal(t, "registration", recovered, "the panic did not reach the caller of Run")
	assertPortsFree(t, srv.cfg.GRPCAddress, srv.cfg.HTTPAddress, srv.cfg.MetricsAddress)
}

// The same for a start that ends while the telemetry is published: the log handler
// ends the goroutine of Publish, and the rollback, which logs an error, goes on.
func TestServer_PublishRollbackDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	restoreGlobals(t)
	endpoint := httptest.NewServer(&collector{})
	t.Cleanup(endpoint.Close)
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	WithTelemetry()(srv)
	WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true)(srv)
	srv.cfg.Telemetry.Logging.Enabled = true
	srv.cfg.Telemetry.Logging.Backend = "global"
	srv.logger = slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when: func(r slog.Record) bool {
			return r.Level >= slog.LevelError || r.Message == "setting logger as global default"
		},
	})

	recovered := runRecovering(t, srv)

	assert.Nil(t, recovered, "the goroutine was not ended by the handler, which this test needs")
	assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
	assert.False(t, worker.started.Load(), "a process was started")
	assertPortsFree(t, srv.cfg.GRPCAddress, srv.cfg.HTTPAddress, srv.cfg.MetricsAddress)
	assert.False(t, recordsSpans(), "the providers of the server that did not start are still published")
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
	pprofAddress := freeAddress(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	svc := calls{func() error { once.Do(func() { close(started) }); <-release; return nil }}
	r := start(t, WithLogger(logger), WithPprof(true), WithPprofAddress(pprofAddress), WithServices(svc))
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
	receive(t, started)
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

// goexitingError is an error of the application whose Error method ends the goroutine
// that asks for its text.
type goexitingError struct{}

func (goexitingError) Error() string { goruntime.Goexit(); return "" }

// A PreRun that fails with an error whose Error method panics, or ends the goroutine,
// does not keep the processes prepared before it bound: they are stopped first, and
// the text of the error is asked for by nobody until the caller does. fmt.Errorf
// would ask for it at once, and ends the goroutine of Run for the second kind.
func TestServer_PreRunErrorWhoseErrorMethodMisbehavesStillRollsBack(t *testing.T) {
	for name, cause := range map[string]error{"panics": panickingError{}, "ends the goroutine": goexitingError{}} {
		t.Run(name, func(t *testing.T) {
			worker := new(lifecycle)
			srv := newRunServer(t, worker, failingPreRun{err: cause})

			var err error
			finished := make(chan any, 1)
			go func() {
				var panicked any
				defer func() { finished <- panicked }() // also when the goroutine is ended by Goexit
				defer func() { panicked = recover() }()
				err = srv.Run(context.Background())
			}()

			assert.Nil(t, receive(t, finished), "Run asked for the text of the error of the application")
			require.Error(t, err, "Run did not return, or returned no error")
			require.ErrorIs(t, err, cause)
			assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
			assertPortsFree(t, srv.cfg.MetricsAddress)
		})
	}
}

// exitingRun is a process whose Run ends its goroutine instead of returning.
type exitingRun struct{ lifecycle }

func (*exitingRun) Run(context.Context) error { goruntime.Goexit(); return nil }

// exitingAfterStop is a process whose Run waits to be stopped, and then ends its
// goroutine instead of returning.
type exitingAfterStop struct {
	lifecycle
	started chan struct{}
}

func (p *exitingAfterStop) Run(ctx context.Context) error {
	close(p.started)
	<-ctx.Done()
	goruntime.Goexit()
	return nil
}

// A process that ends its goroutine in Run has not returned, and a server that is
// running must not go on as if it were: it fails, and stops the rest. Once the server
// has begun to stop, such a Run counts as having returned, and nothing is reported.
func TestServer_ProcessThatEndsItsGoroutineInRun(t *testing.T) {
	t.Run("while the server runs it fails the server", func(t *testing.T) {
		srv := newRunServer(t, new(exitingRun))
		result := make(chan error, 1)
		go func() { result <- srv.Run(context.Background()) }()

		err := receive(t, result)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrRunDidNotReturn)
	})

	t.Run("during the stop it counts as having returned", func(t *testing.T) {
		process := &exitingAfterStop{started: make(chan struct{})}
		srv := newRunServer(t, process)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		receive(t, process.started)
		cancel()

		require.NoError(t, receive(t, result), "a Run that ended its goroutine during the stop was reported")
	})
}

// failingRun is a process whose Run fails at once, and which notes that it was stopped.
type failingRun struct {
	err     error
	stopped chan struct{}
	once    *sync.Once
}

func (failingRun) PreRun(context.Context) error { return nil }
func (f failingRun) Run(context.Context) error  { return f.err }
func (f failingRun) Shutdown(context.Context) error {
	f.once.Do(func() { close(f.stopped) })
	return nil
}

// seesStopOnLog is a log handler that notes whether a process had been stopped by the
// time it was given one message.
type seesStopOnLog struct {
	slog.Handler
	msg     string
	stopped <-chan struct{}
	saw     *atomic.Bool
	first   *atomic.Bool
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h seesStopOnLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == h.msg && h.first.CompareAndSwap(false, true) { // the first one
		select {
		case <-h.stopped:
			h.saw.Store(true)
		case <-time.After(3 * time.Second):
		}
	}
	return h.Handler.Handle(ctx, record)
}

// A process that fails starts the stop of the server before the failure is logged: the
// log handler is code of the application, and the processes are stopped first.
func TestServer_ProcessFailureBeginsTheStopBeforeItIsLogged(t *testing.T) {
	failing := failingRun{err: errors.New("the process failed"), stopped: make(chan struct{}), once: new(sync.Once)}
	var saw atomic.Bool
	logger := slog.New(seesStopOnLog{
		Handler: slog.NewTextHandler(io.Discard, nil), msg: "process error", stopped: failing.stopped, saw: &saw, first: new(atomic.Bool),
	})
	srv := newRunServer(t, failing)
	srv.logger = logger

	err := srv.Run(context.Background())

	require.Error(t, err)
	assert.True(t, saw.Load(), "the failure was logged before the processes were stopped")
}
