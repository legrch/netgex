// Package rpcstatus maps the error of a call to the status it is answered with,
// and reports it once.
package rpcstatus

import (
	"context"
	"runtime/debug"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Failure is a panic of the application while its error was read.
type Failure struct {
	// Value is what was panicked with; nil for panic(nil) under panicnil=1
	Value any
	// Stack is the stack of the panic
	Stack []byte
}

// Of returns the status gRPC answers a call with when it returns err, which must
// not be nil. It is the sequence of the gRPC server (google.golang.org/grpc
// server.go): status.FromError, then, for an error that is not a status,
// status.FromContextError. Nothing is re-implemented here, so what gRPC answers
// is what this answers, for any error.
//
// A status with the code OK is answered Unknown, as the call has failed.
//
// An error is code of the application, and reading it can panic: the status is
// then Internal, "internal error", and the failure says what happened. Nothing
// else is guarded: a chain that wraps itself has no end for gRPC either.
func Of(err error) (st *status.Status, failure *Failure) {
	completed := false
	defer func() {
		if completed {
			return
		}
		// recover() is nil for panic(nil) under panicnil=1 and for runtime.Goexit:
		// that the call did not return is what says it failed
		value := recover()
		st, failure = status.New(codes.Internal, "internal error"), &Failure{Value: value, Stack: debug.Stack()}
	}()
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}
	if st.Code() == codes.OK {
		st = status.New(codes.Unknown, err.Error())
	}
	completed = true
	return st, nil
}

// Report is how a call ended.
type Report struct {
	// Failed is false for a call that returned no error
	Failed bool
	// Status is the status the call is answered with; OK when it did not fail
	Status *status.Status
}

// reports are the functions waiting for the report of one call, which is made
// once, by the recovery that answers it. They are added on the goroutine of the
// call, as its interceptors return.
type reports struct{ fns []func(Report) }

type reportsKey struct{}

// WithReports returns a context for a call whose error is read once, by Finish.
func WithReports(ctx context.Context) context.Context {
	return context.WithValue(ctx, reportsKey{}, new(reports))
}

// Observe arranges for fn to be called with how the call ended: by Finish when
// the context is one of WithReports, so that the error is not read by whoever
// observes it, and at once otherwise, with the error read here, once for this
// observer. fn is called on the goroutine of the call, and must not panic.
func Observe(ctx context.Context, err error, fn func(Report)) {
	if r, ok := ctx.Value(reportsKey{}).(*reports); ok {
		r.fns = append(r.fns, fn)
		return
	}
	rep, _ := reportOf(err)
	fn(rep)
}

// Finish reads err, the final error of a call, once, hands the report to whoever
// observes it and returns the status, which is Internal with the failure when the
// error panicked. err may be nil.
func Finish(ctx context.Context, err error) (*status.Status, *Failure) {
	rep, failure := reportOf(err)
	if r, ok := ctx.Value(reportsKey{}).(*reports); ok {
		for _, fn := range r.fns {
			func() {
				defer func() { _ = recover() }() // an observer does not fail the call
				fn(rep)
			}()
		}
		r.fns = nil
	}
	return rep.Status, failure
}

// reportOf is the report of err, nil or not.
func reportOf(err error) (Report, *Failure) {
	if err == nil {
		return Report{Status: status.New(codes.OK, "")}, nil
	}
	st, failure := Of(err)
	return Report{Failed: true, Status: st}, failure
}
