package worker

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownRuntimeError implements runtime.Error outside the runtime.
type ownRuntimeError struct{}

func (ownRuntimeError) RuntimeError() {}
func (ownRuntimeError) Error() string { runtime.Goexit(); return "secret" }

// The text of a value may quote private data, so only that of the runtime is shown.
func TestPanicError_Text(t *testing.T) {
	none, first := []int{}, 0
	runtimeError := catchPanic(func() { _ = none[first] })
	require.NotNil(t, runtimeError)
	require.EqualError(t, runtimeError, "panic: runtime error: index out of range [0] with length 0")

	for want, value := range map[string]any{
		"panic: a value of type string":              "secret",
		"panic: a value of type *errors.errorString": errors.New("secret"),
		"panic: a value of type *fmt.wrapError":      fmt.Errorf("secret: %w", runtimeError.Value.(error)),
	} {
		panicked := catchPanic(func() { panic(value) })
		require.NotNil(t, panicked)
		require.EqualError(t, panicked, want)
		assert.Equal(t, value, panicked.Value)
		assert.Contains(t, string(panicked.Stack), "panic_test.go")
		assert.NotContains(t, string(panicked.Stack), "secret")
	}
	panicked := catchPanic(func() { panic(ownRuntimeError{}) })
	require.EqualError(t, panicked, "panic: a value of type worker.ownRuntimeError")
	require.EqualError(t, catchPanic(func() { panic(&ownRuntimeError{}) }), "panic: a value of type *worker.ownRuntimeError")
	require.EqualError(t, &PanicError{}, "panic: a value of type <nil>") // panic(nil) under GODEBUG=panicnil=1
}

func TestCatchPanic_NothingToCatch(t *testing.T) {
	called := false
	assert.Nil(t, catchPanic(func() { called = true }))
	assert.True(t, called)
}
