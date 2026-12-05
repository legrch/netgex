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
