package safe

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// broken is a handler that panics on every call.
type broken struct{}

func (broken) Enabled(context.Context, slog.Level) bool { panic("Enabled") }

func (broken) Handle(context.Context, slog.Record) error { panic("Handle") }
func (broken) WithAttrs([]slog.Attr) slog.Handler        { panic("WithAttrs") }
func (broken) WithGroup(string) slog.Handler             { panic("WithGroup") }

func TestNew_SurvivesAHandlerThatPanics(t *testing.T) {
	logger := Logger(slog.New(broken{}))

	assert.NotPanics(t, func() {
		logger.Info("a line", "key", "value")
		logger.With("key", "value").WithGroup("group").Error("another")
	})
}

func TestNew_PassesWhatTheHandlerAcceptsAndIsIdempotent(t *testing.T) {
	var out bytes.Buffer
	logger := Logger(slog.New(slog.NewTextHandler(&out, nil)))

	logger.With("a", 1).Info("written")

	assert.Contains(t, out.String(), "msg=written")
	assert.Contains(t, out.String(), "a=1")
	assert.Same(t, logger, Logger(logger))
	assert.Nil(t, Logger(nil))
}

// nilPanics panics with nil on every call. Under GODEBUG=panicnil=1 recover()
// reports that as no panic at all.
type nilPanics struct{}

func (nilPanics) Enabled(context.Context, slog.Level) bool { panic(nil) }

func (nilPanics) Handle(context.Context, slog.Record) error { panic(nil) }
func (nilPanics) WithAttrs([]slog.Attr) slog.Handler        { panic(nil) }
func (nilPanics) WithGroup(string) slog.Handler             { panic(nil) }

const nilChild = "NETGEX_SAFELOG_NIL_CHILD"

// A handler that panics with nil under panicnil=1 is a panic as well: no method
// returns a nil handler, or reports the record as written. It runs in a process of
// its own, with the setting.
func TestNew_SurvivesAHandlerThatPanicsWithNil(t *testing.T) {
	if os.Getenv(nilChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNew_SurvivesAHandlerThatPanicsWithNil$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), nilChild+"=1", "GODEBUG=panicnil=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestNew_SurvivesAHandlerThatPanicsWithNil ", "the child did not run the test")
		return
	}

	h := Logger(slog.New(nilPanics{})).Handler()
	ctx := context.Background()

	assert.False(t, h.Enabled(ctx, slog.LevelError))
	require.NoError(t, h.Handle(ctx, slog.NewRecord(time.Now(), slog.LevelError, "x", 0)))
	require.NotNil(t, h.WithAttrs([]slog.Attr{slog.Int("a", 1)}), "WithAttrs returned a nil handler")
	require.NotNil(t, h.WithGroup("g"), "WithGroup returned a nil handler")
	assert.NotPanics(t, func() { slog.New(h).With("a", 1).WithGroup("g").Error("x") })
}

// A dropped record is counted, and nothing is written about it anywhere, nor the
// value of the panic formatted: the handler panics with a value whose String method
// would be called by a formatter.
type tripwire struct{ formatted *atomic.Bool }

func (t tripwire) String() string { t.formatted.Store(true); return "tripwire" }

func TestNew_CountsDroppedRecordsAndWritesNothing(t *testing.T) {
	formatted := new(atomic.Bool)
	logger := Logger(slog.New(tripping{tripwire{formatted}}))
	before := Dropped()

	logger.Info("one")
	logger.With("a", 1).Info("two")

	assert.Equal(t, int64(3), Dropped()-before, "one for each Info, whose Enabled panics, and one for WithAttrs")
	assert.False(t, formatted.Load(), "the value of the panic was formatted")
}

// tripping panics with the value it was given on every call.
type tripping struct{ value any }

func (h tripping) Enabled(context.Context, slog.Level) bool  { panic(h.value) }
func (h tripping) Handle(context.Context, slog.Record) error { panic(h.value) }
func (h tripping) WithAttrs([]slog.Attr) slog.Handler        { panic(h.value) }
func (h tripping) WithGroup(string) slog.Handler             { panic(h.value) }

// Inner is the logger as the application's handler writes it, with what was added
// to the logger since, and it is not the wrapper.
func TestInner_IsTheApplicationsOwnLoggerWithItsAttributes(t *testing.T) {
	var out bytes.Buffer
	wrapped := Logger(slog.New(slog.NewTextHandler(&out, nil))).With("service", "svc").WithGroup("g")

	inner := Inner(wrapped)
	_, isWrapper := inner.Handler().(handler)
	assert.False(t, isWrapper, "Inner returned the wrapper")
	inner.Info("written", "k", "v")
	assert.Contains(t, out.String(), "service=svc")
	assert.Contains(t, out.String(), "g.k=v")

	plain := slog.New(slog.NewTextHandler(&out, nil))
	assert.Same(t, plain, Inner(plain))
	assert.Nil(t, Inner(nil))
}
