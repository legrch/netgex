package rpc

import (
	"context"
	"runtime/debug"
	"sync"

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

// StatusOf returns the status gRPC answers a call with when it returns err, which must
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
func StatusOf(err error) (*status.Status, *Failure) {
	rep, failure := read(err)
	return rep.Status, failure
}

// read is StatusOf with the rest of the report.
func read(err error) (rep Report, failure *Failure) {
	completed := false
	defer func() {
		if completed {
			return
		}
		// recover() is nil for panic(nil) under panicnil=1 and for runtime.Goexit:
		// that the call did not return is what says it failed
		value := recover()
		rep = Report{Failed: true, Status: status.New(codes.Internal, "internal error")}
		failure = &Failure{Value: value, Stack: debug.Stack()}
	}()
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}
	if st.Code() == codes.OK {
		st = status.New(codes.Unknown, err.Error())
	}
	_, itself := err.(interface{ GRPCStatus() *status.Status })
	completed = true
	return Report{Failed: true, Status: st, Itself: ok && itself}, nil
}

// Report is how a call ended.
type Report struct {
	// Failed is false for a call that returned no error
	Failed bool
	// Status is the status the call is answered with; OK when it did not fail
	Status *status.Status
	// Itself is true when the error of the call had the status itself, and not an error
	// inside it. An error whose GRPCStatus method returns nil has none.
	Itself bool
}

// reports are the functions waiting for the report of one call, which is made once,
// by the recovery that answers it. An interceptor that returns before the layers
// below it have, one that runs them on a goroutine of its own and gives up at a
// deadline, lets them finish after the report was made: those read their error
// themselves.
type reports struct {
	mu       sync.Mutex
	fns      []func(Report)
	finished bool
}

type reportsKey struct{}

// WithReports returns a context for a call whose error is read once, by Finish.
func WithReports(ctx context.Context) context.Context {
	return context.WithValue(ctx, reportsKey{}, new(reports))
}

// Observe arranges for fn to be called with how the call ended: by Finish when
// the context is one of WithReports and the call has not been answered yet, so that
// the error is not read by whoever observes it, and at once otherwise, with the
// error read here, once for this observer. fn must not panic.
func Observe(ctx context.Context, err error, fn func(Report)) {
	if r, ok := ctx.Value(reportsKey{}).(*reports); ok {
		r.mu.Lock()
		if !r.finished {
			r.fns = append(r.fns, fn)
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
	rep, _ := reportOf(err)
	fn(rep)
}

// Finish reads err, the final error of a call, once, hands the report to whoever
// observes it and returns the status, which is Internal with the failure when the
// error panicked. err may be nil. A second call reports to no one again.
func Finish(ctx context.Context, err error) (*status.Status, *Failure) {
	rep, failure := reportOf(err)
	if r, ok := ctx.Value(reportsKey{}).(*reports); ok {
		r.mu.Lock()
		fns := r.fns
		r.fns, r.finished = nil, true
		r.mu.Unlock()
		for _, fn := range fns {
			func() {
				defer func() { _ = recover() }() // an observer does not fail the call
				fn(rep)
			}()
		}
	}
	return rep.Status, failure
}

// reportOf is the report of err, nil or not.
func reportOf(err error) (Report, *Failure) {
	if err == nil {
		return Report{Status: status.New(codes.OK, "")}, nil
	}
	return read(err)
}
