// Package rpcstatus maps the error of a call to the status it is answered with.
package rpcstatus

import (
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
// The chain of errors is walked by gRPC with errors.As and errors.Is, which have
// no end for an error that wraps itself or one whose tree is too large to finish.
// A chain that does not end within maxNodes errors is not walked: only the status
// the error itself carries is used, and any other is Unknown.
//
// err is code of the application: its methods can panic, and so can this
// function. Whoever calls it for an error that has not been read yet does so
// where a panic is recovered, or calls Safe.
func Of(err error) *status.Status {
	if err == nil {
		return nil
	}
	var st *status.Status
	if bounded(err) {
		var ok bool
		if st, ok = status.FromError(err); !ok {
			st = status.FromContextError(err)
		}
	} else {
		st = direct(err)
	}
	if st.Code() == codes.OK {
		return status.New(codes.Unknown, err.Error())
	}
	return st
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

// bounded reports whether the tree of errors err wraps ends within maxNodes
// errors. The count is one for the whole tree, not one for each branch.
func bounded(err error) bool {
	visited := 0
	pending := []error{err}
	for len(pending) > 0 {
		node := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		visited++

		var wrapped []error
		switch w := node.(type) {
		case interface{ Unwrap() error }:
			wrapped = []error{w.Unwrap()}
		case interface{ Unwrap() []error }:
			wrapped = w.Unwrap()
		}
		for _, next := range wrapped {
			if next == nil {
				continue
			}
			if visited+len(pending) >= maxNodes {
				return false
			}
			pending = append(pending, next)
		}
	}
	return true
}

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
