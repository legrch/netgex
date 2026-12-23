package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShutdownDoesNotWaitForPreparation(t *testing.T) {
	const shortWait = 10 * time.Millisecond
	const lockID int64 = 1
	for _, tc := range []struct {
		name    string
		prepare func(*Scheduler) error
	}{
		{"PreRun", func(s *Scheduler) error { return s.PreRun(context.Background()) }},
		{"Run", func(s *Scheduler) error { return s.Run(context.Background()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locker := &blockingRegisterLocker{entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(locker.release) })
			s := testScheduler(t, testLogger(), WithLocker(locker))
			t.Cleanup(release)
			var runs atomic.Int32
			require.NoError(t, s.AddJob(Job{
				Name:       "blocked",
				Schedule:   Every(time.Hour),
				RunOnStart: true,
				LockID:     lockID,
				Fn: func(context.Context) (any, error) {
					runs.Add(1)
					return nil, nil
				},
			}))
			prepared := make(chan error, 1)
			go func() { prepared <- tc.prepare(s) }()
			receive(t, locker.entered)

			ctx, cancel := context.WithTimeout(context.Background(), shortWait)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- s.Shutdown(ctx) }()
			require.ErrorIs(t, receive(t, stopped), context.DeadlineExceeded)

			release()
			require.NoError(t, receive(t, prepared))
			require.NoError(t, s.Shutdown(context.Background()))
			require.NoError(t, s.Run(context.Background()))
			assert.Zero(t, runs.Load())
		})
	}
}

type blockingRegisterLocker struct {
	entered chan struct{}
	release chan struct{}
}

func (l *blockingRegisterLocker) RegisterLock(string, int64) error {
	close(l.entered)
	<-l.release
	return nil
}

func (*blockingRegisterLocker) Lock(context.Context, string) (gocron.Lock, error) {
	return &noOpLock{}, nil
}

func TestPanickingLogHandlerDoesNotStopRuns(t *testing.T) {
	const lockID int64 = 1
	const interval = 10 * time.Millisecond
	handler := &alwaysPanicHandler{}
	s := testScheduler(t, slog.New(handler), WithLocker(failingUnlockLocker{}), WithAuditLogger(&failingAudit{}))
	ran := make(chan struct{})
	require.NoError(t, s.AddJob(Job{
		Name:       "log-panic",
		Schedule:   Every(interval),
		RunOnStart: true,
		LockID:     lockID,
		Fn: func(ctx context.Context) (any, error) {
			select {
			case ran <- struct{}{}:
			case <-ctx.Done():
			}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))
	// The first run fails to start its audit record, the second to finish it.
	const runs = 3
	for range runs {
		receive(t, ran)
	}
	require.NoError(t, s.Shutdown(context.Background()))
	for _, message := range []string{"audit log start failed", "audit log finish failed", "job lock release failed"} {
		_, logged := handler.messages.Load(message)
		assert.True(t, logged, "%q did not reach the handler", message)
	}
}

type alwaysPanicHandler struct{ messages sync.Map }

func (*alwaysPanicHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *alwaysPanicHandler) Handle(_ context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler fixes the signature.
	h.messages.Store(record.Message, true)
	panic("log handler panic")
}

func (h *alwaysPanicHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *alwaysPanicHandler) WithGroup(string) slog.Handler { return h }

type failingUnlockLocker struct{}

func (failingUnlockLocker) RegisterLock(string, int64) error { return nil }

func (failingUnlockLocker) Lock(context.Context, string) (gocron.Lock, error) {
	return failingUnlock{}, nil
}

type failingUnlock struct{}

func (failingUnlock) Unlock(context.Context) error { return errors.New("unlock failed") }

type failingAudit struct{ starts atomic.Int32 }

func (a *failingAudit) LogStart(context.Context, string, time.Time) (int64, error) {
	if a.starts.Add(1) == 1 {
		return 0, errors.New("start failed")
	}
	return 1, nil
}

func (*failingAudit) LogFinish(context.Context, int64, RunStatus, int64, string, any) error {
	return errors.New("finish failed")
}
