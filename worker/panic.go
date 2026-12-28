package worker

import (
	"fmt"
	"reflect"
	"runtime"

	"github.com/legrch/netgex/internal/safe"
)

// PanicError is the error of a pass that panicked, with Config.RecoverPanic.
type PanicError struct {
	// Value is the value of the panic. It may quote private data, for example in the text of
	// an error, which is why neither the text of a PanicError nor the log of the worker shows
	// it. It is not unwrapped if it is an error: errors.Is and errors.As do not find it.
	Value any

	// Stack is the stack of the goroutine at the panic. The text of the error leaves it out. It
	// shows the arguments of the calls as words of memory, which the log of the worker does not.
	Stack []byte
}

// Error says what was panicked: an error of the Go runtime, such as an index out of range, in
// full, and of any other value only its type, as in "panic: a value of type string".
func (e *PanicError) Error() string { return "panic: " + e.what() }

func (e *PanicError) what() string {
	if err, ok := e.Value.(runtime.Error); ok && ofRuntime(reflect.TypeOf(err)) {
		return err.Error()
	}
	return fmt.Sprintf("a value of type %T", e.Value)
}

// ofRuntime reports whether t is a type of package runtime. The interface alone does not say so:
// an application can implement runtime.Error, with a text of its own.
func ofRuntime(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() == "runtime"
}

// catchPanic runs call and returns its panic, or nil if it returned.
func catchPanic(call func()) *PanicError {
	panicked := safe.Catch(call)
	if panicked == nil {
		return nil
	}
	return &PanicError{Value: panicked.Value, Stack: panicked.Stack}
}
