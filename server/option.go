package server

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"

	"github.com/legrch/netgex/clientaddr"
	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/server/internal/errmap"
	"github.com/legrch/netgex/server/internal/interceptor"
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

// WithConfig sets the configuration for the Server. It replaces the whole
// configuration, including everything an option such as WithGRPCAddress or
// WithRecovery has set before it, so pass it first, ahead of the switches. The server
// works on a copy: other options do not change config, and servers can share one.
func WithConfig(config *config.Config) Option {
	return func(s *Server) {
		own := *config
		s.cfg = &own
	}
}

// WithServices sets the service implementations.
// It replaces anything set by an earlier call; see WithAdditionalServices.
func WithServices(services ...service.Registrar) Option {
	return func(s *Server) {
		s.services = services
	}
}

// WithAdditionalServices adds service implementations to those already set,
// in call order. A later WithServices discards them.
func WithAdditionalServices(services ...service.Registrar) Option {
	return func(s *Server) {
		// Clip, so that appending never writes into a slice the caller owns
		s.services = append(slices.Clip(s.services), services...)
	}
}

// WithProcesses adds additional processes to the Server
func WithProcesses(processes ...Process) Option {
	return func(s *Server) {
		s.processes = append(s.processes, processes...)
	}
}

// WithDeadlines sets the server's gRPC deadline policy, replacing any earlier policy.
// It copies the method overrides when the option is created. Run rejects negative durations.
//
// The policy runs for unary calls inside outer recovery and request logging, and
// before application interceptors, including grpc.ChainUnaryInterceptor passed
// through WithGRPCServerOptions. Streaming calls get no server deadline from this
// policy; applying a budget to the transport context through a tap handler is
// planned separately. grpc-go runs the single grpc.UnaryInterceptor server option
// outside the chain.
func WithDeadlines(p DeadlinePolicy) Option {
	p.Methods = maps.Clone(p.Methods)
	return func(s *Server) {
		s.deadlinePolicy = p
	}
}

// WithGRPCServerOptions sets additional options for the gRPC server.
// It replaces anything set by an earlier call; see WithAdditionalGRPCServerOptions.
//
// A grpc.ChainUnaryInterceptor or grpc.ChainStreamInterceptor passed here runs
// inside request logging, outer recovery and the optional error mapper, and
// before telemetry. A single grpc.UnaryInterceptor or grpc.StreamInterceptor stands
// outside all of it: it sees the final status, and an error it changes afterwards
// reaches the caller but not the log or the metrics. Remap errors in
// WithGRPCUnaryInterceptors or in a chained interceptor.
func WithGRPCServerOptions(options ...grpc.ServerOption) Option {
	return func(s *Server) {
		s.grpcServerOptions = options
	}
}

// WithAdditionalGRPCServerOptions adds gRPC server options to those already set,
// in call order. A later WithGRPCServerOptions discards them.
func WithAdditionalGRPCServerOptions(options ...grpc.ServerOption) Option {
	return func(s *Server) {
		// Clip, so that appending never writes into a slice the caller owns
		s.grpcServerOptions = append(slices.Clip(s.grpcServerOptions), options...)
	}
}

// WithGRPCUnaryInterceptors sets the unary interceptors for the gRPC server.
// It replaces anything set by an earlier call; see WithAdditionalGRPCUnaryInterceptors.
func WithGRPCUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(s *Server) {
		s.grpcUnaryServerInterceptors = interceptors
	}
}

// WithAdditionalGRPCUnaryInterceptors adds unary interceptors after those
// already set,
// in call order. A later WithGRPCUnaryInterceptors discards them.
func WithAdditionalGRPCUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor) Option {
	return func(s *Server) {
		// Clip, so that appending never writes into a slice the caller owns
		s.grpcUnaryServerInterceptors = append(slices.Clip(s.grpcUnaryServerInterceptors), interceptors...)
	}
}

// WithGRPCStreamInterceptors sets the stream interceptors for the gRPC server.
// It replaces anything set by an earlier call; see WithAdditionalGRPCStreamInterceptors.
func WithGRPCStreamInterceptors(interceptors ...grpc.StreamServerInterceptor) Option {
	return func(s *Server) {
		s.grpcStreamServerInterceptors = interceptors
	}
}

// WithAdditionalGRPCStreamInterceptors adds stream interceptors after those
// already set,
// in call order. A later WithGRPCStreamInterceptors discards them.
func WithAdditionalGRPCStreamInterceptors(interceptors ...grpc.StreamServerInterceptor) Option {
	return func(s *Server) {
		// Clip, so that appending never writes into a slice the caller owns
		s.grpcStreamServerInterceptors = append(slices.Clip(s.grpcStreamServerInterceptors), interceptors...)
	}
}

// ErrorMapperConfig configures the opt-in gRPC error mapper.
type ErrorMapperConfig struct {
	// Log receives the original error for errors that are mapped, and any
	// discarded metadata keys from a classified occurrence. It runs on the call's
	// goroutine and may be called concurrently. The original error may contain
	// private information. A panic is caught and reported through the server
	// logger without changing the mapped status. For a call that a budget of
	// WithDeadlines ended the error is context.DeadlineExceeded itself.
	Log func(ctx context.Context, method string, err error, dropped []string)

	// NeutralMethods lists full gRPC method names ("/package.Service/Method")
	// that return Unavailable for errors other than an outermost deliberate gRPC
	// status. A status error wrapped with %w is not outermost.
	NeutralMethods []string

	// InspectJoined answers an error with several causes (errors.Join, fmt.Errorf
	// with two %w) like one with a single unclassified cause: by the caller's
	// context, then Unavailable when any cause is a context error, and Internal
	// otherwise. Without it such an error is Unavailable "unavailable", whatever its
	// causes. A classified error in a branch is not used in either case, while one
	// around the several causes is: the error is answered by it, as any classified one.
	InspectJoined bool
}

// WithErrorMapper installs the mapper for unary and streaming calls. From
// outside in, netgex runs its outer recovery and request logging, the mapper,
// and the rest of the chain with telemetry and application interceptors. The
// mapper does not install a deadline policy. If an inner server budget expires
// while the incoming call context is still live, the error maps to Unavailable;
// an ended caller deadline maps to DeadlineExceeded.
//
// Caller-supplied grpc.ChainUnaryInterceptor and grpc.ChainStreamInterceptor
// options run inside the mapper and before telemetry. The interceptors set by
// WithGRPCUnaryInterceptors and WithGRPCStreamInterceptors run after telemetry.
// gRPC runs a standalone grpc.UnaryInterceptor or grpc.StreamInterceptor
// server option outside the entire chain. To include application interceptors
// in mapping, use the netgex interceptor options or grpc.ChainUnaryInterceptor
// and grpc.ChainStreamInterceptor through WithGRPCServerOptions.
func WithErrorMapper(cfg ErrorMapperConfig) Option {
	return func(s *Server) {
		s.errorMapper = errmap.New(cfg.Log, func(any) {
			s.logSafely(func() { s.logger.Warn("error mapper log callback panicked") })
		}, cfg.NeutralMethods, cfg.InspectJoined)
	}
}

// WithGatewayMuxOptions sets the ServeMux options for the gateway server.
// It replaces anything set by an earlier call; see WithAdditionalGatewayMuxOptions.
func WithGatewayMuxOptions(options ...runtime.ServeMuxOption) Option {
	return func(s *Server) {
		s.gwServerMuxOptions = options
	}
}

// WithAdditionalGatewayMuxOptions adds ServeMux options to those already set,
// in call order. A later WithGatewayMuxOptions discards them.
func WithAdditionalGatewayMuxOptions(options ...runtime.ServeMuxOption) Option {
	return func(s *Server) {
		// Clip, so that appending never writes into a slice the caller owns
		s.gwServerMuxOptions = append(slices.Clip(s.gwServerMuxOptions), options...)
	}
}

// WithHTTPMiddleware adds middlewares around everything the gateway serves: the methods,
// GET /health, GET /readyz, the Swagger UI and what registrars mount. The first is outermost, and
// those of a later call are inside. CORS is around all of them, so a browser can read an
// answer that a middleware gives itself, and never sends them a preflight request.
//
// Package httpx has some. A middleware that wraps the http.ResponseWriter must give it an
// Unwrap method, Flush for methods that stream, and Hijack for a mounted WebSocket.
func WithHTTPMiddleware(middleware ...func(http.Handler) http.Handler) Option {
	return func(s *Server) {
		s.httpMiddleware = append(s.httpMiddleware, middleware...)
	}
}

// WithGatewayCORS enables CORS with the specified options for the gateway.
//
// Without this option the gateway sends no CORS headers at all. With it, a zero
// cors.Options{} allows every origin: set AllowedOrigins to restrict them.
//
//nolint:gocritic // part of the public API, which takes the options by value
func WithGatewayCORS(options cors.Options) Option {
	return func(s *Server) {
		s.gwCORSEnabled = true
		s.gwCORSOptions = options
	}
}

// WithClientAddress puts the address a call came from in its context, for unary and
// streaming calls: clientaddr.FromContext returns it, and clientaddr.Key what to count
// a client by. For a call through the gateway source finds it in the HTTP request, and
// for a direct gRPC call it is the other end of the connection. Pass
// clientaddr.Forwarded(0) when there is no proxy in front of the gateway.
//
// The address is set before every interceptor but a single grpc.UnaryInterceptor or
// grpc.StreamInterceptor passed as a server option. The gateway passes it to the gRPC
// server in the metadata, with a secret that is made anew for every Run and that
// methods do not see, so no client can choose it. An HTTP handler that a registrar
// mounts on the gateway itself has the request, and can call source.
func WithClientAddress(source clientaddr.Source) Option {
	return func(s *Server) {
		s.clientAddress = source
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
// default and wraps the handlers and interceptors: a panic is logged with its
// value and stack, counted in netgex_grpc_panics_total and answered with
// codes.Internal. Alert on that counter, because the process no longer restarts
// on such a bug, and keep secrets and personal data out of panic values. The one
// exception is a grpc.UnaryInterceptor or grpc.StreamInterceptor passed as a
// server option, which gRPC runs outside every chain. Goroutines a handler
// starts, and the decoding of requests and encoding of responses, are outside
// recovery too: a panic there still ends the process. Turn recovery off to let a
// panic end the process.
//
// The recovery sits next to the handler, so an interceptor of your own, such as
// a recovery or error-reporting one, sees the Internal error it returns and
// never the panic. Use WithPanicHandler to report panics, or turn recovery off
// to get the flow of earlier versions back.
func WithRecovery(enabled bool) Option {
	return func(s *Server) {
		s.cfg.RecoveryDisabled = !enabled
	}
}

// WithPanicHandler sets a function that the built-in recovery calls with every
// panic it recovers, with the full method name and the panic value, after the
// panic has been logged and counted and before the caller gets codes.Internal.
// It is the place to report panics to an error tracker: an interceptor of your
// own never sees them, because the recovery sits next to the handler.
//
// The function runs on the goroutine of the panicking call, from inside the
// recovery, so it can capture debug.Stack() and the stack is that of the panic.
// PanicStack(ctx) returns the stack of the panic from the context it is given: for
// a panic that happened while the error of a call was read, in a method of the
// error, debug.Stack() is the stack of the recovery, which is not where the
// panic was. Keep it short. A panic in it is logged as a warning and dropped. It has no
// effect with WithRecovery(false). The panic value may hold secrets or personal
// data; do not pass it on unfiltered.
func WithPanicHandler(handler func(ctx context.Context, method string, p any)) Option {
	return func(s *Server) {
		s.panicHandler = handler
	}
}

// WithRequestLogging enables or disables logging one line per gRPC call through
// the server's logger:
// "rpc" with the method, code and duration, at error level for Internal,
// Unknown, DataLoss and Unavailable. Messages and metadata are never logged, and the
// error only with WithRequestLogErrors. The
// line reports what the handler chain returned: a call gRPC refuses before it,
// such as an unknown method or an undecodable request, is not logged, and a
// failure to send the response afterwards does not show. A
// grpc.UnaryInterceptor or grpc.StreamInterceptor passed as a server option
// runs outside it: a call that interceptor refuses is not logged.
func WithRequestLogging(enabled bool) Option {
	return func(s *Server) {
		s.cfg.RequestLogging = enabled
	}
}

// WithRequestLogErrors adds the error of a failed call to its line of
// WithRequestLogging, as the attribute "error", at the level the line has. It is
// the original error, the one WithErrorMapper was given, and may contain private
// information. A classified error is written as its text, without its cause: use
// ErrorMapperConfig.Log to record that. It is off by default, and does nothing
// without request logging.
// When a budget of WithDeadlines ended the call, the line says so and has the error
// the handler returned after it.
func WithRequestLogErrors(enabled bool) Option {
	return func(s *Server) {
		s.requestLogErrors = enabled
	}
}

// WithRequestLogRefusals(false) leaves out of the lines of WithRequestLogErrors an
// error that is a gRPC status itself, unless the line is at error level. The
// application has written such an error for the caller, and its message can repeat what
// the caller sent. The line keeps the code. A status inside another error is still
// logged, and so is a classified error. It is on by default, and does nothing without
// WithRequestLogErrors.
func WithRequestLogRefusals(enabled bool) Option {
	return func(s *Server) {
		s.requestLogNoRefusals = !enabled
	}
}

// WithCallSpans enables or disables the span that the server records for every
// gRPC call when tracing is on, health checks included. It is on by default.
// Turn it off to keep the tracing provider, and the spans of your own code, while
// something else records the calls, such as otelgrpc.
func WithCallSpans(enabled bool) Option {
	return func(s *Server) {
		s.cfg.CallSpansDisabled = !enabled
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

// WithPprof enables or disables the pprof server. It is on by default.
func WithPprof(enabled bool) Option {
	return func(s *Server) {
		s.cfg.PprofEnabled = enabled
	}
}

// WithSwagger enables or disables the Swagger UI. It is on by default, and
// WithSwaggerDir and WithSwaggerBasePath turn it back on.
func WithSwagger(enabled bool) Option {
	return func(s *Server) {
		s.cfg.SwaggerEnabled = enabled
	}
}

// WithSplash enables or disables the banner printed to stdout at startup. It is
// on by default; turn it off where stdout carries structured logs.
func WithSplash(enabled bool) Option {
	return func(s *Server) {
		s.cfg.SplashDisabled = !enabled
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
func WithTracingBackend(backend, endpoint string) Option {
	return func(s *Server) {
		s.telemetryEnabled = true
		s.cfg.Telemetry.Tracing.Enabled = true
		s.cfg.Telemetry.Tracing.Backend = backend
		s.cfg.Telemetry.Tracing.Endpoint = endpoint
	}
}

// WithMetricsBackend configures which metrics backend to use
func WithMetricsBackend(backend, endpoint string) Option {
	return func(s *Server) {
		s.telemetryEnabled = true
		s.cfg.Telemetry.Metrics.Enabled = true
		s.cfg.Telemetry.Metrics.Backend = backend
		s.cfg.Telemetry.Metrics.Endpoint = endpoint
	}
}

// WithProfilingBackend configures which profiling backend to use
func WithProfilingBackend(backend, endpoint string) Option {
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

// PanicStack returns the stack of the panic that a function passed to
// WithPanicHandler is being called for, taken from the context it is given, and nil
// for any other context. Unlike debug.Stack(), it is the stack of the site of the
// panic when the panic was in a method of an error that was read after the call
// returned, which the recovery has to re-raise to handle it.
func PanicStack(ctx context.Context) []byte { return interceptor.PanicStack(ctx) }
