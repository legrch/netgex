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

	"github.com/legrch/netgex/internal/rpcmethod"
	"github.com/legrch/netgex/internal/rpcstatus"
)

// Recovery turns a panic into codes.Internal. gRPC runs handlers on goroutines
// of its own, so without this one panicking call ends the whole process.
type Recovery struct {
	logger  *slog.Logger
	panics  *prometheus.CounterVec
	onPanic func(ctx context.Context, method string, p any)
	// served is what the panic counter may be labeled with: a panic in a call to
	// any other method counts as Unknown
	served rpcmethod.Set
}

// NewRecovery creates a Recovery and registers its panic counter. When onPanic
// is not nil, it is called with every panic recovered, after it has been logged
// and before the caller gets its answer.
func NewRecovery(
	logger *slog.Logger, registry prometheus.Registerer, onPanic func(ctx context.Context, method string, p any),
) *Recovery {
	panics := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "netgex_grpc_panics_total",
		Help: "Panics recovered while serving gRPC calls.",
	}, []string{"method"})
	registry.MustRegister(panics)

	return &Recovery{logger: logger, panics: panics, onPanic: onPanic}
}

// Expect creates the counter of every method at zero, so that a first panic
// shows up as an increase, and makes those methods the only ones the counter
// is labeled with.
func (r *Recovery) Expect(services map[string]grpc.ServiceInfo) {
	for _, method := range r.served.Add(services) {
		r.panics.WithLabelValues(method)
	}
	r.panics.WithLabelValues(rpcmethod.Unknown)
}

// Unary returns the interceptor for unary calls, for any place in the chain but
// the outermost one. It recovers panics and passes the error on as it is: the
// interceptors around it, and the application's own, read the error the handler
// returned, not a copy of it. It does not read the error itself.
func (r *Recovery) Unary() grpc.UnaryServerInterceptor { return r.unary(false) }

// Stream returns the interceptor for streaming calls, for any place in the chain
// but the outermost one: see Unary.
func (r *Recovery) Stream() grpc.StreamServerInterceptor { return r.stream(false) }

// OutermostUnary returns the interceptor for unary calls that stands first in the
// chain, with nothing but gRPC itself after it. It reads the final error of the
// call once, see answer.
func (r *Recovery) OutermostUnary() grpc.UnaryServerInterceptor { return r.unary(true) }

// OutermostStream returns the interceptor for streaming calls that stands first
// in the chain: see OutermostUnary.
func (r *Recovery) OutermostStream() grpc.StreamServerInterceptor { return r.stream(true) }

func (r *Recovery) unary(outermost bool) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
		if outermost {
			ctx = rpcstatus.WithReports(ctx)
		}
		guard(func() {
			resp, err = next(ctx, req)
			if outermost {
				err = answer(ctx, err)
			}
		}, func(p any, stack []byte) {
			resp, err = nil, r.recovered(ctx, info.FullMethod, p, stack, outermost)
		})
		return resp, err
	}
}

func (r *Recovery) stream(outermost bool) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) (err error) {
		if outermost {
			ss = &reportingStream{ServerStream: ss, ctx: rpcstatus.WithReports(ss.Context())}
		}
		guard(func() {
			err = next(srv, ss)
			if outermost {
				err = answer(ss.Context(), err)
			}
		}, func(p any, stack []byte) {
			err = r.recovered(ss.Context(), info.FullMethod, p, stack, outermost)
		})
		return err
	}
}

// reportingStream is a stream whose context carries the observers of the call.
type reportingStream struct {
	grpc.ServerStream
	ctx context.Context //nolint:containedctx // the stream's own context, as grpc's wrapper has
}

func (s *reportingStream) Context() context.Context { return s.ctx }

// answer reads the final error of a call, once: the logging and the telemetry,
// which stand inside this recovery, do not read it, they are told what was made
// of it, so the code on the wire, in the log and in the metrics are one. It
// returns the error the call is answered with, so that gRPC, which reads it again
// on the goroutine of the call, outside the chain, where a panic ends the process,
// finds no method of the application to call: GRPCStatus is the one it uses, and
// it returns the status made here.
//
// The status is the one gRPC would have made of the error, see rpcstatus.Of. The
// error also wraps the original, so that what stands outside the chain, an
// interceptor passed as the single grpc.UnaryInterceptor server option, or a stats
// handler, can still find the errors of the application with errors.Is and
// errors.As. A panic while reading it is a panic of the call, recovered, counted,
// logged and answered with codes.Internal.
func answer(ctx context.Context, err error) error {
	st, failure := rpcstatus.Finish(ctx, err)
	if failure != nil {
		panic(heldPanic{failure})
	}
	if err == nil {
		return nil
	}
	return &answered{status: st, text: st.Err().Error(), err: err}
}

// heldPanic is a panic of reading the error of a call, raised here so that it is
// recovered, counted and logged like any other, with the value and the stack it
// had.
type heldPanic struct{ failure *rpcstatus.Failure }

// answered is the error of a call as it is answered. It has no method that can
// fail but Unwrap, which is the application's own.
type answered struct {
	status *status.Status
	text   string
	err    error
}

func (a *answered) Error() string              { return a.text }
func (a *answered) GRPCStatus() *status.Status { return a.status }
func (a *answered) Unwrap() error              { return a.err }

// guard runs call and hands handle the value of a panic in it. A panic is a call
// that did not return, which is not the same as a recover() that returned
// something: panic(nil) makes recover() return nil under GODEBUG=panicnil=1, and
// runtime.Goexit, which is not a panic at all, makes it return nil too, with the
// deferred functions running on the way out.
//
// The two are told apart the way golang.org/x/sync/singleflight does it. The call
// runs in a function of its own: after a panic that was recovered that function
// returns, and the code below it runs, while Goexit leaves it for good and
// never gets there. A Goexit is therefore not reported to handle, and goes on.
//
// A panic with a value is handled inside the deferred function, so that its
// stack is still there for the application's panic handler. The stack is taken
// there in every case, for a panic(nil) too, which is handled once the guarded
// function has returned and has no stack left by then: it is the stack of the
// site of the panic, not that of the handling.
func guard(call func(), handle func(p any, stack []byte)) {
	completed, handled := false, false
	var abnormalStack []byte
	func() {
		defer func() {
			if completed {
				return
			}
			p := recover()
			abnormalStack = debug.Stack()
			if p != nil {
				handled = true
				handle(p, abnormalStack)
			}
		}()
		call()
		completed = true
	}()
	if !completed && !handled {
		// panic(nil) under GODEBUG=panicnil=1: recovered, with no value.
		handle(nil, abnormalStack)
	}
}

// recovered records a panic. Its value and stack go to the log and to the
// application's own handler only; the caller gets a fixed message.
//
// This function runs inside a deferred recover, so it must not panic itself: it
// would take the process down with the very call it was meant to save. The
// counter is therefore labeled from the set of served methods and never with
// the name of the call, which may hold bytes a label cannot.
func (r *Recovery) recovered(ctx context.Context, method string, p any, stack []byte, outermost bool) error {
	if held, ok := p.(heldPanic); ok {
		p, stack = held.failure.Value, held.failure.Stack
	}
	r.panics.WithLabelValues(r.served.Label(method)).Inc()
	writeSafely(func() {
		r.logger.ErrorContext(ctx, "panic in interceptor or handler", "method", method, "panic", fmt.Sprint(p), "stack", string(stack))
	})
	if r.onPanic != nil {
		r.notify(context.WithValue(ctx, stackKey{}, stack), method, p)
	}

	failure := status.Error(codes.Internal, "internal error")
	if outermost {
		// A panic that only this recovery met, in an interceptor passed as a server
		// option, leaves the layers inside waiting to be told how the call ended:
		// it ended as Internal. Told already, they are not told again.
		_, _ = rpcstatus.Finish(ctx, failure)
	}
	return failure
}

// stackKey carries the stack of the panic a panic handler is called for.
type stackKey struct{}

// PanicStack returns the stack of the panic that the application's panic handler
// is being called for, from the context it is given, or nil outside one. It is the
// stack of the site of the panic, also when that was in an error that panicked as
// it was read, where the stack of the handler's own goroutine would be that of the
// recovery.
func PanicStack(ctx context.Context) []byte {
	stack, _ := ctx.Value(stackKey{}).([]byte)
	return stack
}

// notify calls the application's panic handler on the goroutine of the call. It
// runs inside the deferred recover, so the stack of the panic is still there
// for the handler to capture. A panic of the handler itself is logged, with its
// own value rather than the one it was told about, and dropped.
func (r *Recovery) notify(ctx context.Context, method string, p any) {
	guard(func() { r.onPanic(ctx, method, p) }, func(failure any, _ []byte) {
		writeSafely(func() {
			r.logger.WarnContext(ctx, "the panic handler panicked", "method", method, "panic", fmt.Sprint(failure))
		})
	})
}

// writeSafely runs a log call on the goroutine of a call, where a panic in the
// application's log handler would otherwise end the process.
// The record is dropped without a word: writing about it to another output would bring that
// output's failures into the call, and a write to a closed standard error ends
// the process.
func writeSafely(write func()) {
	defer func() {
		_ = recover()
	}()
	write()
}
