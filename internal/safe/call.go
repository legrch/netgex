// Package safe calls code of the application, which may panic, without failing with it.
package safe

import "runtime/debug"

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

// Catch runs call and returns its panic, or nil if it returned. A runtime.Goexit in it is no
// panic, and goes on.
func Catch(call func()) (panicked *Panic) {
	Call(call, func(value any, stack []byte) { panicked = &Panic{Value: value, Stack: stack} })
	return panicked
}
