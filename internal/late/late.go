// Package late keeps the error of a call that a server budget has ended. The caller
// gets the end of the budget, and the logs also say what the call was doing.
package late

import "context"

// Error is the end of a budget: it reads and unwraps as context.DeadlineExceeded
// alone, so that nothing answers the caller by the error that came after it. That
// error, original, is for Report; it may be nil.
func Error(original error) error {
	if original == nil {
		return context.DeadlineExceeded
	}
	if _, ok := original.(*ended); ok { // by the budget of an inner interceptor
		return original
	}
	return &ended{original}
}

type ended struct{ original error }

func (*ended) Error() string { return context.DeadlineExceeded.Error() }
func (*ended) Unwrap() error { return context.DeadlineExceeded }

// Report returns err as the application may log it: an Error with its original, and
// any other as it is.
func Report(err error) error {
	if e, ok := err.(*ended); ok {
		return &report{e.original}
	}
	return err
}

type report struct{ original error }

// Error reads the original only when the line is written: its text is code of the
// application and may panic.
func (r *report) Error() string   { return "server budget exceeded: " + r.original.Error() }
func (r *report) Unwrap() []error { return []error{context.DeadlineExceeded, r.original} }
