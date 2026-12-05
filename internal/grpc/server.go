package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthGrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"

	"github.com/legrch/netgex/internal/safelog"
	"github.com/legrch/netgex/service"
)

// Option is a function that configures a Server
type Option func(*Server)

// Server represents a gRPC server
type Server struct {
	logger             *slog.Logger
	server             *grpc.Server
	closeTimeout       time.Duration
	address            string
	registrars         []service.Registrar
	unaryInterceptors  []grpc.UnaryServerInterceptor
	streamInterceptors []grpc.StreamServerInterceptor
	serverOptions      []grpc.ServerOption
	reflectionEnabled  bool
	healthCheckEnabled bool
	healthServer       *health.Server
	onRegistered       func(map[string]grpc.ServiceInfo)
	// connectionTimeout bounds how long a new connection may take to finish its
	// handshake; zero means the default, see PreRun
	connectionTimeout time.Duration
	// serving is closed immediately before the server starts to serve
	serving     chan struct{}
	servingOnce sync.Once
	// refusing is closed once the drain period is over: a forced stop may not
	// finish at once, and no call may start in the meantime
	refusing   chan struct{}
	refuseOnce sync.Once
	// listener is bound in PreRun, so that an address that is taken fails the
	// start before anything is published or started; Run serves it
	listener net.Listener
}

// NewServer creates a new gRPC server
func NewServer(
	logger *slog.Logger,
	closeTimeout time.Duration,
	address string,
	opts ...Option,
) *Server {
	s := &Server{
		logger:             logger,
		closeTimeout:       closeTimeout,
		address:            address,
		reflectionEnabled:  false,
		healthCheckEnabled: true, // Enable health checks by default
		refusing:           make(chan struct{}),
		serving:            make(chan struct{}),
	}

	// Apply options
	for _, opt := range opts {
		opt(s)
	}

	return s
}

// WithServices sets the service registrars for the gRPC server
func WithServices(registrars ...service.Registrar) Option {
	return func(s *Server) {
		s.registrars = append(s.registrars, registrars...)
	}
}

// WithUnaryInterceptors sets the unary interceptors for the gRPC server
func WithUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(s *Server) {
		s.unaryInterceptors = append(s.unaryInterceptors, interceptors...)
	}
}

// WithStreamInterceptors sets the stream interceptors for the gRPC server
func WithStreamInterceptors(interceptors ...grpc.StreamServerInterceptor) Option {
	return func(s *Server) {
		s.streamInterceptors = append(s.streamInterceptors, interceptors...)
	}
}

// WithOptions sets additional gRPC server options
func WithOptions(options ...grpc.ServerOption) Option {
	return func(s *Server) {
		s.serverOptions = append(s.serverOptions, options...)
	}
}

// WithReflection enables or disables gRPC reflection
func WithReflection(enabled bool) Option {
	return func(s *Server) {
		s.reflectionEnabled = enabled
	}
}

// WithHealthCheck enables or disables gRPC health checks
func WithHealthCheck(enabled bool) Option {
	return func(s *Server) {
		s.healthCheckEnabled = enabled
	}
}

// WithHealthServer sets the health service to register when health checks are
// enabled, in place of one the server would create
func WithHealthServer(healthServer *health.Server) Option {
	return func(s *Server) {
		s.healthServer = healthServer
	}
}

// minConnectionTimeout is the shortest handshake budget a server gets by
// default, however short its close timeout is.
const minConnectionTimeout = 5 * time.Second

// WithConnectionTimeout sets how long a new connection may take to finish its
// handshake. By default it is the close timeout, but not less than five seconds.
//
// The bound matters for shutdown: gRPC waits for pending handshakes before it
// closes anything, even when it is told to stop at once, and its own default
// for that wait is 120 seconds. A grpc.ConnectionTimeout passed among the
// gRPC server options takes precedence.
func WithConnectionTimeout(timeout time.Duration) Option {
	return func(s *Server) {
		s.connectionTimeout = timeout
	}
}

// WithRegisteredHook sets a function PreRun calls with every service it has
// registered
func WithRegisteredHook(hook func(map[string]grpc.ServiceInfo)) Option {
	return func(s *Server) {
		s.onRegistered = hook
	}
}

// ErrRunBeforePreRun is returned by Run on a server that was not prepared.
var ErrRunBeforePreRun = errors.New("netgex/grpc: Run before PreRun")

// PreRun prepares the gRPC server and binds its address
func (s *Server) PreRun(_ context.Context) error {
	lis, err := net.Listen("tcp", s.address)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	s.listener = lis

	// The address is released unless the preparation ends: the services are
	// registered by code of the application, which may panic, and nothing would
	// stop a server that is not there yet
	prepared := false
	var srv *grpc.Server
	defer func() {
		if prepared {
			return
		}
		s.closeListener()
		// A server that was made and not stored yet has started its stream workers
		// (grpc.NumStreamWorkers): nothing else would stop them
		if srv != nil {
			srv.Stop()
		}
	}()

	// Prepare server options

	opts := slices.Concat(
		// The refusal goes first, ahead of every chained interceptor, and the
		// connection timeout before the caller's options, which may replace it
		[]grpc.ServerOption{
			grpc.ChainUnaryInterceptor(s.refuseUnary),
			grpc.ChainStreamInterceptor(s.refuseStream),
			grpc.ConnectionTimeout(s.handshakeBudget()),
		},
		s.serverOptions,
		[]grpc.ServerOption{
			// After the caller's options, which may not undo it: a stop then
			// waits for every handler goroutine, which is how Shutdown knows
			// that nothing is running any more. grpc documents this option as
			// experimental, so that guarantee rests on a gRPC API that may
			// change; the tests of Shutdown fail if it stops holding.
			grpc.WaitForHandlers(true),
			grpc.ChainUnaryInterceptor(s.unaryInterceptors...),
			grpc.ChainStreamInterceptor(s.streamInterceptors...),
		},
	)

	// A grpc.UnaryInterceptor or grpc.StreamInterceptor among the caller's
	// options runs ahead of the chain above, so the refusal there can be walked
	// around. The tap handler runs before any interceptor, but gRPC accepts only
	// one, and the caller's wins.
	srv, tapped := newServer(append(slices.Clone(opts), grpc.InTapHandle(s.refuseStart)))
	if !tapped {
		s.logger.Warn("the gRPC server options set a tap handler: calls that start after the drain period " +
			"are refused by interceptors, which an interceptor passed as a single server option bypasses")
		srv, _ = newServer(opts)
	}

	// Register health check service if enabled
	if s.healthCheckEnabled {
		healthServer := s.healthServer
		if healthServer == nil {
			healthServer = health.NewServer()
		}
		healthGrpc.RegisterHealthServer(srv, healthServer)
	}

	// Register all service implementations
	for _, registrar := range s.registrars {
		registrar.RegisterGRPC(srv)
	}

	// Enable reflection if requested
	if s.reflectionEnabled {
		reflection.Register(srv)
	}

	if s.onRegistered != nil {
		s.onRegistered(srv.GetServiceInfo())
	}

	// Store the server
	s.server = srv
	prepared = true

	return nil
}

// newServer creates the gRPC server. It reports false, and creates nothing,
// when the options set a tap handler twice, which gRPC treats as a panic.
func newServer(opts []grpc.ServerOption) (srv *grpc.Server, ok bool) {
	defer func() {
		if p := recover(); p != nil {
			if text, isText := p.(string); isText && strings.Contains(text, "tap handle") {
				srv, ok = nil, false
				return
			}
			panic(p)
		}
	}()
	return grpc.NewServer(opts...), true
}

// Serving returns a channel that is closed immediately before the server starts
// to serve the listener it has bound. A call to the server made before that
// would wait for a handshake that does not begin until then; whoever needs to
// call the server waits for this first. It is never closed when Run fails before
// it gets there.
func (s *Server) Serving() <-chan struct{} { return s.serving }

// Run starts the gRPC server
func (s *Server) Run(_ context.Context) error {
	// The address is bound, and the server built, in PreRun
	lis := s.listener
	if lis == nil || s.server == nil {
		return ErrRunBeforePreRun
	}

	// Whoever registered a service on the server after PreRun is counted in as
	// well. The hooks are idempotent.
	if s.onRegistered != nil {
		s.onRegistered(s.server.GetServiceInfo())
	}

	// Start server
	safelog.Call(func() { s.logger.Info("starting gRPC server", "address", s.address) })
	s.servingOnce.Do(func() { close(s.serving) })
	if err := s.server.Serve(lis); err != nil {
		return fmt.Errorf("server error: %w", err)
	}

	return nil
}

// handshakeBudget is the connection timeout of the server.
func (s *Server) handshakeBudget() time.Duration {
	if s.connectionTimeout > 0 {
		return s.connectionTimeout
	}
	return max(s.closeTimeout, minConnectionTimeout)
}

// forceStopGrace is how long Shutdown waits, after the drain period, for a
// forced stop to complete. It is fixed. A stop that has not completed by then is
// reported as an error rather than waited for: with WaitForHandlers it waits for
// every handler, and a handler that ignores its context never returns.
const forceStopGrace = time.Second

// ErrForcedStopIncomplete is wrapped by the error Shutdown returns when the
// server could not be stopped by force within forceStopGrace: transports may
// still be open or handlers still running.
var ErrForcedStopIncomplete = errors.New("grpc: forced stop did not complete")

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
		safelog.Call(func() { s.logger.Info("shutting down gRPC server") })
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
	safelog.Call(func() { s.logger.Info("shutting down gRPC server") })

	// Wait for shutdown or timeout
	if completedBefore(stopped, drain.C) {
		safelog.Call(func() { s.logger.Info("gRPC server stopped gracefully") })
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
	safelog.Call(func() { s.logger.Warn("gRPC server shutdown timed out, forcing stop") })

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
		safelog.Call(func() { s.logger.Error("the gRPC server has not finished stopping, not waiting for it") })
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

var errStopped = status.Error(codes.Unavailable, "server is shutting down")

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
