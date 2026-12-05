// Package safelog makes a logger that survives its own handler.
package safelog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
)

// New returns a logger whose handler cannot panic: the handler of the application
// is code of the application, and it is called from the lifecycle of the server, at
// the start, at a rollback after a failed start, and from goroutines of its own
// during a shutdown, where a panic would end the process, or end a rollback half way
// and leave listeners bound. A record whose handler panics is dropped; the first one
// is said to be, once per process, on standard error, and nothing more is written
// about the others: writing about each to another output would bring that output's
// failures in.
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

// notice is where the first dropped record is told of, and noticed that it was.
// The variables are set by the test of this package only.
var (
	noticeOut  io.Writer = os.Stderr
	noticeOnce           = new(sync.Once)
)

// dropped tells, once, that a record was lost to a handler that panicked.
func dropped(failure any) {
	noticeOnce.Do(func() {
		defer func() { _ = recover() }()
		_, _ = fmt.Fprintf(noticeOut, "netgex: a log handler panicked (%v); the records it fails on are dropped\n", failure)
	})
}

// handler wraps the handler of the application. Each method tells a panic from a
// call that returned by a flag, not by the value of recover(): panic(nil) under
// GODEBUG=panicnil=1 is recovered as nil, and runtime.Goexit as well.
type handler struct{ inner slog.Handler }

func (h handler) Enabled(ctx context.Context, level slog.Level) (enabled bool) {
	completed := false
	defer func() {
		if !completed {
			dropped(recover())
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
			dropped(recover())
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
			dropped(recover())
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
			dropped(recover())
			derived = h
		}
	}()
	derived = handler{h.inner.WithGroup(name)}
	completed = true
	return derived
}
