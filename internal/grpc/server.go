package grpc

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthGrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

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

// WithRegisteredHook sets a function PreRun calls with every service it has
// registered
func WithRegisteredHook(hook func(map[string]grpc.ServiceInfo)) Option {
	return func(s *Server) {
		s.onRegistered = hook
	}
}

// PreRun prepares the gRPC server
func (s *Server) PreRun(_ context.Context) error {
	// Prepare server options

	opts := make([]grpc.ServerOption, 0, len(s.serverOptions)+len(s.unaryInterceptors)+len(s.streamInterceptors))
	opts = append(opts, s.serverOptions...)
	opts = append(opts, grpc.ChainUnaryInterceptor(s.unaryInterceptors...), grpc.ChainStreamInterceptor(s.streamInterceptors...))

	// Create gRPC server
	srv := grpc.NewServer(opts...)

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

	return nil
}

// Run starts the gRPC server
func (s *Server) Run(_ context.Context) error {
	// Create listener
	lis, err := net.Listen("tcp", s.address)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}

	// Start server
	s.logger.Info("starting gRPC server", "address", s.address)
	if err := s.server.Serve(lis); err != nil {
		return fmt.Errorf("server error: %w", err)
	}

	return nil
}

// forceStopGrace bounds the wait for a forced stop, which cannot finish while
// GracefulStop is waiting for a handler that ignores its context.
const forceStopGrace = time.Second

// Shutdown stops the gRPC server, gracefully for as long as its close timeout
// allows. It deliberately ignores the deadline of the context: what the servers
// stopped before it have spent must not cut calls that are still being served.
func (s *Server) Shutdown(_ context.Context) error {
	s.logger.Info("shutting down gRPC server")

	// Create a channel to signal completion
	stopped := make(chan struct{})

	go func() {
		s.server.GracefulStop()
		close(stopped)
	}()

	// Wait for shutdown or timeout
	select {
	case <-stopped:
		s.logger.Info("gRPC server stopped gracefully")
		return nil
	case <-time.After(s.closeTimeout):
	}

	s.logger.Warn("gRPC server shutdown timed out, forcing stop")
	forced := make(chan struct{})
	go func() {
		s.server.Stop()
		close(forced)
	}()

	select {
	case <-forced:
	case <-time.After(forceStopGrace):
		s.logger.Warn("a gRPC handler is still running, not waiting for it")
	}

	return nil
}
