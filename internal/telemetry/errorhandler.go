package telemetry

import (
	"fmt"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
)

// OpenTelemetry hands what was taken from its global providers before one was set
// over to the first provider that is set, once, in the setter, and reports every
// instrument the provider refuses to the error handler of the application there,
// with its own locks held. A handler that panics ends that handover half way: the
// instruments that were not handed over yet stay disconnected for good, and the
// setter is not repeated, since the handover is done once (sync.Once, in v1.35).
//
// So while netgex writes a global, the error handler of the application is replaced by
// one that calls it on a goroutine of its own, and drops a panic or a runtime.Goexit
// of it, which it counts. It is put back when the write is over. The handler, which
// OpenTelemetry reads whenever it reports, is replaced with otel.SetErrorHandler,
// which can be called any number of times and is safe against the concurrent reports
// of OpenTelemetry (an atomic store). The setting of an application that had none
// is left alone: its default handler only logs.

// handlerGuard is what guardErrorHandler keeps while a write is under way.
var handlerGuard struct {
	mu       sync.Mutex
	users    int
	wrapper  *swallowingHandler
	previous otel.ErrorHandler
}

// swallowingHandler is the error handler netgex puts in while it writes a global.
type swallowingHandler struct {
	next   otel.ErrorHandler
	active atomic.Bool
}

// Handle passes the error on to the handler of the application. While the write is
// under way it does so on a goroutine of its own, and the handler may panic or exit
// it: the report ends, with nothing else.
func (h *swallowingHandler) Handle(err error) {
	if !h.active.Load() {
		h.next.Handle(err)
		return
	}
	done := make(chan struct{})
	go func() {
		completed := false
		defer close(done)
		defer func() {
			if !completed {
				swallowed.Add(1)
			}
			_ = recover()
		}()
		h.next.Handle(err)
		completed = true
	}()
	<-done
}

// isDefaultErrorHandler reports whether h is the handler of OpenTelemetry that logs,
// which nothing has replaced. It is not exported by OpenTelemetry: its type is told by
// name, and a handler that is not recognized is only guarded, which is harmless.
func isDefaultErrorHandler(h otel.ErrorHandler) bool {
	return fmt.Sprintf("%T", h) == "*global.ErrDelegator"
}

// guardErrorHandler guards the error handler of the application until the function
// it returns is called. Guards nest: the handler is replaced by the first and put
// back by the last, unless the application has replaced it since.
func guardErrorHandler() (release func()) {
	handlerGuard.mu.Lock()
	defer handlerGuard.mu.Unlock()
	if handlerGuard.users == 0 {
		if previous := otel.GetErrorHandler(); !isDefaultErrorHandler(previous) {
			w := &swallowingHandler{next: previous}
			w.active.Store(true)
			handlerGuard.wrapper, handlerGuard.previous = w, previous
			otel.SetErrorHandler(w)
		}
	}
	handlerGuard.users++

	return func() {
		handlerGuard.mu.Lock()
		defer handlerGuard.mu.Unlock()
		handlerGuard.users--
		if handlerGuard.users > 0 || handlerGuard.wrapper == nil {
			return
		}
		w := handlerGuard.wrapper
		handlerGuard.wrapper = nil
		w.active.Store(false)
		// What the application set meanwhile stays
		if current := otel.GetErrorHandler(); current == otel.ErrorHandler(w) {
			otel.SetErrorHandler(handlerGuard.previous)
		}
		handlerGuard.previous = nil
	}
}
