// Package safe calls code of the application, which may panic, without failing with it.
package safe

import (
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
)

// Call runs call and hands handle the value of a panic in it. A panic is a call
// that did not return, which is not the same as a recover() that returned
// something: panic(nil) makes recover() return nil under GODEBUG=panicnil=1, and
// runtime.Goexit, which is not a panic at all, makes it return nil too, with the
// deferred functions running on the way out.
//
// The two are told apart the way golang.org/x/sync/singleflight does it. The call
// runs in a function of its own: after a panic that was recovered that function
// returns, and the code below it runs, while Goexit leaves it for good and
// never gets there. A Goexit is therefore not reported to handle, and goes on.
//
// A panic with a value is handled inside the deferred function, so that its
// stack is still there for the application's panic handler. The stack is taken
// there in every case, for a panic(nil) too, which is handled once the guarded
// function has returned and has no stack left by then: it is the stack of the
// site of the panic, not that of the handling.
func Call(call func(), handle func(p any, stack []byte)) {
	completed, handled := false, false
	var abnormalStack []byte
	func() {
		defer func() {
			if completed {
				return
			}
			p := recover()
			abnormalStack = debug.Stack()
			if p != nil {
				handled = true
				handle(p, abnormalStack)
			}
		}()
		call()
		completed = true
	}()
	if !completed && !handled {
		// panic(nil) under GODEBUG=panicnil=1: recovered, with no value.
		handle(nil, abnormalStack)
	}
}

// Panic is a panic that Catch recovered.
type Panic struct {
	Value any    // nil for a panic(nil) under GODEBUG=panicnil=1
	Stack []byte // of the goroutine at the panic
}

// What says what was panicked: an error of the Go runtime, such as an index out of range, in
// full, and of any other value only its type, as in "a value of type string", because the text
// of a value may quote private data.
func (p *Panic) What() (what string) {
	what = fmt.Sprintf("a value of type %T", p.Value)
	if err, ok := p.Value.(runtime.Error); ok && ofRuntime(reflect.TypeOf(err)) {
		// A nil or empty error of the runtime, which a program can make, panics when it is asked.
		Call(func() { what = err.Error() }, func(any, []byte) {})
	}
	return what
}

// ofRuntime reports whether t is a type of package runtime. The interface alone does not say so:
// an application can implement runtime.Error, with a text of its own.
func ofRuntime(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() == "runtime"
}

// Catch runs call and returns its panic, or nil if it returned. A runtime.Goexit in it is no
// panic, and goes on.
func Catch(call func()) (panicked *Panic) {
	Call(call, func(value any, stack []byte) { panicked = &Panic{Value: value, Stack: stack} })
	return panicked
}
