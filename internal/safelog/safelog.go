// Package safelog makes a logger that survives its own handler.
package safelog

import (
	"context"
	"log/slog"
	"sync/atomic"
)

// New returns a logger whose handler cannot panic: the handler of the application
// is code of the application, and it is called from the lifecycle of the server, at
// the start, at a rollback after a failed start, and from goroutines of its own
// during a shutdown, where a panic would end the process, or end a rollback half way
// and leave listeners bound. A record whose handler panics is dropped, silently:
// nothing is written about it, to any output, and the panic value is not even
// formatted, since either would bring the failures of that output, or of the value's
// own methods, in. Dropped counts them.
//
// The logger is for the server's own use. It is never made the default logger of
// the process, see Inner: slog redirects the log package into a default logger
// whose handler is not its own, and a handler that writes through the log package
// would then call itself.
//
// A nil logger is returned as it is.
func New(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return nil
	}
	if _, already := logger.Handler().(handler); already {
		return logger
	}
	return slog.New(handler{logger.Handler()})
}

// Inner returns the logger New wrapped, with whatever attributes and groups it was
// given since, as the application's own handler writes them: the one to hand
// to slog.SetDefault. A logger that was not made by New is returned as it is.
func Inner(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return nil
	}
	if wrapped, ok := logger.Handler().(handler); ok {
		return slog.New(wrapped.inner)
	}
	return logger
}

var dropCount atomic.Int64

// Dropped is how many records, and derived handlers, were lost to a handler that
// panicked, in this process.
func Dropped() int64 { return dropCount.Load() }

// handler wraps the handler of the application. Each method tells a panic from a
// call that returned by a flag, not by the value of recover(): panic(nil) under
// GODEBUG=panicnil=1 is recovered as nil, and runtime.Goexit as well.
type handler struct{ inner slog.Handler }

func (h handler) Enabled(ctx context.Context, level slog.Level) (enabled bool) {
	completed := false
	defer func() {
		if !completed {
			_ = recover() // not formatted, not written
			dropCount.Add(1)
			enabled = false
		}
	}()
	enabled = h.inner.Enabled(ctx, level)
	completed = true
	return enabled
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h handler) Handle(ctx context.Context, record slog.Record) (err error) {
	completed := false
	defer func() {
		if !completed {
			_ = recover() // not formatted, not written
			dropCount.Add(1)
			err = nil
		}
	}()
	err = h.inner.Handle(ctx, record)
	completed = true
	return err
}

func (h handler) WithAttrs(attrs []slog.Attr) (derived slog.Handler) {
	completed := false
	defer func() {
		if !completed {
			_ = recover() // not formatted, not written
			dropCount.Add(1)
			derived = h
		}
	}()
	derived = handler{h.inner.WithAttrs(attrs)}
	completed = true
	return derived
}

func (h handler) WithGroup(name string) (derived slog.Handler) {
	completed := false
	defer func() {
		if !completed {
			_ = recover() // not formatted, not written
			dropCount.Add(1)
			derived = h
		}
	}()
	derived = handler{h.inner.WithGroup(name)}
	completed = true
	return derived
}

// Call runs write, a log call, on a goroutine of its own and waits for it, so that a
// handler that panics, or that ends its goroutine with runtime.Goexit, which no
// recover stops, ends only that goroutine: the caller, a rollback or a shutdown,
// goes on. It does not return before the handler does. Use it where something is
// left half done if the call does not come back.
func Call(write func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		write()
	}()
	<-done
}

// Stopped writes that what has stopped, through Call: at info when its stop
// returned no error, at warn when it did. The error is not written: the server
// reports it once, where it collects them.
func Stopped(logger *slog.Logger, what string, err error) {
	Call(func() {
		if err != nil {
			logger.Warn(what + " shut down with an error")
			return
		}
		logger.Info(what + " shut down")
	})
}
