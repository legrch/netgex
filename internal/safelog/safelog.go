// Package safelog makes a logger that survives its own handler.
package safelog

import (
	"context"
	"log/slog"
)

// New returns a logger whose handler cannot panic: the handler of the application
// is code of the application, and it is called from the lifecycle of the server, at
// the start, at a rollback after a failed start, and from goroutines of its own
// during a shutdown, where a panic would end the process, or end a rollback half way
// and leave listeners bound. A record whose handler panics is dropped, without a
// word: writing about it somewhere else would bring that output's failures in.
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

// handler wraps the handler of the application.
type handler struct{ inner slog.Handler }

func (h handler) Enabled(ctx context.Context, level slog.Level) (enabled bool) {
	defer func() {
		if recover() != nil {
			enabled = false
		}
	}()
	return h.inner.Enabled(ctx, level)
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h handler) Handle(ctx context.Context, record slog.Record) (err error) {
	defer func() {
		if recover() != nil {
			err = nil
		}
	}()
	return h.inner.Handle(ctx, record)
}

func (h handler) WithAttrs(attrs []slog.Attr) (derived slog.Handler) {
	defer func() {
		if recover() != nil {
			derived = h
		}
	}()
	return handler{h.inner.WithAttrs(attrs)}
}

func (h handler) WithGroup(name string) (derived slog.Handler) {
	defer func() {
		if recover() != nil {
			derived = h
		}
	}()
	return handler{h.inner.WithGroup(name)}
}
