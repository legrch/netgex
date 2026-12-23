// Package observe tells the application how each call ended.
package observe

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/legrch/netgex/internal/late"
)

// Call is a call that ended.
type Call struct {
	Procedure string
	// Protocol is the transport the call came by, such as "cli", "mcp" or "schedule".
	Protocol string
	Duration time.Duration
	// Err is the error as the inner interceptor or the method returned it, or nil.
	// When a limit of the package deadline ended the call, it is
	// context.DeadlineExceeded together with the error the method returned after it.
	// Its text and causes are private: errx.Find gives what a caller may see.
	Err error
}

// New returns an interceptor that calls report once for every call that returns.
// Install it outside the interceptors that refuse calls, so that refusals are
// reported too, and inside a recovery. A call that panics through it is not
// reported: put another recovery between it and the interceptors that may panic.
func New(report func(context.Context, Call)) connect.ServerInterceptor {
	if report == nil {
		panic("observe: nil report")
	}
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			start := time.Now()
			err := next(ctx, spec, stream)
			call := Call{Procedure: spec.Procedure, Duration: time.Since(start), Err: late.Report(err)}
			if info, ok := connect.CallInfoForServerContext(ctx); ok {
				call.Protocol = info.Protocol
			}
			report(ctx, call)
			return err
		}
	}
}
