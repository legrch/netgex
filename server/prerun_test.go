package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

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
func preRunServer(t *testing.T, logger *slog.Logger, how func(), extra ...Option) (srv *Server, addresses map[string]string) {
	t.Helper()
	addresses = map[string]string{
		"grpc": freeAddress(t), "metrics": freeAddress(t), "pprof": freeAddress(t), "http": freeAddress(t),
	}
	return NewServer(append([]Option{
		WithLogger(logger),
		WithGRPCAddress(addresses["grpc"]),
		WithHTTPAddress(addresses["http"]),
		WithMetricsAddress(addresses["metrics"]),
		WithPprofAddress(addresses["pprof"]), WithPprof(true),
		WithCloseTimeout(time.Second),
		WithServices(leavingService{calls{func() error { return nil }}, how}),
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
	srv, addresses := preRunServer(t, quietLogger(), runtime.Goexit)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(context.Background())
		t.Error("Run returned: the start went on")
	}()
	receive(t, done)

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

	srv, addresses := preRunServer(t, quietLogger(), func() { panic(nil) })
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
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(worker),
	)
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	time.Sleep(3 * StartupDelay)

	ctx.ended.Store(true)
	close(worker.proceed)
	receive(t, worker.returned)
	time.Sleep(200 * time.Millisecond) // the server has looked at what the process returned
	close(ctx.done)

	require.NoError(t, receive(t, result), "a process that returned the error of the caller's context failed")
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
		srv, addresses := preRunServer(t, broken, func() {}, WithProcesses(failingPreRun{failure}))
		err := srv.Run(context.Background())
		require.ErrorIs(t, err, failure)
		assertAddressesReleased(t, addresses)
	})

	t.Run("start and stop", func(t *testing.T) {
		srv, addresses := preRunServer(t, broken, func() {})
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- srv.Run(ctx) }()
		time.Sleep(3 * StartupDelay)
		cancel()
		require.NoError(t, receive(t, result))
		assertAddressesReleased(t, addresses)
	})
}

// streamWorkers counts the goroutines of the gRPC stream workers of the process.
func streamWorkers() int {
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	return strings.Count(string(stacks), "grpc.(*Server).serverWorker")
}

// A registration that panics leaves no stream worker behind: the gRPC server was
// made, and had started them, before it was stored, and the rollback stops it.
func TestServer_PanicInRegistrationLeavesNoStreamWorkers(t *testing.T) {
	before := streamWorkers()
	srv, addresses := preRunServer(t, quietLogger(), func() { panic("cannot register") },
		WithGRPCServerOptions(grpc.NumStreamWorkers(8)))

	func() {
		defer func() { _ = recover() }()
		_ = srv.Run(context.Background())
	}()

	assertAddressesReleased(t, addresses)
	assert.Eventually(t, func() bool { return streamWorkers() <= before }, 5*time.Second, 10*time.Millisecond,
		"stream workers are left after the registration panicked: %d, were %d", streamWorkers(), before)
}
