package passed_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/legrch/netgex/internal/passed"
)

func TestNext(t *testing.T) {
	leaf := errors.New("leaf")
	from := &passed.Error{Err: leaf}
	for name, tc := range map[string]struct {
		err     error
		next    error
		several bool
	}{
		"leaf":               {leaf, nil, false},
		"wrapper":            {fmt.Errorf("a: %w", leaf), leaf, false},
		"passed":             {from, leaf, false},
		"joined by connect":  {errors.Join(from), from, false},
		"joined":             {errors.Join(leaf), nil, true},
		"joined with others": {errors.Join(from, leaf), nil, true},
		"joined twice":       {errors.Join(errors.Join(from)), nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			next, several := passed.Next(tc.err)
			if next != tc.next || several != tc.several { //nolint:errorlint // the very same error
				t.Errorf("Next() = %v, %v", next, several)
			}
		})
	}
	if from.Error() != "leaf" {
		t.Errorf("text %q", from.Error())
	}
}
