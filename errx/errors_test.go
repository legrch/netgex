package errx_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/legrch/netgex/errx"
)

func TestKindZeroValueIsUnknown(t *testing.T) {
	var k errx.Kind
	assert.Equal(t, errx.Unknown, k)
	assert.Equal(t, "Unknown", k.String())
}

func TestKindString(t *testing.T) {
	kinds := []errx.Kind{
		errx.Unknown, errx.Invalid, errx.NotFound, errx.Conflict, errx.Precondition,
		errx.Aborted, errx.Forbidden, errx.Unauthenticated, errx.Exhausted,
		errx.Unavailable, errx.Unimplemented, errx.Internal,
	}
	names := []string{
		"Unknown", "Invalid", "NotFound", "Conflict", "Precondition",
		"Aborted", "Forbidden", "Unauthenticated", "Exhausted",
		"Unavailable", "Unimplemented", "Internal",
	}
	for i, kind := range kinds {
		assert.Equal(t, names[i], kind.String())
	}
	assert.Equal(t, "Unknown", errx.Kind(-1).String())
}
