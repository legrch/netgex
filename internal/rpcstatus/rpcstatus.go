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
// err is code of the application: its methods can panic, and so can this
// function. Whoever calls it for an error that has not been read yet does so
// where a panic is recovered.
func Of(err error) *status.Status {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}
	if st.Code() == codes.OK {
		return status.New(codes.Unknown, err.Error())
	}
	return st
}
