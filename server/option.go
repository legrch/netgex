package server

import (
	"log/slog"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/service"
)

// Option is a function that configures a Server
type Option func(*Server)

// WithLogger sets the logger for the Server
func WithLogger(logger *slog.Logger) Option {
	return func(s *Server) {
		s.logger = logger
	}
}

// WithConfig sets the configuration for the Server
func WithConfig(config *config.Config) Option {
	return func(s *Server) {
		s.cfg = config
	}
}

// WithServices sets the service implementations
func WithServices(services ...service.Registrar) Option {
	return func(s *Server) {
		s.services = services
	}
}

// WithProcesses adds additional processes to the Server
func WithProcesses(processes ...Process) Option {
	return func(s *Server) {
		s.processes = append(s.processes, processes...)
	}
}

// WithGRPCServerOptions sets additional options for the gRPC server
func WithGRPCServerOptions(options ...grpc.ServerOption) Option {
	return func(s *Server) {
		s.grpcServerOptions = options
	}
}

// WithGRPCUnaryInterceptors sets the unary interceptors for the gRPC server
func WithGRPCUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(s *Server) {
		s.grpcUnaryServerInterceptors = interceptors
	}
}

// WithGRPCStreamInterceptors sets the stream interceptors for the gRPC server
func WithGRPCStreamInterceptors(interceptors ...grpc.StreamServerInterceptor) Option {
	return func(s *Server) {
		s.grpcStreamServerInterceptors = interceptors
	}
}

// WithGatewayMuxOptions sets the ServeMux options for the gateway server
func WithGatewayMuxOptions(options ...runtime.ServeMuxOption) Option {
	return func(s *Server) {
		s.gwServerMuxOptions = options
	}
}

// WithGatewayCORS enables CORS with the specified options for the gateway
func WithGatewayCORS(options cors.Options) Option {
	return func(s *Server) {
		s.gwCORSEnabled = true
		s.gwCORSOptions = options
	}
}

// Configuration shortcuts for common config fields

// WithGRPCAddress sets the gRPC server address
func WithGRPCAddress(address string) Option {
	return func(s *Server) {
		s.cfg.GRPCAddress = address
	}
}

// WithHTTPAddress sets the HTTP server address
func WithHTTPAddress(address string) Option {
	return func(s *Server) {
		s.cfg.HTTPAddress = address
	}
}

// WithMetricsAddress sets the metrics server address
func WithMetricsAddress(address string) Option {
	return func(s *Server) {
		s.cfg.MetricsAddress = address
	}
}

// WithPprofAddress sets the pprof server address
func WithPprofAddress(address string) Option {
	return func(s *Server) {
		s.cfg.PprofAddress = address
	}
}

// WithCloseTimeout sets the timeout for graceful shutdown
func WithCloseTimeout(timeout time.Duration) Option {
	return func(s *Server) {
		s.cfg.CloseTimeout = timeout
	}
}

// WithHTTPTimeouts bounds how long the gateway's HTTP server will spend on one
// request: reading it, writing it, and holding the connection idle afterwards.
//
// It takes all four together on purpose. They are one budget, and the failure
// this exists to prevent came from setting a piece of it and believing the whole
// was covered: a server with only ReadHeaderTimeout set bounds the HEADERS and
// leaves the BODY unbounded, while its comment says it prevents Slowloris. Four
// separate options would make that same half-configuration the easy thing to do.
//
// Zero means unlimited, as it does in net/http. That is the right value for
// write when server-streaming RPCs are served — see config.Config for why the
// default there is 0 and the default for read is not.
func WithHTTPTimeouts(read, readHeader, write, idle time.Duration) Option {
	return func(s *Server) {
		s.cfg.HTTPReadTimeout = read
		s.cfg.HTTPReadHeaderTimeout = readHeader
		s.cfg.HTTPWriteTimeout = write
		s.cfg.HTTPIdleTimeout = idle
	}
}

// WithReflection enables or disables gRPC reflection
func WithReflection(enabled bool) Option {
	return func(s *Server) {
		s.cfg.ReflectionEnabled = enabled
	}
}

// WithHealthCheck enables or disables health checks
func WithHealthCheck(enabled bool) Option {
	return func(s *Server) {
		s.cfg.HealthCheckEnabled = enabled
	}
}

// WithRecovery enables or disables panic recovery for gRPC calls. It is on by
// default and wraps the interceptors and handlers whatever the other options
// install: a panic is logged with its stack, counted in
// netgex_grpc_panics_total and answered with codes.Internal. Alert on that
// counter, because the process no longer restarts on such a bug. Turn it off to
// let a panic end the process.
func WithRecovery(enabled bool) Option {
	return func(s *Server) {
		s.cfg.RecoveryDisabled = !enabled
	}
}

// WithRequestLogging logs one line per gRPC call through the server's logger:
// "rpc" with the method, code and duration, at error level for Internal,
// Unknown, DataLoss and Unavailable. Messages and metadata are never logged.
func WithRequestLogging() Option {
	return func(s *Server) {
		s.cfg.RequestLogging = true
	}
}

// WithHealthServer enables health checks served by the given health service,
// which netgex registers, so the application can set statuses on it. When the
// server starts to stop, netgex calls its Shutdown method: every status turns
// NOT_SERVING and stays so. Use a new one for every Run.
func WithHealthServer(healthServer *health.Server) Option {
	return func(s *Server) {
		s.cfg.HealthCheckEnabled = true
		s.healthServer = healthServer
	}
}

// WithSwaggerDir sets the directory containing swagger files
func WithSwaggerDir(dir string) Option {
	return func(s *Server) {
		s.cfg.SwaggerEnabled = true
		s.cfg.SwaggerDir = dir
	}
}

// WithSwaggerBasePath sets the base path for swagger UI
func WithSwaggerBasePath(path string) Option {
	return func(s *Server) {
		s.cfg.SwaggerEnabled = true
		s.cfg.SwaggerBasePath = path
	}
}

// WithTelemetry enables telemetry for the server with the given configuration
func WithTelemetry() Option {
	return func(s *Server) {
		s.telemetryEnabled = true
	}
}

// WithTracingBackend configures which tracing backend to use
func WithTracingBackend(backend string, endpoint string) Option {
	return func(s *Server) {
		s.telemetryEnabled = true
		s.cfg.Telemetry.Tracing.Enabled = true
		s.cfg.Telemetry.Tracing.Backend = backend
		s.cfg.Telemetry.Tracing.Endpoint = endpoint
	}
}

// WithMetricsBackend configures which metrics backend to use
func WithMetricsBackend(backend string, endpoint string) Option {
	return func(s *Server) {
		s.telemetryEnabled = true
		s.cfg.Telemetry.Metrics.Enabled = true
		s.cfg.Telemetry.Metrics.Backend = backend
		s.cfg.Telemetry.Metrics.Endpoint = endpoint
	}
}

// WithProfilingBackend configures which profiling backend to use
func WithProfilingBackend(backend string, endpoint string) Option {
	return func(s *Server) {
		s.telemetryEnabled = true
		s.cfg.Telemetry.Profiling.Enabled = true
		s.cfg.Telemetry.Profiling.Backend = backend
		s.cfg.Telemetry.Profiling.Endpoint = endpoint
	}
}

// WithOTEL configures OpenTelemetry as a unified provider
func WithOTEL(endpoint string, insecure bool) Option {
	return func(s *Server) {
		s.telemetryEnabled = true
		s.cfg.Telemetry.OTEL.Enabled = true
		s.cfg.Telemetry.OTEL.Endpoint = endpoint
		s.cfg.Telemetry.OTEL.Insecure = insecure
		s.cfg.Telemetry.OTEL.TracesEnabled = true
		s.cfg.Telemetry.OTEL.MetricsEnabled = true
	}
}
