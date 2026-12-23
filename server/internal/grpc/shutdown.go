package grpc

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/tap"

	"github.com/legrch/netgex/internal/safe"
)

// handshakeBudget is the connection timeout of the server.
func (s *Server) handshakeBudget() time.Duration {
	if s.connectionTimeout > 0 {
		return s.connectionTimeout
	}
	return max(s.closeTimeout, minConnectionTimeout)
}

// Shutdown stops the gRPC server, gracefully for as long as its close timeout
// allows. It deliberately ignores the deadline of the context: what the servers
// stopped before it have spent must not cut calls that are still being served.
//
// The server is created with grpc.WaitForHandlers, so a stop, graceful or
// forced, returns only when every connection is closed and every handler
// goroutine, however late it was dispatched, has returned. Shutdown therefore
// returns nil exactly when the stop has returned. After the drain period it
// forces the stop and waits up to forceStopGrace; a handler that ignores its
// context does not return in that time, and the error says so.
//
// Each stop is begun before it is logged, and what is logged here goes through
// safelog.Call. That narrows what a log handler of the application can hold up, it
// does not make every handler safe: see the contract in the CHANGELOG.
func (s *Server) Shutdown(_ context.Context) error {
	// The address was bound in PreRun. A stop closes the listener of a server
	// that is serving it; one that never began to is closed here, on the way out
	defer s.closeListener()

	// A server whose preparation did not end has nothing to stop
	if s.server == nil {
		safe.Log(func() { s.logger.Info("shutting down gRPC server") })
		return nil
	}

	// Create a channel to signal completion
	stopped := make(chan struct{})

	go func() {
		s.server.GracefulStop()
		close(stopped)
	}()
	// The drain period runs from here, not from the end of a log line
	drain := time.NewTimer(s.closeTimeout)
	defer drain.Stop()
	safe.Log(func() { s.logger.Info("shutting down gRPC server") })

	// Wait for shutdown or timeout
	if completedBefore(stopped, drain.C) {
		safe.Log(func() { s.logger.Info("gRPC server stopped gracefully") })
		return nil
	}

	s.refuse()
	forced := make(chan struct{})
	go func() {
		s.server.Stop()
		close(forced)
	}()
	grace := time.NewTimer(forceStopGrace)
	defer grace.Stop()
	safe.Log(func() { s.logger.Warn("gRPC server shutdown timed out, forcing stop") })

	select {
	case <-forced:
		return nil
	case <-stopped:
		// The graceful stop finished after all, which waits for handlers too
		return nil
	case <-grace.C:
		if isClosed(forced) || isClosed(stopped) {
			return nil // it finished as the time ran out
		}
		safe.Log(func() { s.logger.Error("the gRPC server has not finished stopping, not waiting for it") })
		return fmt.Errorf("%w: stop still in progress after %s; a handler may still be running",
			ErrForcedStopIncomplete, forceStopGrace)
	}
}

// completedBefore waits for done or for timeout, and reports whether done is closed:
// a stop that has completed is not a timeout when both are ready at once, which a
// select alone would pick between at random.
func completedBefore(done <-chan struct{}, timeout <-chan time.Time) bool {
	select {
	case <-done:
		return true
	case <-timeout:
		return isClosed(done)
	}
}

// isClosed reports whether done is closed, without waiting.
func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// closeListener releases the address. Closing it again, once the stop has done
// so, is harmless.
func (s *Server) closeListener() {
	if s.listener != nil {
		_ = s.listener.Close()
	}
}

// refuse makes every later call fail. It is safe to call more than once, from
// any goroutine: closing a closed channel panics, and checking first leaves a
// gap for two callers to pass the check together.
func (s *Server) refuse() {
	s.refuseOnce.Do(func() { close(s.refusing) })
}

func (s *Server) refused() bool {
	select {
	case <-s.refusing:
		return true
	default:
		return false
	}
}

// refuseStart refuses a call before gRPC has looked at its interceptors.
func (s *Server) refuseStart(ctx context.Context, _ *tap.Info) (context.Context, error) {
	if s.refused() {
		return nil, errStopped
	}
	return ctx, nil
}

func (s *Server) refuseUnary(
	ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
) (any, error) {
	if s.refused() {
		return nil, errStopped
	}
	return handler(ctx, req)
}

func (s *Server) refuseStream(
	srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler,
) error {
	if s.refused() {
		return errStopped
	}
	return handler(srv, stream)
}
