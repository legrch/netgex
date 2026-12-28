package scheduler

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/legrch/netgex/internal/testkit"
)

// Under this setting recover returns nil for it, as it does for runtime.Goexit.
func TestPanicWithNilIsAPanic(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	s := testScheduler(t, testkit.QuietLogger())
	result, _ := s.invoke(t.Context(), Job{Name: "nil", Fn: func(context.Context) (any, error) { panic(nil) }})
	assert.Equal(t, RunStatusPanic, result.status)
	assert.EqualError(t, result.err, "panic: <nil>")
}

// onceReadable is an error whose text can be asked for once.
type onceReadable struct{ asked *int }

func (e onceReadable) Error() string {
	*e.asked++
	if *e.asked > 1 {
		runtime.Goexit()
	}
	return "boom"
}

// The text of a panic is taken once, so the log cannot spoil what the audit gets.
func TestAuditGetsThePanicThatTheLogCannotFormat(t *testing.T) {
	audit := &recordingAudit{}
	s := testScheduler(t, slog.New(slog.NewTextHandler(io.Discard, nil)), WithAuditLogger(audit))
	s.runJob(t.Context(), Job{Name: "once", Fn: func(context.Context) (any, error) { panic(onceReadable{new(int)}) }})
	assert.Equal(t, RunStatusPanic, audit.status)
	assert.Equal(t, "panic: boom", audit.message)
}
