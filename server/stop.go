package server

import (
	"context"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// endedByStop reports whether a Run that returned err did so because the server
// stopped it, which is so once the server has begun to stop, whether its caller
// asked for that or a process failed: stopping says so, and is set before the
// processes are told to stop. A worker that returns ctx.Err() when its context ends,
// an HTTP server that returns http.ErrServerClosed once it is shut down, and a
// gRPC server whose Serve began after its Stop (grpc.ErrServerStopped) have done
// what they were asked to, and 1.2.0 did not count that as a failure. Any other
// error after the stop, net.ErrClosed included, is one, and so is a joined error:
// it carries more than the stop, and the rest must not be dropped with it. The
// same errors before the stop are failures.
func endedByStop(stopping bool, err error) bool {
	return stopping && onlyAStop(err)
}

// endedWithContext reports whether a Run that returned err did so with the error of
// the caller's context, once that context has ended: a worker that holds it and returns
// its Err() has been stopped by it, whether that is context.Canceled or
// context.DeadlineExceeded, which is not a stop on any other occasion. The error may be
// wrapped as for any stop. The error of a context that has not ended is a failure,
// and so is a deadline of the worker's own while that context has not ended. Once the
// context given to Run has ended by its deadline, any bare or singly wrapped
// context.DeadlineExceeded that a worker returns is taken for that stop: the two
// cannot be told apart by the error.
func endedWithContext(ctx context.Context, err error) bool {
	ctxErr := ctx.Err()
	return ctxErr != nil && stopChain(err, ctxErr)
}

// maxStopChain bounds the walk of onlyAStop: a chain of wrappers that long, or
// one that leads back to itself, is not a stop.
const maxStopChain = 64

// onlyAStop reports whether err is one of the errors of a stop, possibly wrapped
// by single-error wrapping (fmt.Errorf with one %w). The whole chain is walked
// by hand, and it is a stop only when the walk comes to its end without finding
// anything else: errors.Is would also look inside a joined error, and a failure
// joined to a stop would count as the stop.
//
// A chain is a stop when every node is either a wrapper of one error or one of
// the errors of a stop, and the last node is one of those. A joined error, that is
// a node with Unwrap() []error, a leaf that is none of them, a chain that ends in
// an error of its own, a node that carries a gRPC status other than Canceled,
// wherever it stands (a DataLoss wrapper of a cancellation is a failure), and a
// chain that is too long or leads back to itself are not. Unwrap and GRPCStatus
// are code of the application, and they run under one recover: a panic in any of
// them makes the answer false, wherever in the chain it is, and whatever the nodes
// before it said.
func onlyAStop(err error) bool { return stopChain(err, nil) }

// stopChain is onlyAStop, where the error of a context that has ended, also, counts
// as an error of a stop too.
func stopChain(err, also error) (stop bool) {
	defer func() {
		if recover() != nil {
			stop = false
		}
	}()
	last := false // the last node seen is an error of a stop
	for range maxStopChain {
		if err == nil {
			return last
		}
		if _, joined := err.(interface{ Unwrap() []error }); joined {
			return false // it carries more than a stop
		}
		var explicit bool
		last, explicit = isStop(err, also)
		if explicit && !last {
			return false // it says it is something other than a cancellation
		}
		wrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return last // a leaf
		}
		err = wrapper.Unwrap()
	}
	return false
}

// isStop reports whether err itself, not what it wraps, is an error of a stop:
// context.Canceled, http.ErrServerClosed and grpc.ErrServerStopped, or a status
// error with codes.Canceled, which is what a gRPC client call, or a handler that
// passes on the error of one, returns when its context ends. It also reports
// whether err carries a status of its own, whatever its code. also is the error of a
// context that has ended, if there is one, and is one of a stop as well. GRPCStatus is code
// of the application, and its panic is that of the caller to recover.
func isStop(err, also error) (stop, explicit bool) {
	switch err { //nolint:errorlint // the sentinels are compared by identity on purpose
	case context.Canceled, http.ErrServerClosed, grpc.ErrServerStopped:
		return true, false
	}
	if also != nil && same(err, also) {
		return true, false
	}
	withStatus, ok := err.(interface{ GRPCStatus() *status.Status })
	if !ok {
		return false, false
	}
	st := withStatus.GRPCStatus()
	return st != nil && st.Code() == codes.Canceled, true
}

// maxChainNodes bounds what chainHas looks at.
const maxChainNodes = 256

// chainHas reports whether target is err or anything err wraps, joined errors
// included, as errors.Is does, but on the terms of the server: the walk looks at
// no more than maxChainNodes errors, so a chain that wraps itself ends, and it
// runs under a recover, so an Unwrap that panics ends it as well, with the answer
// false. The errors of a process, those it returns from Run and from Shutdown, are
// code of the application, and errors.Is would loop on the first and panic on the
// second. The Is and As methods of the application's errors are not asked.
func chainHas(err, target error) (found bool) {
	defer func() {
		if recover() != nil {
			found = false
		}
	}()
	budget := maxChainNodes
	var walk func(error) bool
	walk = func(e error) bool {
		if e == nil || budget == 0 {
			return false
		}
		budget--
		if same(e, target) {
			return true
		}
		switch wrapper := e.(type) {
		case interface{ Unwrap() error }:
			return walk(wrapper.Unwrap())
		case interface{ Unwrap() []error }:
			for _, inner := range wrapper.Unwrap() {
				if budget == 0 {
					break // the siblings that are left are not looked at
				}
				if walk(inner) {
					return true
				}
			}
		}
		return false
	}
	return walk(err)
}

// same reports whether two errors are the same one; errors of a type that cannot
// be compared are never the same.
func same(a, b error) (equal bool) {
	defer func() {
		if recover() != nil {
			equal = false
		}
	}()
	return a == b //nolint:errorlint // identity is what is asked
}
