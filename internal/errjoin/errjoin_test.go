package errjoin

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJoin(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")

	assert.NoError(t, Join())
	assert.NoError(t, Join(nil, nil))
	assert.Same(t, a, Join(nil, a), "one error comes back as it is")

	joined := Join(a, nil, b)
	assert.ErrorIs(t, joined, a)
	assert.ErrorIs(t, joined, b)
}
