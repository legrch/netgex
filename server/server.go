package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"

	"github.com/legrch/netgex/clientaddr"
	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/safe"
	"github.com/legrch/netgex/server/internal/errjoin"
	"github.com/legrch/netgex/server/internal/errmap"
	"github.com/legrch/netgex/service"
)

// Constants
const (
	// StartupDelay is the time to wait for processes to start before displaying the splash screen
	StartupDelay = 100 * time.Millisecond
)

// parseLogLevel converts the name of a level, in any case and with spaces around it, to
// slog.Level. "warning" is the same as "warn", and what slog.Level reads, such as
// "INFO+2", is a level too. Anything else is info.
func parseLogLevel(name string) slog.Level {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, "warning") {
		return slog.LevelWarn
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(name)); err != nil {
		return slog.LevelInfo
	}
	return level
}

// Process is an interface for components that can be started and stopped.
//
// PreRun is called first. If a later process fails to prepare, Run is never
// called, and Shutdown is called without it on every process that has been
// prepared: Shutdown must cope with a process that was prepared and never run.
//
// Shutdown runs on a goroutine of netgex, not on that of the caller of Run, so a
// panic in it is not one the caller can recover: it ends the program. It is held
// to a budget of CLOSE_TIMEOUT plus a short allowance. A Shutdown that overruns it
// is abandoned, not interrupted: it goes on running while Run stops the next
// process and then reports it, wrapping ErrShutdownTimeout.
type Process interface {
	PreRun(ctx context.Context) error
	Run(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// Server represents the main entry point for the application
type Server struct {
	cfg                          *config.Config
	processes                    []Process
	logger                       *slog.Logger
	services                     []service.Registrar
	grpcServerOptions            []grpc.ServerOption
	grpcUnaryServerInterceptors  []grpc.UnaryServerInterceptor
	grpcStreamServerInterceptors []grpc.StreamServerInterceptor
	errorMapper                  *errmap.Mapper
	requestLogErrors             bool
	requestLogNoRefusals         bool
	deadlinePolicy               DeadlinePolicy
	gwServerMuxOptions           []runtime.ServeMuxOption
	httpMiddleware               []func(http.Handler) http.Handler
	gwCORSEnabled                bool
	gwCORSOptions                cors.Options
	clientAddress                clientaddr.Source
	telemetryEnabled             bool
	healthServer                 *health.Server
	readinessEnabled             bool
	readinessChecks              []ReadinessCheck
	panicHandler                 func(ctx context.Context, method string, p any)
}

// NewServer creates a new Server with the given options
func NewServer(opts ...Option) *Server {
	s := &Server{
		cfg: config.NewConfig(),
	}

	// Apply options
	for _, opt := range opts {
		opt(s)
	}

	return s
}

// validate checks what the options could not refuse.
func (s *Server) validate() error {
	if err := s.deadlinePolicy.validate(); err != nil {
		return err
	}
	return validateReadiness(s.readinessChecks)
}

// Run starts the Server and all its processes
func (s *Server) Run(ctx context.Context) error {
	if err := s.validate(); err != nil {
		return err
	}

	// The level of the default logger is the application's own setting, applied
	// as it always was; what replaces a process-wide backend waits for Publish
	if s.logger == nil {
		s.logger = slog.Default()
		slog.SetLogLoggerLevel(parseLogLevel(s.cfg.LogLevel))
	}

	// The handler of the logger is code of the application: every line the server
	// writes, at the start, in a rollback and in the goroutines of a shutdown, goes
	// through one that cannot panic, and the components are given that logger.
	s.logger = safe.Logger(s.logger)

	s.logger.Info("starting application")

	built := s.buildProcesses()
	processes := built.processes

	// Run PreRun for all processes. When one fails, those prepared before it are
	// stopped again: preparing may have started providers, listeners or workers.
	for i := range processes {
		if err := s.preRun(ctx, processes, i); err != nil {
			// Released first, logged after: the log handler, and the Error method of
			// err, are code of the application
			errs := s.shutdown(ctx, processes[:i])
			s.logSafely(func() { s.logger.Error("pre-run error", "error", err) })
			return joinErrors(append([]error{errjoin.Wrap("pre-run error", err)}, errs...))
		}
	}

	// A caller that has given up while the processes were prepared gets them back
	// as they were, with nothing started: a Process.Run that begins now would only
	// be told to stop
	if ctx.Err() != nil {
		return s.stopUnstarted(ctx, processes, "context canceled before the start, stopped")
	}

	// The telemetry providers become the process-wide ones now, once every process
	// is prepared and the addresses are bound, and before any process runs: a
	// worker that takes a tracer or an instrument from the OpenTelemetry globals
	// when it starts gets this server's, not the ones of an earlier server or the
	// SDK's default. A start that fails from here on retires them, when the
	// telemetry service stops.
	s.publish(ctx, processes, built.publish)

	// The same, when the caller gave up while the providers were being published,
	// or while another server was installing them: nothing is started
	if ctx.Err() != nil {
		return s.stopUnstarted(ctx, processes, "context canceled while publishing, stopped")
	}

	// Create error channel, with room for every process: none blocks on it
	errCh := make(chan error, len(processes))

	// Processes watch a context of their own, with the caller's values. It ends
	// when the server starts to stop, whether the caller asked for that or a
	// process failed, and only after health has turned NOT_SERVING.
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRun()

	// stopping is set when this server begins to stop, before the processes are
	// told to. A process that ends with the error of a stop has not failed once
	// it is set, and not before: a context.Canceled that comes while the server is
	// running is the process's own. The caller's context ending is the same thing
	// said earlier: a process that watches it, and returns its error, can do so
	// before the server has noticed and set stopping.
	var stopping atomic.Bool

	// Start all processes
	var running sync.WaitGroup
	finished := make([]atomic.Bool, len(processes))
	for i, p := range processes {
		process := p
		index := i

		running.Add(1)
		go func() {
			defer running.Done()
			defer finished[index].Store(true)
			s.runProcess(ctx, runCtx, index, process, &stopping, errCh)
		}()
	}

	// Give processes a moment to start
	time.Sleep(StartupDelay)

	// Display splash screen after processes have started
	s.displaySplash()

	failure := s.waitForStop(ctx, errCh)
	stopping.Store(true)

	// Report NOT_SERVING before anything drains, so that no new work is sent
	// here in the meantime
	built.refuseWork()
	cancelRun()
	shutdownErrs := s.shutdown(ctx, processes)

	// Said after the stop: the log handler is code of the application
	var errs []error
	if failure != nil {
		s.logSafely(func() { s.logger.Error("process error", "error", failure) })
		errs = append(errs, failure)
	} else {
		s.logSafely(func() { s.logger.Info("context canceled, stopped") })
	}

	// A process that failed at the same moment, or while the others were
	// stopping, has its error queued: it is as much a failure of the run as the
	// one that was seen first
	errs = append(errs, s.collectRunErrors(&running, errCh, s.runWait(shutdownErrs), finished)...)
	errs = append(errs, shutdownErrs...)

	s.logger.Info("application stopped")
	return joinErrors(errs)
}

// runProcess runs one process and reports how it ended: an error that is not the
// error of a stop goes to errCh, and so does a Run that ended its goroutine, with
// runtime.Goexit, without returning, as the server must not go on as if the process
// were running.
func (s *Server) runProcess(
	ctx, runCtx context.Context, index int, process Process, stopping *atomic.Bool, errCh chan<- error,
) {
	returned := false
	defer func() {
		if !returned && !stopping.Load() && ctx.Err() == nil {
			errCh <- errjoin.Wrap(fmt.Sprintf("process %d error", index), ErrRunDidNotReturn)
		}
	}()
	s.logSafely(func() { s.logger.Info("starting process", "index", index) })
	err := process.Run(runCtx)
	returned = true
	if err != nil {
		if endedByStop(stopping.Load() || ctx.Err() != nil, err) || endedWithContext(ctx, err) {
			s.logDropped(index, err)
			return
		}
		errCh <- errjoin.Wrap(fmt.Sprintf("process %d error", index), err)
	}
}

// preRun prepares processes[i]. A PreRun that does not return, by a panic, a
// panic(nil) under GODEBUG=panicnil=1, which recover() does not tell from none, or
// runtime.Goexit, has not prepared it: the processes prepared before it have bound
// their addresses, and are stopped again, which releases them, as for an error,
// before the panic goes on. It is told by the PreRun not having returned, not by
// the value of a recover, and the rollback does not depend on the logger.
func (s *Server) preRun(ctx context.Context, processes []Process, i int) error {
	returned := false
	defer func() {
		if returned {
			return
		}
		s.shutdown(ctx, processes[:i])
		s.logSafely(func() { s.logger.Error("pre-run did not return", "process", i) })
	}()
	err := processes[i].PreRun(ctx)
	returned = true
	return err
}

// publish makes the telemetry providers the process-wide ones. Publish that does not
// return, by a panic of the application's error handler in OpenTelemetry's setter, a
// panic(nil) or runtime.Goexit, leaves every process prepared: they are stopped
// again, which releases the addresses and retires what the server had published,
// as for a PreRun, before the panic goes on.
func (s *Server) publish(ctx context.Context, processes []Process, publish func(context.Context)) {
	returned := false
	defer func() {
		if returned {
			return
		}
		s.shutdown(ctx, processes)
		s.logSafely(func() { s.logger.Error("publishing the telemetry did not return") })
	}()
	publish(ctx)
	returned = true
}

// logSafely runs a log call, and survives a log handler that panics or ends its
// goroutine with runtime.Goexit: it is called where either would end the rollback of
// a start or of a stop half way. What is to be released is released before it.
func (*Server) logSafely(write func()) { safe.Log(write) }

// waitForStop waits for the context to end or for a process to fail, and returns
// that failure, nil for the context. It logs nothing: the stop begins first.
func (*Server) waitForStop(ctx context.Context, errCh <-chan error) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

// ErrRunDidNotReturn is wrapped by the error Run returns for a process whose Run
// method ended its goroutine with runtime.Goexit, which is no return at all. Test
// for it with errors.Is.
var ErrRunDidNotReturn = errors.New("process Run did not return")

// ErrProcessStillRunning is wrapped by the error Run returns for a process whose
// Run method has not returned by the time the server gave up waiting for it after
// stopping it. The error names the process by its index. Test for it with
// errors.Is.
//
// Run returns without that process, and does not stop it: its goroutine, and one
// goroutine of the server that waits for it, stay until the stuck Run returns, if it
// ever does, and the process should end after this error.
var ErrProcessStillRunning = errors.New("process still running after it was stopped")

// logDropped notes an error of a stopped process that is not a failure. A bare
// context.Canceled or http.ErrServerClosed is routine; anything wrapping them is
// worth a line, as it may be hiding something.
func (s *Server) logDropped(index int, err error) {
	level := slog.LevelInfo
	if err == context.Canceled || err == http.ErrServerClosed { //nolint:errorlint // bare values only
		level = slog.LevelDebug
	}
	s.logger.Log(context.Background(), level, "process ended by the stop", "index", index, "error", err)
}

// forcedStopRunWait is how long Run waits for the processes' Run functions after
// a shutdown reported a stop that did not complete: they are not going to return,
// and the process should end.
const forcedStopRunWait = time.Second

// runWait is how long to wait for the processes' Run functions to return once
// the processes have been stopped: the close timeout, or a short fixed time after
// a stop that did not complete.
func (s *Server) runWait(shutdownErrs []error) time.Duration {
	for _, err := range shutdownErrs {
		if chainHas(err, ErrForcedStopIncomplete) {
			return min(forcedStopRunWait, s.cfg.CloseTimeout)
		}
	}
	return s.cfg.CloseTimeout
}

// collectRunErrors waits for the processes' Run to return, and returns what they
// reported. Every Run ends once its process has been stopped, so the wait is
// short; but a Run that does not return must not keep the server from
// returning, and is waited for no longer than wait. It is not left out of the
// result: each process that is still running is reported by its index.
func (s *Server) collectRunErrors(
	running *sync.WaitGroup, errCh chan error, wait time.Duration, finished []atomic.Bool,
) []error {
	done := make(chan struct{})
	go func() {
		running.Wait()
		close(done)
	}()
	var errs []error
	select {
	case <-done:
	case <-time.After(wait):
		for i := range finished {
			if !finished[i].Load() {
				errs = append(errs, fmt.Errorf("process %d: %w", i, ErrProcessStillRunning))
			}
		}
		s.logger.Warn("a process is still running after it was stopped", "waited", wait, "processes", len(errs))
	}

	for {
		select {
		case err := <-errCh:
			s.logger.Error("process error", "error", err)
			errs = append(errs, err)
		default:
			return errs
		}
	}
}

// joinErrors joins the errors of a run: see errjoin.Join.
func joinErrors(errs []error) error { return errjoin.Join(errs...) }
