package scheduler

import (
	"fmt"

	"github.com/legrch/netgex/internal/safe"
)

// PanicError is the error of a pass of a Worker that panicked, with WorkerConfig.RecoverPanic.
type PanicError struct {
	// Value is the value of the panic. It is not unwrapped if it is an error: errors.Is and
	// errors.As do not find it.
	Value any

	// Stack is the stack of the goroutine at the panic. The text of the error leaves it out.
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// catchPanic runs call and returns its panic, or nil if it returned. A runtime.Goexit in it
// is no panic, and goes on.
func catchPanic(call func()) (panicked *PanicError) {
	safe.Call(call, func(value any, stack []byte) { panicked = &PanicError{Value: value, Stack: stack} })
	return panicked
}
