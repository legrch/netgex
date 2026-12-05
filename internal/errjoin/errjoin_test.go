package errjoin

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJoin(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")

	require.NoError(t, Join())
	require.NoError(t, Join(nil, nil))
	require.Same(t, a, Join(nil, a), "one error comes back as it is")

	joined := Join(a, nil, b)
	require.ErrorIs(t, joined, a)
	require.ErrorIs(t, joined, b)
}
