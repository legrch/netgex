package server_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

// lifecycle is a process that notes what the server did with it.
type lifecycle struct{ prepared, started, stopped atomic.Bool }

func (l *lifecycle) PreRun(context.Context) error { l.prepared.Store(true); return nil }
func (l *lifecycle) Shutdown(context.Context) error {
	l.stopped.Store(true)
	return nil
}

func (l *lifecycle) Run(ctx context.Context) error {
	l.started.Store(true)
	<-ctx.Done()
	return nil
}

// A caller that gave up while the processes were being prepared gets them rolled
// back, and no process is started.
func TestServer_ContextCanceledBeforeTheStartStartsNoProcess(t *testing.T) {
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, srv.Run(ctx))

	assert.True(t, worker.prepared.Load(), "the process was not prepared, which this test needs")
	assert.False(t, worker.started.Load(), "a process was started for a server that was given up")
	assert.True(t, worker.stopped.Load(), "the prepared process was not rolled back")
}

// instrumentedWorker takes a tracer and an instrument from the OpenTelemetry globals
// when it starts, as a worker of the application does, and uses them at once.
type instrumentedWorker struct{ started chan struct{} }

func (instrumentedWorker) PreRun(context.Context) error   { return nil }
func (instrumentedWorker) Shutdown(context.Context) error { return nil }
func (w instrumentedWorker) Run(ctx context.Context) error {
	tracer := otel.Tracer("worker")
	counter, err := otel.Meter("worker").Int64Counter("netgex_worker_probe_total")
	if err != nil {
		return err
	}
	// Recorded before the test is told, and the server is stopped after that: what
	// reaches the collector does not depend on how the stop is scheduled against
	// the worker
	_, span := tracer.Start(context.Background(), "worker-span")
	span.End()
	counter.Add(context.Background(), 1)
	close(w.started)
	<-ctx.Done()
	return nil
}

// The providers are the process-wide ones before a process runs: what a worker takes
// from the globals as it starts belongs to this server, and reaches its collector.
func TestServer_WorkersStartWithThisServersProviders(t *testing.T) {
	restoreGlobals(t)
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	worker := instrumentedWorker{make(chan struct{})}
	r := start(t, server.WithTelemetry(), server.WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true), server.WithProcesses(worker))
	testkit.Receive(t, worker.started)
	require.NoError(t, r.stop(t)) // flushes the spans and the metrics

	assert.True(t, c.saw("worker-span"), "the tracer the worker took at its start does not reach this server")
	assert.True(t, c.saw("netgex_worker_probe_total"), "the instrument the worker took at its start does not reach this server")
}

// leavingService does not return from RegisterGRPC, which the gRPC server calls
// in its PreRun, after the diagnostic servers have bound their addresses: it ends
// the preparation the way its how says.
type leavingService struct {
	calls
	how func()
}

func (l leavingService) RegisterGRPC(*grpc.Server) { l.how() }

// panicOnLog is a log handler that panics on one message.
type panicOnLog struct {
	slog.Handler
	msg string
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h panicOnLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == h.msg {
		panic("the log handler panics")
	}
	return h.Handler.Handle(ctx, record)
}

// preRunServer is a server whose gRPC service leaves the preparation by how, and
// the addresses it binds.
func preRunServer(t *testing.T, logger *slog.Logger, how func(), extra ...server.Option) (srv *server.Server, addresses map[string]string) {
	t.Helper()
	addresses = map[string]string{
		"grpc": testkit.FreeAddress(t), "metrics": testkit.FreeAddress(t), "pprof": testkit.FreeAddress(t), "http": testkit.FreeAddress(t),
	}
	return server.NewServer(append([]server.Option{
		server.WithLogger(logger),
		server.WithGRPCAddress(addresses["grpc"]),
		server.WithHTTPAddress(addresses["http"]),
		server.WithMetricsAddress(addresses["metrics"]),
		server.WithPprofAddress(addresses["pprof"]), server.WithPprof(true),
		server.WithCloseTimeout(time.Second),
		server.WithServices(leavingService{calls{func() error { return nil }}, how}),
	}, extra...)...), addresses
}

func assertAddressesReleased(t *testing.T, addresses map[string]string) {
	t.Helper()
	for name, address := range addresses {
		listener, err := net.Listen("tcp", address)
		if assert.NoError(t, err, "the address of the %s server is still bound", name) {
			_ = listener.Close()
		}
	}
}

// A PreRun that does not return, by runtime.Goexit, has not prepared its process:
// the ones prepared before it are stopped, as for an error. It does not depend on
// the value a recover returns, for there is none.
func TestServer_GoexitInPreRunReleasesTheAddresses(t *testing.T) {
	srv, addresses := preRunServer(t, testkit.QuietLogger(), goruntime.Goexit)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(context.Background())
		t.Error("Run returned: the start went on")
	}()
	testkit.Receive(t, done)

	assertAddressesReleased(t, addresses)
}

// The rollback does not depend on the logger: one that panics when it is told of
// the failed preparation costs it nothing, and the panic of the preparation goes on.
func TestServer_PanicInPreRunReleasesTheAddressesWithAPanickingLogger(t *testing.T) {
	logger := slog.New(panicOnLog{Handler: slog.NewTextHandler(io.Discard, nil), msg: "pre-run did not return"})
	srv, addresses := preRunServer(t, logger, func() { panic("cannot register") })

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = srv.Run(context.Background())
	}()

	require.Equal(t, "cannot register", recovered, "the panic did not go on")
	assertAddressesReleased(t, addresses)
}

const nilPanicChild = "NETGEX_NIL_PANIC_CHILD"

// panic(nil) under GODEBUG=panicnil=1 is a panic that recover() reports as none:
// the preparation did not return, and does not count as one that succeeded. It
// runs in a process of its own, with the setting.
func TestServer_PanicNilInPreRunIsNotASuccessfulStart(t *testing.T) {
	if os.Getenv(nilPanicChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestServer_PanicNilInPreRunIsNotASuccessfulStart$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), nilPanicChild+"=1", "GODEBUG=panicnil=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestServer_PanicNilInPreRunIsNotASuccessfulStart ", "the child did not run the test")
		return
	}

	srv, addresses := preRunServer(t, testkit.QuietLogger(), func() { panic(nil) })
	// A start that went on would serve until this ends
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	returned := false
	func() {
		defer func() { _ = recover() }() // nil under the setting
		_ = srv.Run(ctx)
		returned = true
	}()

	assert.False(t, returned, "Run took a panic(nil) in PreRun for a start that succeeded")
	assertAddressesReleased(t, addresses)
}

// callerWorker is a process that watches the caller's context, not the one the
// server gives it, and returns its error when told to, which the test does once that
// context says it has ended.
type callerWorker struct {
	caller   context.Context
	proceed  chan struct{}
	returned chan struct{}
}

func (callerWorker) PreRun(context.Context) error   { return nil }
func (callerWorker) Shutdown(context.Context) error { return nil }
func (w callerWorker) Run(context.Context) error {
	defer close(w.returned)
	<-w.proceed
	return w.caller.Err()
}

// lateDone is a context that reports its end through Err first, and closes Done later,
// when the test says so: for a while a process can see the end of it that the server,
// which waits on Done, has not noticed.
type lateDone struct {
	context.Context
	ended atomic.Bool
	done  chan struct{}
}

func (c *lateDone) Done() <-chan struct{} { return c.done }
func (c *lateDone) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

// A process that watches the caller's context and returns its error the moment it
// ends, before the server has noticed and said it is stopping, has done what it was
// asked to: the caller's context ending is a stop as much as the flag is. The server
// is held where it waits for Done, which closes after the process has returned, so
// that the process is always first.
func TestServer_ProcessReturningTheCallersErrorBeforeTheServerNoticesHasNotFailed(t *testing.T) {
	ctx := &lateDone{Context: context.Background(), done: make(chan struct{})}
	worker := callerWorker{caller: ctx, proceed: make(chan struct{}), returned: make(chan struct{})}
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(testkit.FreeAddress(t)),
		server.WithHTTPAddress(testkit.FreeAddress(t)),
		server.WithMetricsAddress(testkit.FreeAddress(t)),
		server.WithPprofAddress(testkit.FreeAddress(t)),
		server.WithCloseTimeout(2*time.Second),
		server.WithProcesses(worker),
	)
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	time.Sleep(3 * server.StartupDelay)

	ctx.ended.Store(true)
	close(worker.proceed)
	testkit.Receive(t, worker.returned)
	time.Sleep(200 * time.Millisecond) // the server has looked at what the process returned
	close(ctx.done)

	require.NoError(t, testkit.Receive(t, result), "a process that returned the error of the caller's context failed")
}

// panicEverywhere is a log handler that panics on everything it is asked, as one
// that is broken, or closed, does.
type panicEverywhere struct{}

func (panicEverywhere) Enabled(context.Context, slog.Level) bool { return true }

func (panicEverywhere) Handle(context.Context, slog.Record) error { panic("the log handler is broken") }
func (panicEverywhere) WithAttrs([]slog.Attr) slog.Handler        { panic("the log handler is broken") }
func (panicEverywhere) WithGroup(string) slog.Handler             { panic("the log handler is broken") }

// failingPreRun is a process that cannot be prepared.
type failingPreRun struct{ err error }

func (f failingPreRun) PreRun(context.Context) error { return f.err }
func (failingPreRun) Run(context.Context) error      { return nil }
func (failingPreRun) Shutdown(context.Context) error { return nil }

// A log handler that panics on every record costs the lifecycle of the server
// nothing: a panic in the registration of a service, and an error returned by a
// PreRun, each release every address that was bound, the panic of the registration
// goes on and the error is returned, and a start and a stop that went well end
// without a word of the log, in the goroutines of the shutdown too.
func TestServer_LogHandlerThatPanicsDoesNotBreakTheLifecycle(t *testing.T) {
	broken := slog.New(panicEverywhere{})

	t.Run("registration panic", func(t *testing.T) {
		srv, addresses := preRunServer(t, broken, func() { panic("cannot register") })
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = srv.Run(context.Background())
		}()
		require.Equal(t, "cannot register", recovered, "the panic of the registration was lost")
		assertAddressesReleased(t, addresses)
	})

	t.Run("pre-run error", func(t *testing.T) {
		failure := errors.New("cannot prepare")
		srv, addresses := preRunServer(t, broken, func() {}, server.WithProcesses(failingPreRun{failure}))
		err := srv.Run(context.Background())
		require.ErrorIs(t, err, failure)
		assertAddressesReleased(t, addresses)
	})

	t.Run("start and stop", func(t *testing.T) {
		srv, addresses := preRunServer(t, broken, func() {})
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		time.Sleep(3 * server.StartupDelay)
		cancel()
		require.NoError(t, testkit.Receive(t, result))
		assertAddressesReleased(t, addresses)
	})
}

// streamWorkers counts the goroutines of the gRPC stream workers of the process.
func streamWorkers() int {
	stacks := make([]byte, 1<<20)
	stacks = stacks[:goruntime.Stack(stacks, true)]
	return strings.Count(string(stacks), "grpc.(*Server).serverWorker")
}

// A registration that panics leaves no stream worker behind: the gRPC server was
// made, and had started them, before it was stored, and the rollback stops it.
func TestServer_PanicInRegistrationLeavesNoStreamWorkers(t *testing.T) {
	before := streamWorkers()
	srv, addresses := preRunServer(t, testkit.QuietLogger(), func() { panic("cannot register") },
		server.WithGRPCServerOptions(grpc.NumStreamWorkers(8)))

	func() {
		defer func() { _ = recover() }()
		_ = srv.Run(context.Background())
	}()

	assertAddressesReleased(t, addresses)
	assert.Eventually(t, func() bool { return streamWorkers() <= before }, 5*time.Second, 10*time.Millisecond,
		"stream workers are left after the registration panicked: %d, were %d", streamWorkers(), before)
}

// A caller that gives up while the telemetry is being published, here in the line
// the server writes once the logger is the default, gets the start rolled back, and
// no process is started.
func TestServer_ContextCanceledWhilePublishingStartsNoProcess(t *testing.T) {
	restoreGlobals(t)
	worker := new(lifecycle)
	options, _ := loopback(t)
	srv := server.NewServer(slices.Concat(
		[]server.Option{globalLogging(), server.WithTelemetry()}, options, []server.Option{server.WithProcesses(worker)},
	)...)

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	server.WithLogger(slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "setting logger as global default",
		run:     func() { once.Do(func() { close(entered); <-release }) },
	}))(srv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	testkit.Receive(t, entered)
	cancel()
	close(release)

	require.NoError(t, testkit.Receive(t, result))
	assert.True(t, worker.prepared.Load(), "the process was not prepared, which this test needs")
	assert.False(t, worker.started.Load(), "a process was started after the context had ended")
	assert.True(t, worker.stopped.Load(), "the prepared process was not rolled back")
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
func runRecovering(t *testing.T, srv *server.Server) (recovered any) {
	t.Helper()
	result := make(chan any, 1)
	go func() {
		var panicked any
		defer func() { result <- panicked }() // also when the goroutine is ended by Goexit
		defer func() { panicked = recover() }()
		_ = srv.Run(context.Background())
	}()
	return testkit.Receive(t, result)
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
	options, addresses := loopback(t)
	srv := server.NewServer(append(options, server.WithProcesses(new(lifecycle)), server.WithServices(registrarPanicking{}))...)
	server.WithLogger(slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when:    func(r slog.Record) bool { return r.Level >= slog.LevelError },
	}))(srv)

	recovered := runRecovering(t, srv)

	assert.Equal(t, "registration", recovered, "the panic did not reach the caller of Run")
	assertPortsFree(t, addresses...)
}

// The same for a start that ends while the telemetry is published: the log handler
// ends the goroutine of Publish, and the rollback, which logs an error, goes on.
func TestServer_PublishRollbackDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	restoreGlobals(t)
	endpoint := httptest.NewServer(&collector{})
	t.Cleanup(endpoint.Close)
	worker := new(lifecycle)
	options, addresses := loopback(t)
	srv := server.NewServer(slices.Concat([]server.Option{globalLogging(), server.WithTelemetry()}, options, []server.Option{
		server.WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true), server.WithProcesses(worker),
	})...)
	server.WithLogger(slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when: func(r slog.Record) bool {
			return r.Level >= slog.LevelError || r.Message == "setting logger as global default"
		},
	}))(srv)

	recovered := runRecovering(t, srv)

	assert.Nil(t, recovered, "the goroutine was not ended by the handler, which this test needs")
	assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
	assert.False(t, worker.started.Load(), "a process was started")
	assertPortsFree(t, addresses...)
	assert.False(t, recordsSpans(), "the providers of the server that did not start are still published")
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
			options, addresses := loopback(t)
			srv := server.NewServer(append(options, server.WithProcesses(worker, failingPreRun{err: cause}))...)

			var err error
			finished := make(chan any, 1)
			go func() {
				var panicked any
				defer func() { finished <- panicked }() // also when the goroutine is ended by Goexit
				defer func() { panicked = recover() }()
				err = srv.Run(context.Background())
			}()

			assert.Nil(t, testkit.Receive(t, finished), "Run asked for the text of the error of the application")
			require.Error(t, err, "Run did not return, or returned no error")
			require.ErrorIs(t, err, cause)
			assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
			assertPortsFree(t, addresses...)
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

		err := testkit.Receive(t, result)

		require.Error(t, err)
		assert.ErrorIs(t, err, server.ErrRunDidNotReturn)
	})

	t.Run("during the stop it counts as having returned", func(t *testing.T) {
		process := &exitingAfterStop{started: make(chan struct{})}
		srv := newRunServer(t, process)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		testkit.Receive(t, process.started)
		cancel()

		require.NoError(t, testkit.Receive(t, result), "a Run that ended its goroutine during the stop was reported")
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
	server.WithLogger(logger)(srv)

	err := srv.Run(context.Background())

	require.Error(t, err)
	assert.True(t, saw.Load(), "the failure was logged before the processes were stopped")
}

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

type failing struct{ err error }

func (failing) PreRun(context.Context) error   { return nil }
func (f failing) Run(context.Context) error    { return f.err }
func (failing) Shutdown(context.Context) error { return nil }

func TestServer_FailedProcessStopsTheOthers(t *testing.T) {
	w := worker{done: make(chan struct{})}
	boom := errors.New("boom")
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(testkit.FreeAddress(t)),
		server.WithHTTPAddress(testkit.FreeAddress(t)),
		server.WithMetricsAddress(testkit.FreeAddress(t)),
		server.WithPprofAddress(testkit.FreeAddress(t)),
		server.WithCloseTimeout(2*time.Second),
		server.WithProcesses(w, failing{boom}),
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
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(testkit.FreeAddress(t)),
		server.WithHTTPAddress(testkit.FreeAddress(t)),
		server.WithMetricsAddress(testkit.FreeAddress(t)),
		server.WithPprofAddress(testkit.FreeAddress(t)),
		server.WithCloseTimeout(2*time.Second),
		server.WithProcesses(first, unpreparable{boom}),
	)

	err := srv.Run(context.Background())

	require.ErrorIs(t, err, boom)
	require.EqualError(t, err, "pre-run error: cannot prepare", "a clean cleanup must leave the error as it is")
	testkit.Receive(t, first.stopped)
}

// Every process that fails is reported, not only the one seen first: the others
// have their error queued by the time the server has stopped.
func TestServer_RunReportsEveryProcessFailure(t *testing.T) {
	first, second := errors.New("first process failed"), errors.New("second process failed")
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(testkit.FreeAddress(t)),
		server.WithHTTPAddress(testkit.FreeAddress(t)),
		server.WithMetricsAddress(testkit.FreeAddress(t)),
		server.WithPprofAddress(testkit.FreeAddress(t)),
		server.WithCloseTimeout(2*time.Second),
		server.WithProcesses(failing{first}, failing{second}),
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	err := testkit.Receive(t, result)
	require.ErrorIs(t, err, first)
	require.ErrorIs(t, err, second)
}

// With one failure there is nothing to join: the error is returned as it is.
func TestServer_RunReturnsASingleFailureUnjoined(t *testing.T) {
	boom := errors.New("boom")
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(testkit.FreeAddress(t)),
		server.WithHTTPAddress(testkit.FreeAddress(t)),
		server.WithMetricsAddress(testkit.FreeAddress(t)),
		server.WithPprofAddress(testkit.FreeAddress(t)),
		server.WithCloseTimeout(2*time.Second),
		server.WithProcesses(failing{boom}),
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	err := testkit.Receive(t, result)
	require.ErrorIs(t, err, boom)
	_, joined := err.(interface{ Unwrap() []error })
	assert.False(t, joined, "one failure was wrapped in a join")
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

func newRunServer(t *testing.T, processes ...server.Process) *server.Server {
	t.Helper()
	options, _ := loopback(t)
	return server.NewServer(append(options, server.WithProcesses(processes...))...)
}

// loopback is a quiet server on addresses of its own, which it returns as well.
func loopback(t *testing.T) (options []server.Option, addresses []string) {
	t.Helper()
	for range 4 {
		addresses = append(addresses, testkit.FreeAddress(t))
	}
	return []server.Option{
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(addresses[0]),
		server.WithHTTPAddress(addresses[1]),
		server.WithMetricsAddress(addresses[2]),
		server.WithPprofAddress(addresses[3]),
		server.WithCloseTimeout(2 * time.Second),
	}, addresses
}

// globalLogging has the server make its logger the default one of the process. It
// is a whole configuration, so it goes before every other option.
func globalLogging() server.Option {
	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = true
	cfg.Telemetry.Logging.Backend = "global"
	return server.WithConfig(cfg)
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
				testkit.Receive(t, started)

				require.NoError(t, testkit.Receive(t, result))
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
		testkit.Receive(t, started)
		cancel()

		require.NoError(t, testkit.Receive(t, result))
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
		testkit.Receive(t, started)

		require.NoError(t, testkit.Receive(t, result))
	})

	t.Run("a deadline of the worker's own is a failure", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		srv := newRunServer(t, workerEnding{err: func(context.Context) error { return context.DeadlineExceeded }, started: started})
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		testkit.Receive(t, started)
		cancel()

		require.ErrorIs(t, testkit.Receive(t, result), context.DeadlineExceeded)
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

	err := testkit.Receive(t, result)
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, http.ErrServerClosed)
	_, joined := err.(interface{ Unwrap() []error })
	assert.False(t, joined, "the error is not a single failure")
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

			require.ErrorIs(t, testkit.Receive(t, result), early)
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
		"grpc": testkit.FreeAddress(t), "metrics": testkit.FreeAddress(t), "pprof": testkit.FreeAddress(t), "http": testkit.FreeAddress(t),
	}
	srv := server.NewServer(
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(addresses["grpc"]),
		server.WithHTTPAddress(addresses["http"]),
		server.WithMetricsAddress(addresses["metrics"]),
		server.WithPprofAddress(addresses["pprof"]), server.WithPprof(true),
		server.WithCloseTimeout(time.Second),
		server.WithServices(panickingService{calls{func() error { return nil }}}),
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

// mockProcessWithExpectations is a mock implementation of the Process interface
type mockProcessWithExpectations struct {
	mock.Mock
}

func (m *mockProcessWithExpectations) PreRun(ctx context.Context) error {
	args := m.Called(ctx)
	return args.Error(0)
}

func (m *mockProcessWithExpectations) Run(ctx context.Context) error {
	args := m.Called(ctx)
	return args.Error(0)
}

func (m *mockProcessWithExpectations) Shutdown(ctx context.Context) error {
	args := m.Called(ctx)
	return args.Error(0)
}

func TestServer_Run_Success(t *testing.T) {
	// Arrange
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	process1 := new(mockProcessWithExpectations)
	process1.On("PreRun", mock.Anything).Return(nil)
	process1.On("Run", mock.Anything).Return(nil)
	process1.On("Shutdown", mock.Anything).Return(nil)

	process2 := new(mockProcessWithExpectations)
	process2.On("PreRun", mock.Anything).Return(nil)
	process2.On("Run", mock.Anything).Return(nil)
	process2.On("Shutdown", mock.Anything).Return(nil)

	// Create server with mocked processes
	s := newRunServer(t, process1, process2)

	// Cancel context after a delay to simulate graceful shutdown
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	// Act
	err := s.Run(ctx)

	// Assert
	require.NoError(t, err)
	process1.AssertExpectations(t)
	process2.AssertExpectations(t)
}
