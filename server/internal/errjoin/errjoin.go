// Package errjoin joins errors the way netgex returns them.
package errjoin

import "errors"

// Join returns nil for no error, the error itself, unwrapped, for exactly one,
// and errors.Join of them for more, so that errors.Is finds each of them. Nil
// errors are left out. A single failure thus stays what it is, and a caller that
// tests it with a type assertion or compares its chain is not handed a join.
func Join(errs ...error) error {
	var present []error
	for _, err := range errs {
		if err != nil {
			present = append(present, err)
		}
	}
	switch len(present) {
	case 0:
		return nil
	case 1:
		return present[0]
	default:
		return errors.Join(present...)
	}
}

// Wrap returns err with msg in front of it, and asks err for its text only when
// somebody asks the result for its own: fmt.Errorf("%w") does it at once, and an
// error of the application may do anything there, which a rollback must not wait for.
// errors.Is and errors.As see err through it.
func Wrap(msg string, err error) error { return &wrapped{msg, err} }

type wrapped struct {
	msg string
	err error
}

func (w *wrapped) Error() string { return w.msg + ": " + w.err.Error() }
func (w *wrapped) Unwrap() error { return w.err }
