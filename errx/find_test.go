package errx_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/passed"
)

// asError converts itself, like an error of a library that knows errx.
type asError struct{ target error }

func (asError) Error() string { return "as" }
func (e asError) As(target any) bool {
	switch t := target.(type) {
	case **errx.Error:
		failure, ok := e.target.(*errx.Error)
		if ok {
			*t = failure
		}
		return ok
	case **errx.Def:
		def, ok := e.target.(*errx.Def)
		if ok {
			*t = def
		}
		return ok
	}
	return false
}

// joinedAs has several causes and still offers to convert itself.
type joinedAs struct{ asError }

func (joinedAs) Unwrap() []error { return nil }

func TestFind(t *testing.T) {
	busy := errx.Define(errx.Unavailable, "test", "busy", "queue is busy", errx.Fields("queue"))
	denied := errx.New(errx.Forbidden, "denied")
	occurrence := busy.Cause(errors.New("private")).With("queue", "orders")
	var noError *errx.Error
	var noDef *errx.Def

	for name, tc := range map[string]struct {
		err  error
		want *errx.Def // nil: not classified
	}{
		"nil":                          {nil, nil},
		"plain":                        {errors.New("x"), nil},
		"context":                      {context.DeadlineExceeded, nil},
		"definition":                   {busy, busy},
		"occurrence":                   {occurrence, busy},
		"wrapped definition":           {fmt.Errorf("load: %w", denied), denied},
		"wrapped occurrence":           {fmt.Errorf("a: %w", fmt.Errorf("b: %w", occurrence)), busy},
		"outermost wins":               {busy.Cause(denied), busy},
		"join of one":                  {errors.Join(busy), nil},
		"join":                         {errors.Join(errors.New("x"), busy), nil},
		"two causes":                   {fmt.Errorf("%w and %w", busy, denied), nil},
		"classified above a join":      {busy.Cause(errors.Join(denied)), busy},
		"classified below a join":      {fmt.Errorf("a: %w", errors.Join(busy)), nil},
		"converts to occurrence":       {asError{occurrence}, busy},
		"converts to a definition":     {asError{denied}, denied},
		"converts to nothing":          {asError{errors.New("x")}, nil},
		"converts to nil":              {asError{noError}, nil},
		"joined and converts":          {joinedAs{asError{busy}}, nil},
		"from a method in the process": {fmt.Errorf("a: %w", errors.Join(&passed.Error{Err: occurrence})), busy},
		"and joined with another":      {errors.Join(&passed.Error{Err: busy}, errors.New("x")), nil},
		"nil occurrence":               {asError{noDef}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := errx.Find(tc.err)
			if ok != (tc.want != nil) || (got != nil) != ok {
				t.Fatalf("Find() = %v, %v", got, ok)
			}
			if ok && !errors.Is(got, tc.want) {
				t.Errorf("Find() = %v, want an occurrence of %v", got, tc.want)
			}
		})
	}

	got, _ := errx.Find(fmt.Errorf("a: %w", occurrence))
	if got != occurrence || got.Metadata()["queue"] != "orders" {
		t.Errorf("Find() lost the occurrence: %v", got)
	}
}
