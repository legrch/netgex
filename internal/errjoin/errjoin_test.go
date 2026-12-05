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

type loud struct{ asked *bool }

func (l loud) Error() string { *l.asked = true; return "loud" }

func TestWrap_DoesNotAskForTheTextUntilItIsAsked(t *testing.T) {
	asked := false
	cause := loud{&asked}

	wrapped := Wrap("context", cause)

	require.False(t, asked, "the error was asked for its text when it was wrapped")
	require.ErrorIs(t, wrapped, cause)
	require.Equal(t, "context: loud", wrapped.Error())
	require.True(t, asked)
}
