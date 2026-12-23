package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/server/internal/telemetry"
	"github.com/legrch/netgex/service"
	"github.com/legrch/netgex/splash"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/cors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/internal/safe"
	"github.com/legrch/netgex/server/internal/gateway"
	"github.com/legrch/netgex/server/internal/interceptor"
	"github.com/legrch/netgex/server/internal/metrics"
	"github.com/legrch/netgex/server/internal/pprof"

	"github.com/legrch/netgex/server/internal/errjoin"
	"github.com/legrch/netgex/server/internal/errmap"
	grpcserver "github.com/legrch/netgex/server/internal/grpc"
)

// Constants
const (
	// StartupDelay is the time to wait for processes to start before displaying the splash screen
	StartupDelay = 100 * time.Millisecond
)

// parseLogLevel converts a string log level to slog.Level
func parseLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// ErrForcedStopIncomplete is wrapped by the error Run returns when the gRPC
// server could not be stopped by force in the second it waits for that: its
// transports may still be open or a handler may still be running, typically one
// that ignores its context. Test for it with errors.Is.
var ErrForcedStopIncomplete = grpcserver.ErrForcedStopIncomplete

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
	deadlinePolicy               DeadlinePolicy
	gwServerMuxOptions           []runtime.ServeMuxOption
	gwCORSEnabled                bool
	gwCORSOptions                cors.Options
	telemetryEnabled             bool
	healthServer                 *health.Server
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

// gatewayOptions assembles what the gateway server is built with.
//
// It is a method rather than inline code in Run for one reason: Run starts
// listeners, so anything only reachable through Run is only testable by
// starting a server. Cutting the timeout line below broke no test at all until
// this was extracted — the option existed, the config carried it, and nothing
// noticed that it never arrived. An unwired fix and a missing fix look
// identical from the outside.
func (s *Server) gatewayOptions() []gateway.Option {
	opts := []gateway.Option{
		gateway.WithServices(s.services...),
		gateway.WithMuxOptions(s.gwServerMuxOptions...),
	}

	// Only on request: a zero cors.Options does not mean "no CORS", it means
	// every origin is allowed.
	if s.gwCORSEnabled {
		opts = append(opts, gateway.WithCORS(&s.gwCORSOptions))
	}

	if s.cfg.SwaggerEnabled {
		opts = append(opts, gateway.WithSwagger(s.cfg.SwaggerDir, s.cfg.SwaggerBasePath))
	}

	// Applied LAST so a later option cannot quietly drop it.
	opts = append(opts, gateway.WithTimeouts(
		s.cfg.HTTPReadTimeout,
		s.cfg.HTTPReadHeaderTimeout,
		s.cfg.HTTPWriteTimeout,
		s.cfg.HTTPIdleTimeout,
	))
	return opts
}

// stopUnstarted stops processes that were prepared and never ran, then says so:
// released first, logged after, as the log handler is code of the application.
func (s *Server) stopUnstarted(ctx context.Context, processes []Process, msg string) error {
	errs := s.shutdown(ctx, processes)
	s.logSafely(func() { s.logger.Info(msg) })
	return joinErrors(errs)
}

// Run starts the Server and all its processes
func (s *Server) Run(ctx context.Context) error {
	if err := s.deadlinePolicy.validate(); err != nil {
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
	processes, healthServer := built.processes, built.health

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
	if healthServer != nil {
		healthServer.Shutdown()
	}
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

// ErrShutdownTimeout is wrapped by the error Run returns for a process whose
// Shutdown did not return within its budget, which is CLOSE_TIMEOUT plus a short
// allowance, however it treated the context it was given. The server stops waiting
// for it and goes on to the next process. Test for it with errors.Is.
var ErrShutdownTimeout = errors.New("shutdown did not return in time")

// endedByStop reports whether a Run that returned err did so because the server
// stopped it, which is so once the server has begun to stop, whether its caller
// asked for that or a process failed: stopping says so, and is set before the
// processes are told to stop. A worker that returns ctx.Err() when its context ends,
// an HTTP server that returns http.ErrServerClosed once it is shut down, and a
// gRPC server whose Serve began after its Stop (grpc.ErrServerStopped) have done
// what they were asked to, and 1.2.0 did not count that as a failure. Any other
// error after the stop, net.ErrClosed included, is one, and so is a joined error:
// it carries more than the stop, and the rest must not be dropped with it. The
// same errors before the stop are failures.
func endedByStop(stopping bool, err error) bool {
	return stopping && onlyAStop(err)
}

// endedWithContext reports whether a Run that returned err did so with the error of
// the caller's context, once that context has ended: a worker that holds it and returns
// its Err() has been stopped by it, whether that is context.Canceled or
// context.DeadlineExceeded, which is not a stop on any other occasion. The error may be
// wrapped as for any stop. The error of a context that has not ended is a failure,
// and so is a deadline of the worker's own while that context has not ended. Once the
// context given to Run has ended by its deadline, any bare or singly wrapped
// context.DeadlineExceeded that a worker returns is taken for that stop: the two
// cannot be told apart by the error.
func endedWithContext(ctx context.Context, err error) bool {
	ctxErr := ctx.Err()
	return ctxErr != nil && stopChain(err, ctxErr)
}

// maxStopChain bounds the walk of onlyAStop: a chain of wrappers that long, or
// one that leads back to itself, is not a stop.
const maxStopChain = 64

// onlyAStop reports whether err is one of the errors of a stop, possibly wrapped
// by single-error wrapping (fmt.Errorf with one %w). The whole chain is walked
// by hand, and it is a stop only when the walk comes to its end without finding
// anything else: errors.Is would also look inside a joined error, and a failure
// joined to a stop would count as the stop.
//
// A chain is a stop when every node is either a wrapper of one error or one of
// the errors of a stop, and the last node is one of those. A joined error, that is
// a node with Unwrap() []error, a leaf that is none of them, a chain that ends in
// an error of its own, a node that carries a gRPC status other than Canceled,
// wherever it stands (a DataLoss wrapper of a cancellation is a failure), and a
// chain that is too long or leads back to itself are not. Unwrap and GRPCStatus
// are code of the application, and they run under one recover: a panic in any of
// them makes the answer false, wherever in the chain it is, and whatever the nodes
// before it said.
func onlyAStop(err error) bool { return stopChain(err, nil) }

// stopChain is onlyAStop, where the error of a context that has ended, also, counts
// as an error of a stop too.
func stopChain(err, also error) (stop bool) {
	defer func() {
		if recover() != nil {
			stop = false
		}
	}()
	last := false // the last node seen is an error of a stop
	for range maxStopChain {
		if err == nil {
			return last
		}
		if _, joined := err.(interface{ Unwrap() []error }); joined {
			return false // it carries more than a stop
		}
		var explicit bool
		last, explicit = isStop(err, also)
		if explicit && !last {
			return false // it says it is something other than a cancellation
		}
		wrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return last // a leaf
		}
		err = wrapper.Unwrap()
	}
	return false
}

// isStop reports whether err itself, not what it wraps, is an error of a stop:
// context.Canceled, http.ErrServerClosed and grpc.ErrServerStopped, or a status
// error with codes.Canceled, which is what a gRPC client call, or a handler that
// passes on the error of one, returns when its context ends. It also reports
// whether err carries a status of its own, whatever its code. also is the error of a
// context that has ended, if there is one, and is one of a stop as well. GRPCStatus is code
// of the application, and its panic is that of the caller to recover.
func isStop(err, also error) (stop, explicit bool) {
	switch err { //nolint:errorlint // the sentinels are compared by identity on purpose
	case context.Canceled, http.ErrServerClosed, grpc.ErrServerStopped:
		return true, false
	}
	if also != nil && same(err, also) {
		return true, false
	}
	withStatus, ok := err.(interface{ GRPCStatus() *status.Status })
	if !ok {
		return false, false
	}
	st := withStatus.GRPCStatus()
	return st != nil && st.Code() == codes.Canceled, true
}

// maxChainNodes bounds what chainHas looks at.
const maxChainNodes = 256

// chainHas reports whether target is err or anything err wraps, joined errors
// included, as errors.Is does, but on the terms of the server: the walk looks at
// no more than maxChainNodes errors, so a chain that wraps itself ends, and it
// runs under a recover, so an Unwrap that panics ends it as well, with the answer
// false. The errors of a process, those it returns from Run and from Shutdown, are
// code of the application, and errors.Is would loop on the first and panic on the
// second. The Is and As methods of the application's errors are not asked.
func chainHas(err, target error) (found bool) {
	defer func() {
		if recover() != nil {
			found = false
		}
	}()
	budget := maxChainNodes
	var walk func(error) bool
	walk = func(e error) bool {
		if e == nil || budget == 0 {
			return false
		}
		budget--
		if same(e, target) {
			return true
		}
		switch wrapper := e.(type) {
		case interface{ Unwrap() error }:
			return walk(wrapper.Unwrap())
		case interface{ Unwrap() []error }:
			for _, inner := range wrapper.Unwrap() {
				if budget == 0 {
					break // the siblings that are left are not looked at
				}
				if walk(inner) {
					return true
				}
			}
		}
		return false
	}
	return walk(err)
}

// same reports whether two errors are the same one; errors of a type that cannot
// be compared are never the same.
func same(a, b error) (equal bool) {
	defer func() {
		if recover() != nil {
			equal = false
		}
	}()
	return a == b //nolint:errorlint // identity is what is asked
}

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

// appendMapperAndDeadlines adds the optional error mapper and, inside it, the
// optional deadline policy, so the mapper sees the caller's own context.
func (s *Server) appendMapperAndDeadlines(
	unary []grpc.UnaryServerInterceptor, stream []grpc.StreamServerInterceptor,
) ([]grpc.UnaryServerInterceptor, []grpc.StreamServerInterceptor) {
	if s.errorMapper != nil {
		unary = append(unary, s.errorMapper.Unary)
		stream = append(stream, s.errorMapper.Stream)
	}
	if len(s.deadlinePolicy.Methods) > 0 || s.deadlinePolicy.Unary > 0 {
		unary = append(unary, s.deadlinePolicy.unary)
	}
	return unary, stream
}

// buildProcesses assembles the processes of one run. Everything it creates,
// including the Prometheus registry, belongs to that run only, so one program
// can run more than one server. The health service is nil when health checks
// are disabled. publish, never nil, makes the telemetry providers the
// process-wide ones, and is to be called once every process has been prepared.
func (s *Server) buildProcesses() *assembly {
	processes := slices.Clone(s.processes)
	publish := func(context.Context) {}
	// The chain, outermost first: the outer recovery, request logging, the
	// optional error mapper, the deadline policy, chained gRPC server options,
	// telemetry, a middle recovery, the application's netgex interceptors, the
	// inner recovery, and the handler.
	// Telemetry is ahead of the application's interceptors so that a call one of
	// them rejects, an authentication interceptor's Unauthenticated, still gets
	// its span and its metric. The middle recovery is there for the same reason
	// when one of them panics: the call becomes an Internal error below telemetry
	// and logging, which record it like any other. A panic is counted and logged
	// where it is first recovered, and the recoveries around that point see a call
	// that returned. The recoveries inside only recover panics, and do not read the
	// error. The outer one, the last before gRPC, reads the final error of the
	// call once, tells request logging and telemetry what it made of it, and answers
	// with the status error gRPC would have made of it, so that gRPC meets no method
	// of the application's. An interceptor passed as the single grpc.UnaryInterceptor
	// or grpc.StreamInterceptor option stands outside all of this.
	var unary []grpc.UnaryServerInterceptor
	var stream []grpc.StreamServerInterceptor
	registry := prometheus.NewRegistry()
	// Interceptors in outerUnary and outerStream run before any the caller
	// passed as a server option
	var outerUnary []grpc.UnaryServerInterceptor
	var outerStream []grpc.StreamServerInterceptor

	// registered hooks learn which methods the gRPC server serves
	var registered []func(map[string]grpc.ServiceInfo)

	// Initialize telemetry if enabled
	if s.telemetryEnabled {
		telemetryService := telemetry.NewService(s.logger, s.cfg, registry)
		registered = append(registered, telemetryService.Expect)
		publish = telemetryService.Publish
		processes = append(processes, telemetryService)
		unary = append(unary, telemetryService.GetUnaryInterceptors()...)
		stream = append(stream, telemetryService.GetStreamInterceptors()...)
	}

	var recovery *interceptor.Recovery
	if !s.cfg.RecoveryDisabled {
		recovery = interceptor.NewRecovery(s.logger, registry, s.panicHandler)
		registered = append(registered, recovery.Expect)
		unary = append(unary, recovery.Unary())
		stream = append(stream, recovery.Stream())
	}
	unary = append(unary, s.grpcUnaryServerInterceptors...)
	stream = append(stream, s.grpcStreamServerInterceptors...)

	// Recovery goes in three places: next to the handler, so that everything
	// around it sees an ordinary Internal error, below telemetry (above), for a
	// panic in an interceptor of the application, and outermost, around the
	// logging too, for a panic in the logging, in the telemetry or in an
	// interceptor passed as a server option
	if recovery != nil {
		unary = append(unary, recovery.Unary())
		stream = append(stream, recovery.Stream())
		outerUnary = append(outerUnary, recovery.OutermostUnary())
		outerStream = append(outerStream, recovery.OutermostStream())
	}

	// Request logging comes right after the outer recovery, so it records the code
	// the caller receives
	if s.cfg.RequestLogging {
		outerUnary = append(outerUnary, interceptor.UnaryLogging(s.logger, s.requestLogErrors))
		outerStream = append(outerStream, interceptor.StreamLogging(s.logger, s.requestLogErrors))
	}
	outerUnary, outerStream = s.appendMapperAndDeadlines(outerUnary, outerStream)

	serverOptions := append([]grpc.ServerOption{
		grpc.ChainUnaryInterceptor(outerUnary...),
		grpc.ChainStreamInterceptor(outerStream...),
	}, s.grpcServerOptions...)

	var healthServer *health.Server
	if s.cfg.HealthCheckEnabled {
		if healthServer = s.healthServer; healthServer == nil {
			healthServer = health.NewServer()
		}
	}

	// Create gRPC server
	grpcServer := grpcserver.NewServer(
		s.logger,
		s.cfg.CloseTimeout,
		s.cfg.GRPCAddress,
		grpcserver.WithServices(s.services...),
		grpcserver.WithUnaryInterceptors(unary...),
		grpcserver.WithStreamInterceptors(stream...),
		grpcserver.WithReflection(s.cfg.ReflectionEnabled),
		grpcserver.WithHealthCheck(s.cfg.HealthCheckEnabled),
		grpcserver.WithHealthServer(healthServer),
		grpcserver.WithRegisteredHook(func(services map[string]grpc.ServiceInfo) {
			for _, hook := range registered {
				hook(services)
			}
		}),
		grpcserver.WithOptions(serverOptions...),
	)

	gatewayServer := gateway.NewServer(
		s.logger,
		s.cfg.CloseTimeout,
		s.cfg.GRPCAddress,
		s.cfg.HTTPAddress,
		append(s.gatewayOptions(), gateway.WithServing(grpcServer.Serving()))...,
	)

	// Initialize metrics server
	metricsServer := metrics.NewServer(s.logger, s.cfg.MetricsAddress, s.cfg.CloseTimeout, registry)
	if tm := s.cfg.Telemetry.Metrics; s.telemetryEnabled && tm.Enabled && tm.Backend == "prometheus" {
		metricsServer.Mount(tm.Path)
	}

	processes = append(processes, grpcServer, gatewayServer)

	// Processes stop in reverse order, so the diagnostic servers, which are first
	// here, stop last: a scrape or a profile of a server that is draining is
	// when it is most wanted. Telemetry stops before them, and has its last
	// metrics exposed until then
	diagnostics := []Process{metricsServer}
	if s.cfg.PprofEnabled {
		diagnostics = append(diagnostics, pprof.NewServer(s.logger, s.cfg.PprofAddress))
	}

	return &assembly{
		processes: append(diagnostics, processes...),
		health:    healthServer,
		publish:   publish,
	}
}

// assembly is what buildProcesses creates for one run.
type assembly struct {
	processes []Process
	// health is nil when health checks are disabled
	health *health.Server
	// publish, never nil, makes the telemetry providers the process-wide ones. It
	// is to be called once the start has succeeded
	publish func(context.Context)
}

// shutdown stops the processes in reverse order and returns every error they
// return, so that a later failure does not hide an earlier one.
//
// Every process gets a context of its own, with a fresh CloseTimeout and the
// values of ctx. The servers that drain first spend a good part of a shared
// budget, and the gRPC server keeps a drain period of its own besides: whatever
// stopped last, such as the telemetry service that has to flush its spans and
// metrics, would receive a context that had already expired.
func (s *Server) shutdown(ctx context.Context, processes []Process) []error {
	var errs []error

	// Shutdown all processes in reverse order, and log what failed once every one
	// has been stopped: a log handler of the application is not a reason to leave
	// a listener bound
	for i := len(processes) - 1; i >= 0; i-- {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.CloseTimeout)
		err := s.shutdownWithin(shutdownCtx, i, processes[i])
		cancel()
		if err != nil {
			errs = append(errs, err)
		}
	}
	for _, err := range errs {
		s.logSafely(func() { s.logger.Error("shutdown error", "error", err) })
	}

	return errs
}

// shutdownSlack is what a process gets beyond the CLOSE_TIMEOUT of its context
// before Run stops waiting for its Shutdown: the gRPC server, for one, drains for
// the whole of CLOSE_TIMEOUT and then needs a second to force its stop.
var shutdownSlack = 2 * time.Second

// shutdownWithin runs the Shutdown of a process and holds it to its budget. A
// Shutdown that ignores its context would otherwise keep Run, and every process
// after it, from stopping. It is left running, and Run reports it.
func (s *Server) shutdownWithin(ctx context.Context, index int, process Process) error {
	result := make(chan error, 1)
	go func() {
		// A Shutdown that ends its goroutine, with runtime.Goexit, has not returned
		err := fmt.Errorf("process %d: shutdown did not return", index)
		defer func() { result <- err }()
		err = process.Shutdown(ctx)
	}()

	budget := s.cfg.CloseTimeout + shutdownSlack
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case err := <-result:
		return err
	case <-timer.C:
		return fmt.Errorf("process %d: %w within %s", index, ErrShutdownTimeout, budget)
	}
}

// displaySplash prints the splash screen, unless it is disabled
func (s *Server) displaySplash() {
	if !s.cfg.SplashDisabled {
		s.splashScreen().Display()
	}
}

// splashScreen describes the server as configured
func (s *Server) splashScreen() *splash.Splash {
	splashOpts := []splash.SplashOption{
		splash.WithGRPCAddress(s.cfg.GRPCAddress),
		splash.WithHTTPAddress(s.cfg.HTTPAddress),
		splash.WithMetricsAddress(s.cfg.MetricsAddress),
	}
	if s.cfg.PprofEnabled {
		splashOpts = append(splashOpts, splash.WithPprofAddress(s.cfg.PprofAddress))
	}

	// Add features
	if s.cfg.ReflectionEnabled {
		splashOpts = append(splashOpts, splash.WithFeature("gRPC Reflection"))
	}
	if s.cfg.HealthCheckEnabled {
		splashOpts = append(splashOpts, splash.WithFeature("Health Checks"))
	}
	if s.gwCORSEnabled {
		splashOpts = append(splashOpts, splash.WithFeature("CORS"))
	}

	// Add swagger if enabled
	if s.cfg.SwaggerEnabled {
		splashOpts = append(splashOpts, splash.WithSwaggerBasePath(s.cfg.SwaggerBasePath))
	}

	// Add telemetry features if enabled
	if s.telemetryEnabled {
		if s.cfg.Telemetry.OTEL.Enabled {
			splashOpts = append(splashOpts, splash.WithFeature(
				"OpenTelemetry",
			))
			if s.cfg.Telemetry.OTEL.TracesEnabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					"  ↳ Traces",
				))
			}
			if s.cfg.Telemetry.OTEL.MetricsEnabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					"  ↳ Metrics",
				))
			}
			if s.cfg.Telemetry.OTEL.LogsEnabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					"  ↳ Logs",
				))
			}
		} else {
			// Only show individual backend information if OTEL is not enabled
			if s.cfg.Telemetry.Tracing.Enabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					fmt.Sprintf("Tracing (%s)", s.cfg.Telemetry.Tracing.Backend),
				))
			}

			if s.cfg.Telemetry.Metrics.Enabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					fmt.Sprintf("Metrics (%s)", s.cfg.Telemetry.Metrics.Backend),
				))
			}
		}

		if s.cfg.Telemetry.Profiling.Enabled {
			splashOpts = append(splashOpts, splash.WithFeature(
				fmt.Sprintf("Profiling (%s)", s.cfg.Telemetry.Profiling.Backend),
			))
		}
	}

	return splash.NewSplash(splashOpts...)
}
