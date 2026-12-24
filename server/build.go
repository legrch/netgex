package server

import (
	"context"
	"slices"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"

	"github.com/legrch/netgex/server/internal/gateway"
	grpcserver "github.com/legrch/netgex/server/internal/grpc"
	"github.com/legrch/netgex/server/internal/interceptor"
	"github.com/legrch/netgex/server/internal/metrics"
	"github.com/legrch/netgex/server/internal/pprof"
	"github.com/legrch/netgex/server/internal/readiness"
	"github.com/legrch/netgex/server/internal/telemetry"
)

// assembly is what buildProcesses creates for one run.
type assembly struct {
	processes []Process
	// health is nil when health checks are disabled
	health *health.Server
	// readiness is nil without WithReadiness
	readiness *readiness.Readiness
	// publish, never nil, makes the telemetry providers the process-wide ones. It
	// is to be called once the start has succeeded
	publish func(context.Context)
}

// refuseWork tells whoever asks that the server takes no new work.
func (a *assembly) refuseWork() {
	if a.readiness != nil {
		a.readiness.Stop()
	}
	if a.health != nil {
		a.health.Shutdown()
	}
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
		gateway.WithMiddleware(s.httpMiddleware...),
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

// withAddress returns the interceptors that read the optional address of the client, and
// opts with what makes the gateway tell them.
func (s *Server) withAddress(opts []gateway.Option) (
	[]grpc.UnaryServerInterceptor, []grpc.StreamServerInterceptor, []gateway.Option,
) {
	if s.clientAddress == nil {
		return nil, nil, opts
	}
	address := interceptor.NewAddress(s.clientAddress)
	return []grpc.UnaryServerInterceptor{address.Unary}, []grpc.StreamServerInterceptor{address.Stream},
		append(opts, gateway.WithMuxOptions(runtime.WithMetadata(address.Annotate)))
}

// diagnostics returns the servers for scrapes and profiles.
func (s *Server) diagnostics(registry *prometheus.Registry) []Process {
	metricsServer := metrics.NewServer(s.logger, s.cfg.MetricsAddress, s.cfg.CloseTimeout, registry)
	if tm := s.cfg.Telemetry.Metrics; s.telemetryEnabled && tm.Enabled && tm.Backend == "prometheus" {
		metricsServer.Mount(tm.Path)
	}
	if !s.cfg.PprofEnabled {
		return []Process{metricsServer}
	}
	return []Process{metricsServer, pprof.NewServer(s.logger, s.cfg.PprofAddress)}
}

// newGateway returns the gateway, which answers with ready unless it is nil.
func (s *Server) newGateway(
	opts []gateway.Option, serving <-chan struct{}, ready *readiness.Readiness,
) *gateway.Server {
	opts = append(opts, gateway.WithServing(serving))
	if ready != nil {
		opts = append(opts, gateway.WithReadiness(ready))
	}
	return gateway.NewServer(s.logger, s.cfg.CloseTimeout, s.cfg.GRPCAddress, s.cfg.HTTPAddress, opts...)
}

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
	// The chain, outermost first: the optional client address, the outer recovery,
	// request logging, the optional error mapper, the deadline policy, chained gRPC
	// server options, telemetry, a middle recovery, the application's netgex
	// interceptors, the inner recovery, and the handler.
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
	// passed as a server option. The address of the client comes first of all: the
	// panic handler and the log handler, which the outer recovery calls, get it too
	outerUnary, outerStream, gatewayOptions := s.withAddress(s.gatewayOptions())

	// registered hooks learn which methods the gRPC server serves
	var registered []func(map[string]grpc.ServiceInfo)

	// Initialize telemetry if enabled
	if s.telemetryEnabled {
		telemetryService := telemetry.NewService(s.logger, s.cfg, registry)
		registered = append(registered, telemetryService.Expect)
		publish = telemetryService.Publish
		// First, so that it stops after the processes of the application, which
		// finish spans of their own while they drain
		processes = append([]Process{telemetryService}, processes...)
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
		logErrors := interceptor.LogErrors{Enabled: s.requestLogErrors, NoRefusals: s.requestLogNoRefusals}
		outerUnary = append(outerUnary, interceptor.UnaryLogging(s.logger, logErrors))
		outerStream = append(outerStream, interceptor.StreamLogging(s.logger, logErrors))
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

	ready := s.newReadiness()
	gatewayServer := s.newGateway(gatewayOptions, grpcServer.Serving(), ready)

	// Readiness stops after the gateway, which asks it, and before the processes of the
	// application, which its checks may use
	if ready != nil {
		processes = append(processes, ready)
	}
	processes = append(processes, grpcServer, gatewayServer)

	// Processes stop in reverse order, so the diagnostic servers, which are first
	// here, stop last: a scrape or a profile of a server that is draining is
	// when it is most wanted. Telemetry stops just before them, and has its last
	// metrics exposed until then
	return &assembly{
		processes: append(s.diagnostics(registry), processes...),
		health:    healthServer,
		readiness: ready,
		publish:   publish,
	}
}
