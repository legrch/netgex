package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
)

func TestNewServer(t *testing.T) {
	// Act
	s := NewServer()

	// Assert
	assert.NotNil(t, s)
	assert.NotNil(t, s.cfg)
	assert.Empty(t, s.processes)
}

func TestNewServer_WithOptions(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg := &config.Config{
		GRPCAddress: ":50051",
		HTTPAddress: ":8081",
	}
	// Use mockProcess from option_test.go
	mockProc := &mockProcess{}

	// Act
	s := NewServer(
		WithLogger(logger),
		WithConfig(cfg),
		WithProcesses(mockProc),
	)

	// Assert
	assert.Equal(t, logger, s.logger)
	assert.Equal(t, cfg, s.cfg)
	assert.Len(t, s.processes, 1)
	assert.Contains(t, s.processes, mockProc)
}

// lifecycle is a process that notes what the server did with it.
type lifecycle struct{ prepared, started, stopped atomic.Bool }

func (l *lifecycle) PreRun(context.Context) error { l.prepared.Store(true); return nil }
func (l *lifecycle) Shutdown(context.Context) error {
	l.stopped.Store(true)
	return nil
}

func (l *lifecycle) Run(ctx context.Context) error {
	l.started.Store(true)
	<-ctx.Done()
	return nil
}

// LOG_LEVEL takes the names of slog as people write them; anything else is info.
func TestParseLogLevel(t *testing.T) {
	for name, want := range map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"info":    slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"error":   slog.LevelError,
		"DEBUG":   slog.LevelDebug,
		" Error ": slog.LevelError,
		"warning": slog.LevelWarn,
		"WARNING": slog.LevelWarn,
		"info+2":  slog.LevelInfo + 2,
		"":        slog.LevelInfo,
		"verbose": slog.LevelInfo,
	} {
		assert.Equal(t, want, parseLogLevel(name), "%q", name)
	}
}

// A publication that does not return, by a panic or by runtime.Goexit, leaves every
// process prepared: they are stopped again before it goes on.
func TestServer_PublishThatDoesNotReturnStopsEveryPreparedProcess(t *testing.T) {
	for name, publish := range map[string]func(context.Context){
		"panic":  func(context.Context) { panic("publishing") },
		"Goexit": func(context.Context) { runtime.Goexit() },
	} {
		t.Run(name, func(t *testing.T) {
			worker := new(lifecycle)
			srv := NewServer(WithLogger(testkit.QuietLogger()), WithCloseTimeout(time.Second))

			result := make(chan any, 1)
			go func() {
				var panicked any
				defer func() { result <- panicked }()
				defer func() { panicked = recover() }()
				srv.publish(context.Background(), []Process{worker}, publish)
			}()
			recovered := testkit.Receive(t, result)

			if name == "panic" {
				assert.Equal(t, "publishing", recovered, "the panic did not go on")
			}
			assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
		})
	}
}

// logBuffer collects what a server logs from its several goroutines.
type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

func TestJoinErrors(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")
	assert.NoError(t, joinErrors(nil))
	assert.NoError(t, joinErrors([]error{nil, nil}))
	assert.Same(t, a, joinErrors([]error{nil, a}))
	joined := joinErrors([]error{a, nil, b})
	require.ErrorIs(t, joined, a)
	assert.ErrorIs(t, joined, b)
}

// After a stop that did not complete, the processes are not waited for as long as
// the close timeout: they are not going to return.
func TestServer_RunWaitAfterAnIncompleteStop(t *testing.T) {
	s := NewServer(WithLogger(testkit.QuietLogger()), WithCloseTimeout(30*time.Second))
	incomplete := fmt.Errorf("grpc: %w", ErrForcedStopIncomplete)

	assert.Equal(t, 30*time.Second, s.runWait(nil))
	assert.Equal(t, 30*time.Second, s.runWait([]error{errors.New("other")}))
	assert.Equal(t, forcedStopRunWait, s.runWait([]error{errors.New("other"), incomplete}))

	short := NewServer(WithLogger(testkit.QuietLogger()), WithCloseTimeout(100*time.Millisecond))
	assert.Equal(t, 100*time.Millisecond, short.runWait([]error{incomplete}))

	// And the wait is the one it is given
	var running sync.WaitGroup
	running.Add(1)
	t.Cleanup(running.Done)
	began := time.Now()
	s.collectRunErrors(&running, make(chan error), 50*time.Millisecond, make([]atomic.Bool, 1))
	assert.Less(t, time.Since(began), 5*time.Second)
}

// A dropped error is logged: at debug when it is the bare error of a stop, and
// at info when something wraps it.
func TestServer_DroppedErrorsAreLoggedByTheirKind(t *testing.T) {
	var logs logBuffer
	s := NewServer(WithLogger(logs.logger()))

	s.logDropped(1, context.Canceled)
	s.logDropped(2, http.ErrServerClosed)
	assert.Empty(t, logs.String(), "a routine end was logged above debug")

	s.logDropped(3, fmt.Errorf("worker: %w", context.Canceled))
	assert.Contains(t, logs.String(), "process ended by the stop")
	assert.Contains(t, logs.String(), "index=3")
}
