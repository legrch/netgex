// Package rpcstatus maps the error of a call to the status it is answered with.
package rpcstatus

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Of returns the status gRPC answers a call with when it returns err. It is nil
// for a nil err; for any other it is never nil and never has the code OK. A status
// error keeps its code, message and details; any other error is read the way
// status.FromContextError does, Canceled or DeadlineExceeded for a context error,
// also when it is wrapped, and Unknown otherwise, with the text of the error. An
// error that carries a status with the code OK is answered Unknown, as it has
// failed.
//
// The chain of the error is walked once, by this package, and never by
// status.FromError, errors.As or errors.Is, which have no end for an error whose
// chain wraps itself, or whose Unwrap does not give the same answer twice. The walk
// is in the order errors.As takes, looks at each error for a GRPCStatus method and
// for context.Canceled and context.DeadlineExceeded themselves, and stops at the
// first it finds. It looks at no more than maxNodes errors, all the branches
// together; an error whose chain is longer, or has no end, has the status it
// carries itself, or Unknown. The Is and As methods of the error are not asked.
//
// err is code of the application: its methods can panic, and so can this
// function. Whoever calls it for an error that has not been read yet does so
// where a panic is recovered, or calls Safe.
func Of(err error) *status.Status {
	if err == nil {
		return nil
	}
	w := walk{budget: maxNodes}
	w.visit(err, err)
	st := w.found
	if st == nil {
		st = direct(err)
	}
	if st.Code() == codes.OK {
		return status.New(codes.Unknown, err.Error())
	}
	return st
}

// walk is one look through the chain of an error.
type walk struct {
	budget int
	// found is the status the walk ended with, nil if it found none
	found *status.Status
}

// visit looks at node, and at what it wraps, in the order of errors.As. It reports
// whether the walk is over: a status was found, or the budget is spent, in which
// case there is none.
func (w *walk) visit(root, node error) (over bool) {
	if node == nil {
		return false
	}
	if w.budget == 0 {
		w.found = nil
		return true
	}
	w.budget--

	if carrier, ok := node.(interface{ GRPCStatus() *status.Status }); ok {
		w.found = w.statusOf(root, node, carrier)
		return true
	}
	//nolint:errorlint // the sentinels are looked for by identity, as the context package has them
	switch node {
	case context.DeadlineExceeded:
		w.found = status.New(codes.DeadlineExceeded, root.Error())
		return true
	case context.Canceled:
		w.found = status.New(codes.Canceled, root.Error())
		return true
	}

	switch wrapper := node.(type) {
	case interface{ Unwrap() error }:
		return w.visit(root, wrapper.Unwrap())
	case interface{ Unwrap() []error }:
		for _, inner := range wrapper.Unwrap() {
			if w.budget == 0 {
				w.found = nil
				return true
			}
			if w.visit(root, inner) {
				return true
			}
		}
	}
	return false
}

// statusOf is the status of a node that carries one, as status.FromError makes it:
// the one the error is itself, as it is, and the code and details of the one it
// wraps, under the text of the whole error.
func (*walk) statusOf(root, node error, carrier interface{ GRPCStatus() *status.Status }) *status.Status {
	st := carrier.GRPCStatus()
	switch {
	case st == nil:
		return status.New(codes.Unknown, root.Error())
	//nolint:errorlint // whether the error is the root itself is what is asked
	case node == root:
		return st
	}
	proto := st.Proto()
	proto.Message = root.Error()
	return status.FromProto(proto)
}

// Safe is Of for an error that has not been read yet: when reading it panics, the
// status is Internal and ok is false.
func Safe(err error) (st *status.Status, ok bool) {
	completed := false
	defer func() {
		if !completed {
			_ = recover()
			st, ok = status.New(codes.Internal, "internal error"), false
		}
	}()
	st, ok = Of(err), true
	completed = true
	return st, ok
}

// maxNodes is the number of errors of a chain, all of its branches together, that
// are walked before the chain is taken for one that does not end.
const maxNodes = 256

// direct is the status of an error that is not walked: the one it carries itself,
// as status.FromError reads it first, or Unknown.
func direct(err error) *status.Status {
	if carrier, ok := err.(interface{ GRPCStatus() *status.Status }); ok {
		if st := carrier.GRPCStatus(); st != nil {
			return st
		}
	}
	return status.New(codes.Unknown, err.Error())
}
