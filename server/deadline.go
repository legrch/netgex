package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"google.golang.org/grpc"

	"github.com/legrch/netgex/server/internal/errmap"
	"github.com/legrch/netgex/server/internal/interceptor"
)

var errBudget = errors.New("server deadline budget exceeded")

// DeadlinePolicy sets server-side time limits for unary gRPC calls. Streaming
// calls get no server deadline from this policy: the budget would need to be
// applied to the transport context through a tap handler, which is planned
// separately. An earlier caller deadline still applies. All durations must be
// nonnegative.
//
// The budget starts when the deadline interceptor is entered and works by cooperative
// cancellation: handlers see the bounded context end, and the server judges the result
// when the chain returns. A call whose server budget fired answers DeadlineExceeded,
// whatever the handler returned after it, unless KeepStatus or KeepAnswer is set. A caller
// that needs a bound on response time sets its own deadline.
type DeadlinePolicy struct {
	Unary time.Duration // Default for unary calls. Zero adds no deadline.

	// Methods overrides the unary default by full gRPC method name, such as
	// /example.v1.Service/Method. Zero adds no deadline for that method.
	Methods map[string]time.Duration

	// KeepStatus keeps an error of the chain that is itself a gRPC status, one with a
	// GRPCStatus method, when the budget has fired: a deliberate answer, such as an
	// Unavailable with a retry delay, reaches the caller. A status wrapped with %w, any
	// other error still answer DeadlineExceeded, and so does a success without KeepAnswer.
	KeepStatus bool

	// KeepAnswer delivers the response of a chain that returned one without an error after
	// the budget had fired: the work is done, and the response may hold the only copy of
	// what it made, such as a secret. The context of the handler still ends with the budget,
	// so one that returns the error of its context answers DeadlineExceeded, and a caller
	// whose own deadline is over no longer gets the response. A success without a response
	// (nil, or a nil pointer) answers DeadlineExceeded. Streaming calls are as without it:
	// they get no deadline from this policy, so there is no late answer to keep.
	KeepAnswer bool
}

func (p DeadlinePolicy) validate() error {
	if p.Unary < 0 {
		return fmt.Errorf("deadline policy: unary default must be nonnegative, got %s", p.Unary)
	}
	for method, d := range p.Methods {
		if d < 0 {
			return fmt.Errorf("deadline policy: duration for %q must be nonnegative, got %s", method, d)
		}
	}
	return nil
}

func (p DeadlinePolicy) duration(method string, fallback time.Duration) time.Duration {
	if d, ok := p.Methods[method]; ok {
		return d
	}
	return fallback
}

func (p DeadlinePolicy) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	d := p.duration(info.FullMethod, p.Unary)
	if d == 0 {
		return handler(ctx, req)
	}
	budgetCtx, cancel := context.WithTimeoutCause(ctx, d, errBudget)
	defer cancel()
	resp, err := handler(budgetCtx, req)
	// Once the server's own budget has fired the call has failed, whatever the handler
	// returned after it, except for what the policy keeps. The caller's cancellation, if it came first, is not the budget.
	if errors.Is(context.Cause(budgetCtx), errBudget) {
		if p.KeepAnswer && err == nil && hasResponse(resp) {
			return resp, nil
		}
		if p.KeepStatus {
			if kept, ok := errmap.KeepStatus(err); ok {
				return nil, kept
			}
		}
		// With KeepStatus the error was asked for a status above, and has none
		interceptor.KeepLate(ctx, err, !p.KeepStatus)
		return nil, context.DeadlineExceeded
	}
	return resp, err
}

// hasResponse reports whether resp is there to be sent: a nil pointer in the interface,
// such as (*Reply)(nil), is none.
func hasResponse(resp any) bool {
	v := reflect.ValueOf(resp)
	return v.IsValid() && (v.Kind() != reflect.Pointer || !v.IsNil())
}
