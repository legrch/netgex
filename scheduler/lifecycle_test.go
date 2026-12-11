package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLockTimeoutSkipsRunAndLaterTickRuns(t *testing.T) {
	const interval = 50 * time.Millisecond
	var log logBuffer
	locker := &timeoutThenSuccessLocker{
		attempts:  make(chan int32, 2),
		firstDone: make(chan struct{}),
	}
	s := testScheduler(t, slog.New(slog.NewTextHandler(&log, nil)), WithLocker(locker), WithLockTimeout(20*time.Millisecond))
	ran := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{
		Name:       "lock-timeout",
		Schedule:   Every(interval),
		RunOnStart: true,
		LockID:     11,
		Fn: func(context.Context) (any, error) {
			ran <- struct{}{}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))
	receive(t, locker.firstDone)
	receive(t, ran)
	require.EqualValues(t, 2, locker.calls.Load())
	assert.Contains(t, log.String(), "job lock acquisition failed")
	assert.Contains(t, log.String(), context.DeadlineExceeded.Error())
}

type timeoutThenSuccessLocker struct {
	calls     atomic.Int32
	attempts  chan int32
	firstDone chan struct{}
}

func (*timeoutThenSuccessLocker) RegisterLock(string, int64) error { return nil }

func (l *timeoutThenSuccessLocker) Lock(ctx context.Context, _ string) (gocron.Lock, error) {
	call := l.calls.Add(1)
	l.attempts <- call
	if call == 1 {
		<-ctx.Done()
		close(l.firstDone)
		return nil, ctx.Err()
	}
	return &noOpLock{}, nil
}

func TestRunContextCancellationClosesAdmission(t *testing.T) {
	const interval = 20 * time.Millisecond
	clock := clockwork.NewFakeClockAt(time.Now())
	audit := &countingAudit{}
	s := testScheduler(t, testLogger(), WithClock(clock), WithAuditLogger(audit))
	var runs atomic.Int32
	require.NoError(t, s.AddJob(Job{
		Name:     "after-stop",
		Schedule: Every(interval),
		Fn: func(context.Context) (any, error) {
			runs.Add(1)
			return nil, nil
		},
	}))

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(runCtx) }()
	waitForStarted(t, s)
	next := nextRun(t, s)
	cancel()
	require.NoError(t, receive(t, runDone))

	clock.Advance(next.Sub(clock.Now()))
	time.Sleep(3 * interval)
	assert.Zero(t, runs.Load())
	assert.Zero(t, audit.starts.Load())
}

func TestUnlockReceivesLiveBoundedContextAfterShutdown(t *testing.T) {
	locker := &contextCheckingUnlockLocker{unlocked: make(chan error, 1)}
	s := testScheduler(t, testLogger(), WithLocker(locker))
	started := make(chan struct{})
	require.NoError(t, s.AddJob(Job{
		Name:       "shutdown-unlock",
		Schedule:   Every(time.Hour),
		RunOnStart: true,
		LockID:     12,
		Fn: func(ctx context.Context) (any, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}))
	require.NoError(t, s.start(context.Background()))
	receive(t, started)

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
	assert.NoError(t, receive(t, locker.unlocked))
}

type contextCheckingUnlockLocker struct {
	unlocked chan error
}

func (*contextCheckingUnlockLocker) RegisterLock(string, int64) error { return nil }

func (l *contextCheckingUnlockLocker) Lock(context.Context, string) (gocron.Lock, error) {
	return contextCheckingLock{unlocked: l.unlocked}, nil
}

type contextCheckingLock struct {
	unlocked chan error
}

func (l contextCheckingLock) Unlock(ctx context.Context) error {
	err := ctx.Err()
	l.unlocked <- err
	return err
}

func TestGoexitDoesNotStopLaterJobOrLeakItsLock(t *testing.T) {
	const interval = 15 * time.Millisecond
	var log logBuffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	audit := &resultAudit{finishes: make(chan auditedResult, 4)}
	locker := &memoryLocker{
		attempts:  make(chan struct{}, 4),
		contended: make(chan struct{}, 4),
	}
	s := testScheduler(t, logger, WithLocker(locker), WithAuditLogger(audit))
	var calls atomic.Int32
	secondRun := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{
		Name:       "goexit",
		Schedule:   Every(interval),
		RunOnStart: true,
		LockID:     13,
		Fn: func(context.Context) (any, error) {
			switch calls.Add(1) {
			case 1:
				runtime.Goexit()
			default:
				secondRun <- struct{}{}
				return nil, nil
			}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))
	firstResult := receive(t, audit.finishes)
	assert.Equal(t, RunStatusError, firstResult.status)
	assert.EqualError(t, firstResult.err, "job exited without returning")
	receive(t, secondRun)
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Contains(t, log.String(), "job exited without returning")
}

func TestNewAndAddJobDoNotStartGoroutines(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()
	s, err := New(testLogger())
	require.NoError(t, err)
	require.NoError(t, s.AddJob(Job{Name: "queued", Schedule: Every(time.Hour), Fn: noOp}))
	assert.Nil(t, s.inner)

	time.Sleep(100 * time.Millisecond)
	runtime.GC()
	after := runtime.NumGoroutine()
	assert.LessOrEqual(t, after, before+1, "New and AddJob should not leave a scheduler goroutine")
}

func TestPreparationFailureCleansUpCreatedResources(t *testing.T) {
	registry := prometheus.NewRegistry()
	existingRuns := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "scheduler",
		Name:      "job_runs_total",
		Help:      "Total number of job executions by status.",
	}, []string{"job", "status"})
	require.NoError(t, registry.Register(existingRuns))
	s := testScheduler(t, testLogger(), WithMetrics(registry))
	require.NoError(t, s.AddJob(Job{Name: "queued", Schedule: Every(time.Hour), Fn: noOp}))

	require.ErrorContains(t, s.PreRun(context.Background()), "register scheduler metrics")
	assert.Nil(t, s.inner)
	assert.Nil(t, s.metrics)
	families, err := registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		assert.NotEqual(t, "scheduler_job_duration_seconds", family.GetName(), "partial scheduler metrics should be unregistered")
	}
}

func TestRunDurationExcludesSlowAuditCalls(t *testing.T) {
	const auditDelay = 80 * time.Millisecond
	audit := &slowTimingAudit{delay: auditDelay}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testLogger(), WithAuditLogger(audit), WithMetrics(registry))
	require.NoError(t, s.PreRun(context.Background()))
	var callbackDuration time.Duration
	totalStart := time.Now()
	s.runJob(context.Background(), Job{Name: "timed", Fn: func(context.Context) (any, error) {
		started := time.Now()
		time.Sleep(35 * time.Millisecond)
		callbackDuration = time.Since(started)
		return nil, nil
	}})
	totalDuration := time.Since(totalStart)

	families, err := registry.Gather()
	require.NoError(t, err)
	var histogramSum float64
	for _, family := range families {
		if family.GetName() == "scheduler_job_duration_seconds" {
			require.Len(t, family.GetMetric(), 1)
			histogramSum = family.GetMetric()[0].GetHistogram().GetSampleSum()
		}
	}
	require.NotZero(t, histogramSum)
	assert.InDelta(t, float64(callbackDuration.Milliseconds()), float64(audit.durationMs), 2)
	assert.InDelta(t, float64(audit.durationMs)/float64(time.Second/time.Millisecond), histogramSum, 0.002)
	assert.Greater(t, totalDuration, callbackDuration+auditDelay+auditDelay)
	assert.Less(t, histogramSum, totalDuration.Seconds()/2)
}

func TestSchedulersShareDistributedLockerAcrossCallbackOutcomes(t *testing.T) {
	const interval = 40 * time.Millisecond
	for _, outcome := range []string{"normal", "cancel", "panic"} {
		t.Run(outcome, func(t *testing.T) {
			shared := &memoryLocker{
				attempts:  make(chan struct{}, 8),
				contended: make(chan struct{}, 8),
			}
			clock1 := clockwork.NewFakeClockAt(time.Now())
			clock2 := clockwork.NewFakeClockAt(time.Now())
			s1 := testScheduler(t, testLogger(), WithLocker(shared), WithClock(clock1))
			s2 := testScheduler(t, testLogger(), WithLocker(shared), WithClock(clock2))
			started := make(chan struct{})
			finished := make(chan struct{})
			release := make(chan struct{})
			firstResult := make(chan error, 1)
			var firstCalls atomic.Int32
			secondRan := make(chan struct{}, 1)
			require.NoError(t, s1.AddJob(Job{
				Name:       "shared",
				Schedule:   Every(interval),
				RunOnStart: true,
				LockID:     100,
				Fn: func(ctx context.Context) (any, error) {
					if firstCalls.Add(1) != 1 {
						return nil, nil
					}
					defer close(finished)
					close(started)
					switch outcome {
					case "normal":
						<-release
						firstResult <- nil
						return nil, nil
					case "cancel":
						<-ctx.Done()
						firstResult <- ctx.Err()
						return nil, ctx.Err()
					default:
						<-release
						firstResult <- errors.New("panic requested")
						panic("panic requested")
					}
				},
			}))
			require.NoError(t, s2.AddJob(Job{
				Name:     "shared",
				Schedule: Every(interval),
				LockID:   100,
				Fn: func(context.Context) (any, error) {
					secondRan <- struct{}{}
					return nil, nil
				},
			}))

			require.NoError(t, s1.start(context.Background()))
			receive(t, started)
			receive(t, shared.attempts)
			require.NoError(t, s2.start(context.Background()))
			firstNext := nextRun(t, s2)
			clock2.Advance(firstNext.Sub(clock2.Now()))
			receive(t, shared.contended)

			if outcome == "cancel" {
				ctx, cancel := context.WithTimeout(context.Background(), testWait)
				require.NoError(t, s1.Shutdown(ctx))
				cancel()
			} else {
				close(release)
				receive(t, finished)
				require.NoError(t, s1.Shutdown(context.Background()))
			}
			result := receive(t, firstResult)
			switch outcome {
			case "normal":
				assert.NoError(t, result)
			case "cancel":
				assert.ErrorIs(t, result, context.Canceled)
			case "panic":
				assert.EqualError(t, result, "panic requested")
			}

			next := waitForNextRunAfter(t, s2, firstNext)
			clock2.Advance(next.Sub(clock2.Now()))
			receive(t, secondRan)
			require.NoError(t, s2.Shutdown(context.Background()))
		})
	}
}

func TestLockTimeoutDefault(t *testing.T) {
	s, err := New(testLogger())
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, s.lockTimeout)
}

type noOpLock struct{}

func (*noOpLock) Unlock(context.Context) error { return nil }

type countingAudit struct{ starts atomic.Int32 }

func (a *countingAudit) LogStart(context.Context, string, time.Time) (int64, error) {
	a.starts.Add(1)
	return 1, nil
}

func (*countingAudit) LogFinish(context.Context, int64, RunStatus, int64, string, any) error {
	return nil
}

type auditedResult struct {
	status RunStatus
	err    error
}

type resultAudit struct {
	finishes chan auditedResult
}

func (*resultAudit) LogStart(context.Context, string, time.Time) (int64, error) {
	return 1, nil
}

func (a *resultAudit) LogFinish(_ context.Context, _ int64, status RunStatus, _ int64, message string, _ any) error {
	var err error
	if message != "" {
		err = errors.New(message)
	}
	a.finishes <- auditedResult{status: status, err: err}
	return nil
}

type slowTimingAudit struct {
	delay      time.Duration
	durationMs int64
}

func (a *slowTimingAudit) LogStart(context.Context, string, time.Time) (int64, error) {
	time.Sleep(a.delay)
	return 1, nil
}

func (a *slowTimingAudit) LogFinish(_ context.Context, _ int64, _ RunStatus, durationMs int64, _ string, _ any) error {
	time.Sleep(a.delay)
	a.durationMs = durationMs
	return nil
}

type memoryLocker struct {
	mu        sync.Mutex
	held      bool
	attempts  chan struct{}
	contended chan struct{}
}

func (*memoryLocker) RegisterLock(string, int64) error { return nil }

func (l *memoryLocker) Lock(ctx context.Context, _ string) (gocron.Lock, error) {
	select {
	case l.attempts <- struct{}{}:
	default:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.held {
		l.mu.Unlock()
		select {
		case l.contended <- struct{}{}:
		default:
		}
		return nil, ErrLocked
	}
	l.held = true
	l.mu.Unlock()
	return &memoryHeldLock{locker: l}, nil
}

type memoryHeldLock struct {
	locker *memoryLocker
	once   sync.Once
}

func (l *memoryHeldLock) Unlock(context.Context) error {
	l.once.Do(func() {
		l.locker.mu.Lock()
		l.locker.held = false
		l.locker.mu.Unlock()
	})
	return nil
}

func waitForStarted(t *testing.T, s *Scheduler) {
	t.Helper()
	deadline := time.After(testWait)
	for {
		s.mu.Lock()
		started := s.started
		s.mu.Unlock()
		if started {
			return
		}
		select {
		case <-deadline:
			t.Fatal("scheduler did not start")
		case <-time.After(time.Millisecond):
		}
	}
}

func nextRun(t *testing.T, s *Scheduler) time.Time {
	t.Helper()
	jobs := s.inner.Jobs()
	require.Len(t, jobs, 1)
	next, err := jobs[0].NextRun()
	require.NoError(t, err)
	return next
}

func waitForNextRunAfter(t *testing.T, s *Scheduler, previous time.Time) time.Time {
	t.Helper()
	deadline := time.After(testWait)
	for {
		next := nextRun(t, s)
		if !next.Equal(previous) {
			return next
		}
		select {
		case <-deadline:
			t.Fatalf("job next run did not move past %v", previous)
		case <-time.After(time.Millisecond):
		}
	}
}
