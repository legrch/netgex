// Package recovery keeps a panic of one call from ending the process.
package recovery

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/legrch/netgex/internal/guard"
)

// ErrPanic is the error of a call that panicked. It is not classified, so every
// transport reports an internal error, and the outcome of an action is unknown.
var ErrPanic = errors.New("recovery: the call panicked")

// Report receives the value and the stack of a panic, for a log or a counter. It
// runs on the goroutine of the call. A panic of its own is dropped.
type Report func(ctx context.Context, procedure string, value any, stack []byte)

// New returns an interceptor that turns a panic of anything inside it into
// ErrPanic. Install it first, and again directly around the methods when the
// interceptors between them should see the panic of a method as an error. It
// panics if report is nil: a panic must not disappear.
//
// It cannot recover a panic on a goroutine that a method starts itself.
func New(report Report) connect.ServerInterceptor {
	if report == nil {
		panic("recovery: nil report")
	}
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (err error) {
			guard.Run(func() { err = next(ctx, spec, stream) }, func(value any, stack []byte) {
				err = ErrPanic
				guard.Run(func() { report(ctx, spec.Procedure, value, stack) }, func(any, []byte) {})
			})
			return err
		}
	}
}
