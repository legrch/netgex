package safelog

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// broken is a handler that panics on every call.
type broken struct{}

func (broken) Enabled(context.Context, slog.Level) bool { panic("Enabled") }

func (broken) Handle(context.Context, slog.Record) error { panic("Handle") }
func (broken) WithAttrs([]slog.Attr) slog.Handler        { panic("WithAttrs") }
func (broken) WithGroup(string) slog.Handler             { panic("WithGroup") }

func TestNew_SurvivesAHandlerThatPanics(t *testing.T) {
	logger := New(slog.New(broken{}))

	assert.NotPanics(t, func() {
		logger.Info("a line", "key", "value")
		logger.With("key", "value").WithGroup("group").Error("another")
	})
}

func TestNew_PassesWhatTheHandlerAcceptsAndIsIdempotent(t *testing.T) {
	var out bytes.Buffer
	logger := New(slog.New(slog.NewTextHandler(&out, nil)))

	logger.With("a", 1).Info("written")

	assert.Contains(t, out.String(), "msg=written")
	assert.Contains(t, out.String(), "a=1")
	assert.Same(t, logger, New(logger))
	assert.Nil(t, New(nil))
}
