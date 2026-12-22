// Package deadline limits the time of calls on the server's side.
package deadline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
)

var errBudget = errors.New("deadline: server budget exceeded")

// Policy sets the limits. All durations must be nonnegative.
type Policy struct {
	Default time.Duration // For every unary method. Zero adds no limit.

	// Procedures replaces Default for the methods it names, such as
	// "/acme.v1.Billing/GetPlan". Zero adds no limit for that method.
	Procedures map[string]time.Duration
}

// New returns an interceptor that ends the context of a unary call when its limit
// is over. An earlier deadline of the caller still applies.
//
// The limit is cooperative: a method that ignores its context keeps running and
// keeps the caller waiting. A call whose limit is over returns
// context.DeadlineExceeded whatever the method returned after it, so an action may
// have taken effect: its outcome is unknown.
func New(policy Policy) (connect.ServerInterceptor, error) {
	if policy.Default < 0 {
		return nil, fmt.Errorf("deadline: the default must be nonnegative, got %s", policy.Default)
	}
	limits := make(map[string]time.Duration, len(policy.Procedures))
	for procedure, limit := range policy.Procedures {
		if limit < 0 {
			return nil, fmt.Errorf("deadline: the limit of %s must be nonnegative, got %s", procedure, limit)
		}
		limits[procedure] = limit
	}
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			limit, ok := limits[spec.Procedure]
			if !ok {
				limit = policy.Default
			}
			if limit == 0 || spec.StreamType != connect.StreamTypeUnary {
				return next(ctx, spec, stream)
			}
			limited, cancel := context.WithTimeoutCause(ctx, limit, errBudget)
			defer cancel()
			err := next(limited, spec, stream)
			if errors.Is(context.Cause(limited), errBudget) {
				return context.DeadlineExceeded
			}
			return err
		}
	}, nil
}
