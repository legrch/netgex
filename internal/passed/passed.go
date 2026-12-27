// Package passed marks an error that a call within the process brought from the
// method to its caller. connect.Client puts every error of a unary call into
// errors.Join, which netgex takes for several causes; the mark tells that there is
// one, and that it came unchanged.
package passed

import "errors"

// Error is the error Err of a method that was called within the process.
type Error struct {
	Err error
	// Started says that the method had received its request.
	Started bool
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Next returns the error that err wraps, or nil. several reports that err has several
// causes instead, none of which speaks for it. A joined error whose only cause is an
// *Error does not count as such. A caller that walks a chain uses it for errors.Unwrap.
func Next(err error) (next error, several bool) {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return errors.Unwrap(err), false
	}
	if causes := joined.Unwrap(); len(causes) == 1 {
		if only, ok := causes[0].(*Error); ok {
			return only, false
		}
	}
	return nil, true
}
