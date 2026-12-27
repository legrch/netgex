package errx

import "github.com/legrch/netgex/internal/passed"

// Find returns the classified error that decides how err is reported. It is the
// rule by which the gRPC error mapper classifies; the mapper applies it after it
// has preserved an outermost GRPCStatus and answered for its neutral methods,
// which Find does not know.
//
// It walks the single-cause chain of err from the outside in and returns the
// first *Error, or an occurrence of the first *Def. An error with several
// causes, such as one made by errors.Join, ends the walk: Find reports false
// even when a branch is classified, because no branch speaks for the others.
// errors.As does look into the branches, so it can disagree with what a client
// is told.
//
// An error that the client of a method called through transports/inproc returned has
// one cause, the error of the method, although connect.Client joins it.
func Find(err error) (*Error, bool) {
	for err != nil {
		next, several := passed.Next(err)
		if several {
			return nil, false
		}
		if failure := classified(err); failure != nil {
			return failure, true
		}
		err = next
	}
	return nil, false
}

// classified makes the checks of errors.As for one node of the chain.
func classified(node error) *Error {
	var failure *Error
	var def *Def
	switch e := node.(type) {
	case *Error:
		failure = e
	case *Def:
		def = e
	case interface{ As(any) bool }:
		if !e.As(&failure) || failure == nil {
			failure = nil
			_ = e.As(&def)
		}
	}
	if failure == nil && def != nil {
		return &Error{def: def}
	}
	return failure
}
