package telemetry

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/internal/rpcstatus"
)

// GetUnaryInterceptors returns the unary interceptors for telemetry
func (s *Service) GetUnaryInterceptors() []grpc.UnaryServerInterceptor {
	var interceptors []grpc.UnaryServerInterceptor

	// Add tracing interceptor if enabled
	if s.tracesCalls() {
		interceptors = append(interceptors, s.TracingUnaryInterceptor())
	}

	// Add metrics interceptor if enabled
	if s.config.Telemetry.Metrics.Enabled && s.config.Telemetry.Metrics.Backend == backendPrometheus {
		interceptors = append(interceptors, s.MetricsUnaryInterceptor())
	}

	return interceptors
}

// GetStreamInterceptors returns the stream interceptors for telemetry
func (s *Service) GetStreamInterceptors() []grpc.StreamServerInterceptor {
	var interceptors []grpc.StreamServerInterceptor

	// Add tracing interceptor if enabled
	if s.tracesCalls() {
		interceptors = append(interceptors, s.TracingStreamInterceptor())
	}

	// Add metrics interceptor if enabled
	if s.config.Telemetry.Metrics.Enabled && s.config.Telemetry.Metrics.Backend == backendPrometheus {
		interceptors = append(interceptors, s.MetricsStreamInterceptor())
	}

	return interceptors
}

// tracesCalls reports whether this server records spans for its calls, unless
// the application turned that off. When
// OpenTelemetry is enabled, its settings replace the tracing ones: its traces
// switch decides, and the legacy tracing flag does not matter. Turning its
// traces off leaves the server without a trace exporter.
func (s *Service) tracesCalls() bool {
	if s.config.CallSpansDisabled {
		return false
	}
	cfg := s.config.Telemetry
	if cfg.OTEL.Enabled {
		return cfg.OTEL.TracesEnabled
	}
	return cfg.Tracing.Enabled
}

// rpcTracer returns the tracer for the spans of this server's calls. It comes
// from the server's own provider, never from the global one, which another
// server in the same process may have replaced.
func (s *Service) rpcTracer() trace.Tracer {
	return s.traces.Tracer("grpc.server")
}

// endSpan sets the status of the span of a call and ends it, once the status of the
// call is known: the error is not read here, see rpcstatus.Observe.
func endSpan(ctx context.Context, span trace.Span, err error) {
	rpcstatus.Observe(ctx, err, func(rep rpcstatus.Report) {
		if rep.Failed {
			span.SetStatus(codes.Error, rep.Status.Message())
			span.SetAttributes(attribute.String("error.code", rep.Status.Code().String()))
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	})
}

// statusLabel is the value of the status label of the call metrics.
func statusLabel(rep rpcstatus.Report) string {
	if !rep.Failed {
		return "success"
	}
	return rep.Status.Code().String()
}

// TracingUnaryInterceptor creates a gRPC unary interceptor for tracing
func (s *Service) TracingUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		tracer := s.rpcTracer()

		// The name of a call is the client's choice; only a served method may
		// name a span
		methodName := s.served.Label(info.FullMethod)

		// Start span
		ctx, span := tracer.Start(ctx, methodName,
			trace.WithAttributes(
				attribute.String("rpc.service", s.config.ServiceName),
				attribute.String("rpc.method", methodName),
			),
			trace.WithSpanKind(trace.SpanKindServer),
		)
		observed := false
		defer func() {
			if !observed { // the call did not return
				span.End()
			}
		}()

		// Handle request
		resp, err := handler(ctx, req)

		observed = true
		endSpan(ctx, span, err)
		return resp, err
	}
}

// TracingStreamInterceptor creates a gRPC stream interceptor for tracing
func (s *Service) TracingStreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		tracer := s.rpcTracer()

		// The name of a call is the client's choice; only a served method may
		// name a span
		methodName := s.served.Label(info.FullMethod)

		// Start span
		ctx, span := tracer.Start(ss.Context(), methodName,
			trace.WithAttributes(
				attribute.String("rpc.service", s.config.ServiceName),
				attribute.String("rpc.method", methodName),
				attribute.Bool("rpc.stream", true),
			),
			trace.WithSpanKind(trace.SpanKindServer),
		)
		observed := false
		defer func() {
			if !observed { // the call did not return
				span.End()
			}
		}()

		// Wrap server stream to propagate the context
		wrappedStream := &wrappedServerStream{
			ServerStream: ss,
			ctx:          ctx,
		}

		// Handle stream
		err := handler(srv, wrappedStream)

		observed = true
		endSpan(ctx, span, err)
		return err
	}
}

// MetricsUnaryInterceptor creates a gRPC unary interceptor for Prometheus metrics
func (s *Service) MetricsUnaryInterceptor() grpc.UnaryServerInterceptor {
	// Initialize metrics
	grpcRequestsTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: s.config.Telemetry.Metrics.Namespace,
			Name:      "grpc_requests_total",
			Help:      "Total number of gRPC requests",
		},
		[]string{"method", "status"},
	)

	grpcRequestDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: s.config.Telemetry.Metrics.Namespace,
			Name:      "grpc_request_duration_seconds",
			Help:      "Duration of gRPC requests in seconds",
			Buckets:   []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 2, 5, 10},
		},
		[]string{"method"},
	)

	// Register metrics
	s.registry.MustRegister(
		grpcRequestsTotal,
		grpcRequestDuration,
	)

	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		startTime := time.Now()
		resp, err := handler(ctx, req)
		duration := time.Since(startTime).Seconds()

		method := s.served.Label(info.FullMethod)
		rpcstatus.Observe(ctx, err, func(rep rpcstatus.Report) {
			grpcRequestsTotal.WithLabelValues(method, statusLabel(rep)).Inc()
			grpcRequestDuration.WithLabelValues(method).Observe(duration)
		})

		return resp, err
	}
}

// MetricsStreamInterceptor creates a gRPC stream interceptor for Prometheus metrics
func (s *Service) MetricsStreamInterceptor() grpc.StreamServerInterceptor {
	// Initialize metrics
	grpcStreamRequestsTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: s.config.Telemetry.Metrics.Namespace,
			Name:      "grpc_stream_requests_total",
			Help:      "Total number of gRPC stream requests",
		},
		[]string{"method", "status"},
	)

	grpcStreamDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: s.config.Telemetry.Metrics.Namespace,
			Name:      "grpc_stream_duration_seconds",
			Help:      "Duration of gRPC streams in seconds",
			Buckets:   []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600},
		},
		[]string{"method"},
	)

	// Register metrics
	s.registry.MustRegister(
		grpcStreamRequestsTotal,
		grpcStreamDuration,
	)

	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		startTime := time.Now()
		err := handler(srv, ss)
		duration := time.Since(startTime).Seconds()

		method := s.served.Label(info.FullMethod)
		rpcstatus.Observe(ss.Context(), err, func(rep rpcstatus.Report) {
			grpcStreamRequestsTotal.WithLabelValues(method, statusLabel(rep)).Inc()
			grpcStreamDuration.WithLabelValues(method).Observe(duration)
		})

		return err
	}
}

// wrappedServerStream wraps grpc.ServerStream to modify the context
type wrappedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

// Context returns the wrapped context
func (w *wrappedServerStream) Context() context.Context {
	return w.ctx
}
