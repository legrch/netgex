package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	grpcserver "github.com/legrch/netgex/server/internal/grpc"
)

// ErrForcedStopIncomplete is wrapped by the error Run returns when the gRPC
// server could not be stopped by force in the second it waits for that: its
// transports may still be open or a handler may still be running, typically one
// that ignores its context. Test for it with errors.Is.
var ErrForcedStopIncomplete = grpcserver.ErrForcedStopIncomplete

// ErrShutdownTimeout is wrapped by the error Run returns for a process whose
// Shutdown did not return within its budget, which is CLOSE_TIMEOUT plus a short
// allowance, however it treated the context it was given. The server stops waiting
// for it and goes on to the next process. Test for it with errors.Is.
var ErrShutdownTimeout = errors.New("shutdown did not return in time")

// shutdownSlack is what a process gets beyond the CLOSE_TIMEOUT of its context
// before Run stops waiting for its Shutdown: the gRPC server, for one, drains for
// the whole of CLOSE_TIMEOUT and then needs a second to force its stop.
var shutdownSlack = 2 * time.Second

// stopUnstarted stops processes that were prepared and never ran, then says so:
// released first, logged after, as the log handler is code of the application.
func (s *Server) stopUnstarted(ctx context.Context, processes []Process, msg string) error {
	errs := s.shutdown(ctx, processes)
	s.logSafely(func() { s.logger.Info(msg) })
	return joinErrors(errs)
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
