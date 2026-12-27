package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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

	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/internal/safe"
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

	if err := checkContracts(srv.GetServiceInfo()); err != nil {
		return err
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

// checkContracts fails, naming the first method, when a service was registered with a
// method that its option netgex.rpc.v1.method keeps off gRPC, as when the generated
// registration of the whole service was used.
func checkContracts(services map[string]grpc.ServiceInfo) error {
	for _, name := range slices.Sorted(maps.Keys(services)) {
		var methods []string // gRPC gives them in no order
		for _, method := range services[name].Methods {
			methods = append(methods, method.Name)
		}
		slices.Sort(methods)
		for _, method := range methods {
			if err := contract.CheckGRPC(name, method); err != nil {
				return fmt.Errorf("netgex/grpc: %w", err)
			}
		}
	}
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

	if err := checkContracts(s.server.GetServiceInfo()); err != nil {
		return err
	}

	// Whoever registered a service on the server after PreRun is counted in as
	// well. The hooks are idempotent.
	if s.onRegistered != nil {
		s.onRegistered(s.server.GetServiceInfo())
	}

	// Start server
	safe.Log(func() { s.logger.Info("starting gRPC server", "address", s.address) })
	s.servingOnce.Do(func() { close(s.serving) })
	if err := s.server.Serve(lis); err != nil {
		return fmt.Errorf("server error: %w", err)
	}

	return nil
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

var errStopped = status.Error(codes.Unavailable, "server is shutting down")
