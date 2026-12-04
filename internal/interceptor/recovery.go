// Package interceptor holds the gRPC interceptors netgex installs itself.
package interceptor

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Recovery turns a panic into codes.Internal. gRPC runs handlers on goroutines
// of its own, so without this one panicking call ends the whole process.
type Recovery struct {
	logger *slog.Logger
	panics *prometheus.CounterVec
}

// NewRecovery creates a Recovery and registers its panic counter.
func NewRecovery(logger *slog.Logger, registry prometheus.Registerer) *Recovery {
	panics := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "netgex_grpc_panics_total",
		Help: "Panics recovered while serving gRPC calls.",
	}, []string{"method"})
	registry.MustRegister(panics)

	return &Recovery{logger: logger, panics: panics}
}

// Expect creates the counter of every method at zero, so that a first panic
// shows up as an increase.
func (r *Recovery) Expect(services map[string]grpc.ServiceInfo) {
	for service, info := range services {
		for _, method := range info.Methods {
			r.panics.WithLabelValues("/" + service + "/" + method.Name)
		}
	}
}

// Unary returns the interceptor for unary calls.
func (r *Recovery) Unary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if p := recover(); p != nil {
				resp, err = nil, r.recovered(ctx, info.FullMethod, p)
			}
		}()
		return next(ctx, req)
	}
}

// Stream returns the interceptor for streaming calls.
func (r *Recovery) Stream() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = r.recovered(ss.Context(), info.FullMethod, p)
			}
		}()
		return next(srv, ss)
	}
}

// recovered records a panic. Its value and stack go to the log only; the caller
// gets a fixed message.
func (r *Recovery) recovered(ctx context.Context, method string, p any) error {
	r.panics.WithLabelValues(method).Inc()
	stack := string(debug.Stack())
	writeSafely(func() {
		r.logger.ErrorContext(ctx, "panic in handler", "method", method, "panic", fmt.Sprint(p), "stack", stack)
	})

	return status.Error(codes.Internal, "internal error")
}

// writeSafely runs a log call on the goroutine of a call, where a panic in the
// application's log handler would otherwise end the process. The record is
// dropped without a word: writing about it to another output would bring that
// output's failures into the call, and a write to a closed standard error ends
// the process.
func writeSafely(write func()) {
	defer func() {
		_ = recover()
	}()
	write()
}
