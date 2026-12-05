// Package rpcstatus maps the error of a call to the status it is answered with.
package rpcstatus

import (
	"context"
	"reflect"
	"runtime/debug"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxNodes is the number of errors of a chain, all of its branches together and
// the nil ones among them, that are looked at before the chain is taken for one that
// does not end.
const maxNodes = 256

// carrier is an error that carries a status.
type carrier interface{ GRPCStatus() *status.Status }

// Of returns the status gRPC answers a call with when it returns err. It is nil
// for a nil err; for any other it is never nil and never has the code OK.
//
// It maps as grpc-go does when it answers (status.FromError, and, for an error it
// does not take for a status, status.FromContextError):
//
//   - the first error in the chain, in the order errors.As takes it, that has a
//     GRPCStatus method gives the code and the details, with the text of the whole
//     error, or as it is when it is the error itself; a status that is nil is
//     Unknown, and the context errors below are looked for;
//   - otherwise DeadlineExceeded if any error of the chain is
//     context.DeadlineExceeded, or says it is by its Is method, as the error of a
//     net dial does, then in the same way Canceled;
//   - otherwise Unknown, with the text of the error.
//
// A status with the code OK is answered Unknown, as the call has failed.
//
// The chain is collected once, by this package, and the three steps look at what
// was collected: never at status.FromError, errors.As or errors.Is, which have no
// end for an error whose chain wraps itself, or whose Unwrap does not give the
// same answer twice, and compare with == what cannot be compared. No more than
// maxNodes errors are looked at, all the branches together; what is beyond is not
// seen.
//
// err is code of the application: its methods can panic, and so can this
// function. Whoever calls it for an error that has not been read yet does so where a
// panic is recovered, or calls Read.
func Of(err error) *status.Status {
	if err == nil {
		return nil
	}
	nodes := collect(err)
	st := fromStatus(err, nodes)
	if st == nil {
		st = fromContext(err, nodes)
	}
	if st.Code() == codes.OK {
		return status.New(codes.Unknown, err.Error())
	}
	return st
}

// collect returns the errors of the chain of err, err first, in the order errors.As
// and errors.Is visit them. A nil error among the ones a join wraps takes part of
// the budget, as any other.
func collect(err error) []error {
	var nodes []error
	budget := maxNodes
	var visit func(error)
	visit = func(node error) {
		if budget == 0 {
			return
		}
		budget--
		if node == nil {
			return
		}
		nodes = append(nodes, node)
		switch wrapper := node.(type) {
		case interface{ Unwrap() error }:
			visit(wrapper.Unwrap())
		case interface{ Unwrap() []error }:
			for _, inner := range wrapper.Unwrap() {
				if budget == 0 {
					return
				}
				visit(inner)
			}
		}
	}
	visit(err)
	return nodes
}

// fromStatus is status.FromError: the first error that has a GRPCStatus method.
// It is nil when there is none, or when its status is nil, which is not one.
func fromStatus(err error, nodes []error) *status.Status {
	for i, node := range nodes {
		c, ok := node.(carrier)
		if !ok {
			continue
		}
		st := c.GRPCStatus()
		switch {
		case st == nil:
			return nil
		case i == 0:
			return st // the error is the status, as it is
		}
		proto := st.Proto()
		proto.Message = err.Error()
		return status.FromProto(proto)
	}
	return nil
}

// fromContext is status.FromContextError: DeadlineExceeded wherever it is in the
// chain, then Canceled, then Unknown.
func fromContext(err error, nodes []error) *status.Status {
	switch {
	case anyIs(nodes, context.DeadlineExceeded):
		return status.New(codes.DeadlineExceeded, err.Error())
	case anyIs(nodes, context.Canceled):
		return status.New(codes.Canceled, err.Error())
	}
	return status.New(codes.Unknown, err.Error())
}

// anyIs is errors.Is over the nodes: is any of them the target, or does it say it
// is, by its Is method. An error that cannot be compared is never the target by
// ==, and does not panic.
func anyIs(nodes []error, target error) bool {
	for _, node := range nodes {
		if canCompare(node) && node == target { //nolint:errorlint // identity is what is asked
			return true
		}
		if is, ok := node.(interface{ Is(error) bool }); ok && is.Is(target) {
			return true
		}
	}
	return false
}

// canCompare reports whether == on err looks safe: its type can be compared.
func canCompare(err error) bool { return reflect.TypeOf(err).Comparable() }

// Failure is a panic of the application while it was asked about an error.
type Failure struct {
	// Value is what was panicked with; nil for panic(nil) under panicnil=1
	Value any
	// Stack is the stack of the panic
	Stack []byte
}

// Safe is Of for an error that has not been read yet: when reading it panics, the
// status is Internal and ok is false.
func Safe(err error) (st *status.Status, ok bool) {
	st, failure := read(err)
	return st, failure == nil
}

// read is Of, with a panic of the application caught and reported as a Failure,
// with the status Internal.
func read(err error) (st *status.Status, failure *Failure) {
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
	st = Of(err)
	completed = true
	return st, nil
}

// holder keeps what was made of the error of one call, for whoever asks next.
type holder struct {
	mu      sync.Mutex
	read    bool
	err     error
	st      *status.Status
	failure *Failure
}

type holderKey struct{}

// WithHolder returns a context that remembers the status made of the error of a
// call, for Read: the request log, the telemetry and the recovery that answers the
// call each need it, and an error whose methods do not answer the same twice, or
// panic once, must give all three the same one, and be counted as the panic it
// was by whoever of them met it first.
func WithHolder(ctx context.Context) context.Context {
	return context.WithValue(ctx, holderKey{}, new(holder))
}

// Read is Of for an error that has not been read yet, once per call: the status of
// err, or Internal and the Failure that is the panic of reading it. When ctx comes
// from WithHolder, and the error is the one that was read before in it, what was
// made then is returned again, a panic included.
func Read(ctx context.Context, err error) (st *status.Status, failure *Failure) {
	h, held := ctx.Value(holderKey{}).(*holder)
	if !held {
		return read(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.read && same(h.err, err) {
		return h.st, h.failure
	}
	st, failure = read(err)
	h.read, h.err, h.st, h.failure = true, err, st, failure
	return st, failure
}

// same reports whether two errors are the same value; errors that cannot be
// compared are never the same one.
func same(a, b error) (equal bool) {
	defer func() {
		if recover() != nil {
			equal = false // a comparable type that holds what cannot be compared
		}
	}()
	if a == nil || b == nil || !canCompare(a) || !canCompare(b) {
		return false
	}
	return a == b //nolint:errorlint // identity is what is asked
}
