package scheduler

import (
	"log/slog"

	"github.com/go-co-op/gocron/v2"
)

type slogAdapter struct {
	l *slog.Logger
}

func newSlogAdapter(l *slog.Logger) gocron.Logger {
	return &slogAdapter{l: l.With(slog.String("component", "gocron"))}
}

func (a *slogAdapter) Debug(msg string, args ...any) { a.l.Debug(msg, args...) }
func (a *slogAdapter) Error(msg string, args ...any) { a.l.Error(msg, args...) }
func (a *slogAdapter) Info(msg string, args ...any)  { a.l.Info(msg, args...) }
func (a *slogAdapter) Warn(msg string, args ...any)  { a.l.Warn(msg, args...) }
