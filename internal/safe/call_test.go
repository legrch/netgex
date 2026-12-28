package safe

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCall(t *testing.T) {
	type outcome struct {
		handled int
		value   any
		stack   string
	}
	run := func(call func()) (got outcome) {
		Call(call, func(p any, stack []byte) {
			got.handled++
			got.value, got.stack = p, string(stack)
		})
		return got
	}

	assert.Zero(t, run(func() {}), "a call that returned was handled")

	got := run(func() { panic("boom") })
	assert.Equal(t, 1, got.handled)
	assert.Equal(t, "boom", got.value)
	assert.Contains(t, got.stack, "call_test.go", "the stack is not that of the panic")
}

// Goexit is not a panic: it is not handled, and the goroutine ends.
func TestCall_GoexitGoesOn(t *testing.T) {
	handled, returned := false, false
	done := make(chan struct{})
	go func() {
		defer close(done)
		Call(runtime.Goexit, func(any, []byte) { handled = true })
		returned = true
	}()
	<-done
	assert.False(t, handled)
	assert.False(t, returned)
}

func TestCatch(t *testing.T) {
	assert.Nil(t, Catch(func() {}))

	got := Catch(func() { panic("boom") })
	assert.Equal(t, "boom", got.Value)
	assert.Contains(t, string(got.Stack), "call_test.go", "the stack is not that of the panic")
}
