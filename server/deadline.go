package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errBudget = errors.New("server deadline budget exceeded")

// DeadlinePolicy sets server-side time limits for unary gRPC calls. Streaming
// calls get no server deadline from this policy: the budget would need to be
// applied to the transport context through a tap handler, which is planned
// separately. An earlier caller deadline still applies. All durations must be
// nonnegative.
type DeadlinePolicy struct {
	Unary time.Duration // Default for unary calls. Zero adds no deadline.

	// Methods overrides the unary default by full gRPC method name, such as
	// /example.v1.Service/Method. Zero adds no deadline for that method.
	Methods map[string]time.Duration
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
	if context.Cause(budgetCtx) == errBudget &&
		ctx.Err() == nil &&
		(err == nil || errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled) {
		return resp, context.DeadlineExceeded
	}
	return resp, err
}
