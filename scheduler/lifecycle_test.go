package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLockTimeoutSkipsRunAndLaterTickRuns(t *testing.T) {
	const interval = time.Second
	const lockTimeout = 20 * time.Millisecond
	const jobLockID int64 = 11
	const expectedLockCalls int32 = 2
	clock := clockwork.NewFakeClockAt(time.Now())
	var log logBuffer
	locker := &timeoutThenSuccessLocker{
		firstDone: make(chan struct{}),
	}
	s := testScheduler(t, slog.New(slog.NewTextHandler(&log, nil)), WithLocker(locker), WithLockTimeout(lockTimeout), WithClock(clock))
	ran := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{
		Name:       "lock-timeout",
		Schedule:   Every(interval),
		RunOnStart: true,
		LockID:     jobLockID,
		Fn: func(context.Context) (any, error) {
			ran <- struct{}{}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))
	receive(t, locker.firstDone)
	firstCompleted := waitForLastCompletedRunAfter(t, s, time.Time{})
	next := nextRun(t, s)
	clock.Advance(next.Sub(clock.Now()))
	receive(t, ran)
	waitForLastCompletedRunAfter(t, s, firstCompleted)
	require.Equal(t, expectedLockCalls, locker.calls.Load())
	assert.Contains(t, log.String(), "job lock acquisition failed")
	assert.Contains(t, log.String(), context.DeadlineExceeded.Error())
}

type timeoutThenSuccessLocker struct {
	calls     atomic.Int32
	firstDone chan struct{}
}

func (*timeoutThenSuccessLocker) RegisterLock(string, int64) error { return nil }

func (l *timeoutThenSuccessLocker) Lock(ctx context.Context, _ string) (gocron.Lock, error) {
	call := l.calls.Add(1)
	if call == 1 {
		<-ctx.Done()
		close(l.firstDone)
		return nil, ctx.Err()
	}
	return &noOpLock{}, nil
}

func TestRunContextCancellationClosesAdmission(t *testing.T) {
	const interval = time.Second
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
	waitForLastCompletedRunAfter(t, s, time.Time{})
	assert.Zero(t, runs.Load())
	assert.Zero(t, audit.starts.Load())
}

func TestRunCancellationDuringAuditStartFinishesWithoutRunningCallback(t *testing.T) {
	const interval = time.Second
	clock := clockwork.NewFakeClockAt(time.Now())
	audit := &pendingStartAudit{
		started:  make(chan struct{}, 1),
		finishes: make(chan auditedResult, 1),
	}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testLogger(), WithClock(clock), WithAuditLogger(audit), WithMetrics(registry))
	var callbackRan atomic.Bool
	require.NoError(t, s.AddJob(Job{
		Name:       "pending-audit",
		Schedule:   Every(interval),
		RunOnStart: true,
		Fn: func(context.Context) (any, error) {
			callbackRan.Store(true)
			return nil, nil
		},
	}))

	runCtx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- s.Run(runCtx) }()
	waitForStarted(t, s)
	receive(t, audit.started)
	cancel()
	require.NoError(t, receive(t, runDone))

	finished := receive(t, audit.finishes)
	assert.Equal(t, RunStatusError, finished.status)
	require.EqualError(t, finished.err, context.Canceled.Error())
	assert.False(t, callbackRan.Load())
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Empty(t, families, "canceled pending run must not create metric samples")
	require.NoError(t, s.Shutdown(context.Background()))
}

type pendingStartAudit struct {
	started  chan struct{}
	finishes chan auditedResult
}

func (a *pendingStartAudit) LogStart(ctx context.Context, _ string, _ time.Time) (int64, error) {
	a.started <- struct{}{}
	<-ctx.Done()
	return 1, nil
}

func (a *pendingStartAudit) LogFinish(_ context.Context, _ int64, status RunStatus, _ int64, message string, _ any) error {
	var err error
	if message != "" {
		err = errors.New(message)
	}
	a.finishes <- auditedResult{status: status, err: err}
	return nil
}

func TestCallbackErrorLoggerPanicDoesNotInterruptCompletion(t *testing.T) {
	const interval = time.Second
	const lockID int64 = 1240
	clock := clockwork.NewFakeClockAt(time.Now())
	var errorLogCalls atomic.Int32
	logger := slog.New(&panicOnErrorHandler{
		Handler: slog.NewTextHandler(io.Discard, nil),
		calls:   &errorLogCalls,
	})
	locker := &memoryLocker{
		attempts:  make(chan struct{}, 4),
		contended: make(chan struct{}, 4),
		unlocked:  make(chan struct{}, 4),
	}
	audit := &resultAudit{finishes: make(chan auditedResult, 4)}
	s := testScheduler(t, logger, WithClock(clock), WithLocker(locker), WithAuditLogger(audit))
	var calls atomic.Int32
	secondRun := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{
		Name:       "logger-panic",
		Schedule:   Every(interval),
		RunOnStart: true,
		LockID:     lockID,
		Fn: func(context.Context) (any, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("first callback failed")
			}
			secondRun <- struct{}{}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))

	firstFinish := receive(t, audit.finishes)
	assert.Equal(t, RunStatusError, firstFinish.status)
	require.EqualError(t, firstFinish.err, "first callback failed")
	receive(t, locker.unlocked)
	assert.EqualValues(t, 1, errorLogCalls.Load())
	firstCompleted := waitForLastCompletedRunAfter(t, s, time.Time{})
	next := nextRun(t, s)
	clock.Advance(next.Sub(clock.Now()))
	receive(t, secondRun)
	waitForLastCompletedRunAfter(t, s, firstCompleted)
	secondFinish := receive(t, audit.finishes)
	assert.Equal(t, RunStatusSuccess, secondFinish.status)
	require.NoError(t, s.Shutdown(context.Background()))
}

type panicOnErrorHandler struct {
	slog.Handler
	calls *atomic.Int32
}

func (h *panicOnErrorHandler) Handle(ctx context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler fixes the signature.
	if record.Level >= slog.LevelError {
		h.calls.Add(1)
		panic("error handler panic")
	}
	return h.Handler.Handle(ctx, record)
}

func (h *panicOnErrorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &panicOnErrorHandler{Handler: h.Handler.WithAttrs(attrs), calls: h.calls}
}

func (h *panicOnErrorHandler) WithGroup(name string) slog.Handler {
	return &panicOnErrorHandler{Handler: h.Handler.WithGroup(name), calls: h.calls}
}

func TestUnlockReceivesLiveBoundedContextAfterShutdown(t *testing.T) {
	const jobLockID int64 = 12
	locker := &contextCheckingUnlockLocker{unlocked: make(chan error, 1)}
	s := testScheduler(t, testLogger(), WithLocker(locker))
	started := make(chan struct{})
	require.NoError(t, s.AddJob(Job{
		Name:       "shutdown-unlock",
		Schedule:   Every(time.Hour),
		RunOnStart: true,
		LockID:     jobLockID,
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
	var err error
	deadline, hasDeadline := ctx.Deadline()
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case !hasDeadline:
		err = errors.New("unlock context has no deadline")
	case time.Until(deadline) > unlockTimeout:
		err = errors.New("unlock context deadline exceeds budget")
	}
	l.unlocked <- err
	return err
}

func TestGoexitDoesNotStopLaterJobOrLeakItsLock(t *testing.T) {
	const interval = time.Second
	const jobLockID int64 = 13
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
		LockID:     jobLockID,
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
	require.EqualError(t, firstResult.err, "job exited without returning")
	receive(t, secondRun)
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Contains(t, log.String(), "job exited without returning")
}

func TestNewAndAddJobDoNotStartGoroutines(t *testing.T) {
	const allowedGoroutineDelta = 1
	const settleDelay = 100 * time.Millisecond
	runtime.GC()
	before := runtime.NumGoroutine()
	s, err := New(testLogger())
	require.NoError(t, err)
	require.NoError(t, s.AddJob(Job{Name: "queued", Schedule: Every(time.Hour), Fn: noOp}))
	assert.Nil(t, s.inner)

	time.Sleep(settleDelay)
	runtime.GC()
	after := runtime.NumGoroutine()
	assert.LessOrEqual(t, after, before+allowedGoroutineDelta, "New and AddJob should not leave a scheduler goroutine")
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
	replacement := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "scheduler",
		Name:      "job_duration_seconds",
		Help:      "Job execution duration in seconds.",
	}, []string{"job"})
	require.NoError(t, registry.Register(replacement), "partial scheduler collector descriptor should be available again")
}

func TestRunDurationExcludesSlowAuditCalls(t *testing.T) {
	const auditDelay = 80 * time.Millisecond
	const callbackDelay = 35 * time.Millisecond
	const histogramTolerance = 0.002
	const durationMsTolerance = 2
	audit := &slowTimingAudit{delay: auditDelay}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testLogger(), WithAuditLogger(audit), WithMetrics(registry))
	require.NoError(t, s.PreRun(context.Background()))
	var callbackDuration time.Duration
	totalStart := time.Now()
	s.runJob(context.Background(), Job{Name: "timed", Fn: func(context.Context) (any, error) {
		started := time.Now()
		time.Sleep(callbackDelay)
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
	assert.InDelta(t, float64(callbackDuration.Milliseconds()), float64(audit.durationMs), durationMsTolerance)
	assert.InDelta(t, float64(audit.durationMs)/float64(time.Second/time.Millisecond), histogramSum, histogramTolerance)
	assert.Greater(t, totalDuration, callbackDuration+auditDelay+auditDelay)
	assert.Less(t, histogramSum, totalDuration.Seconds()/2)
}

func TestSchedulersShareDistributedLockerAcrossCallbackOutcomes(t *testing.T) {
	const interval = time.Second
	const jobLockID int64 = 100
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
				LockID:     jobLockID,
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
				LockID:   jobLockID,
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
			firstCompletion := waitForLastCompletedRunAfter(t, s2, time.Time{})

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
				require.NoError(t, result)
			case "cancel":
				require.ErrorIs(t, result, context.Canceled)
			case "panic":
				require.EqualError(t, result, "panic requested")
			}

			next := waitForNextRunAfter(t, s2, firstNext)
			clock2.Advance(next.Sub(clock2.Now()))
			receive(t, secondRan)
			waitForLastCompletedRunAfter(t, s2, firstCompletion)
			require.NoError(t, s2.Shutdown(context.Background()))
		})
	}
}

func TestLockTimeoutDefault(t *testing.T) {
	s, err := New(testLogger())
	require.NoError(t, err)
	assert.Equal(t, defaultLockTimeout, s.lockTimeout)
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
	unlocked  chan struct{}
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
		if l.locker.unlocked != nil {
			select {
			case l.locker.unlocked <- struct{}{}:
			default:
			}
		}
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
		if next.After(previous) { // it is zero for a moment while the job is rescheduled
			return next
		}
		select {
		case <-deadline:
			t.Fatalf("job next run did not move past %v", previous)
		case <-time.After(time.Millisecond):
		}
	}
}

func waitForLastCompletedRunAfter(t *testing.T, s *Scheduler, previous time.Time) time.Time {
	t.Helper()
	deadline := time.After(testWait)
	for {
		jobs := s.inner.Jobs()
		require.Len(t, jobs, 1)
		completed, err := jobs[0].LastRunCompletedAt()
		require.NoError(t, err)
		if !completed.IsZero() && completed.After(previous) {
			return completed
		}
		select {
		case <-deadline:
			t.Fatalf("job did not complete a run after %v", previous)
		case <-time.After(time.Millisecond):
		}
	}
}

// A preparation that fails over a lock leaves no metrics behind, and the next one
// registers the same jobs from the start.
func TestPreRunAfterAFailedLockRegistrationStartsOver(t *testing.T) {
	refused := errors.New("lock store is down")
	locker := &flakyLocker{fail: refused}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testLogger(), WithLocker(locker), WithMetrics(registry))
	require.NoError(t, s.AddJob(Job{Name: "queued", Schedule: Every(time.Hour), LockID: 1, Fn: noOp}))

	require.ErrorIs(t, s.PreRun(context.Background()), refused)
	assert.Nil(t, s.inner)
	// Another owner of the same registry finds the names free
	other := testScheduler(t, testLogger(), WithMetrics(registry))
	require.NoError(t, other.PreRun(context.Background()))
	require.NoError(t, other.Shutdown(context.Background()))

	locker.fail = nil
	require.NoError(t, s.PreRun(context.Background()))
	assert.Len(t, s.inner.Jobs(), 1)
	assert.EqualValues(t, 1, locker.registrations.Load())
}

// countingLock counts its releases.
type countingLock struct{ released atomic.Int32 }

func (l *countingLock) Unlock(context.Context) error {
	l.released.Add(1)
	return nil
}

type lockerFunc func(context.Context) (gocron.Lock, error)

func (lockerFunc) RegisterLock(string, int64) error { return nil }

func (f lockerFunc) Lock(ctx context.Context, _ string) (gocron.Lock, error) { return f(ctx) }

// A Locker that hands out a lock together with a refusal, or too late, must not
// keep it: the job does not run and the lock is released, once.
func TestLockThatComesWithARefusalIsReleased(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  func(context.Context) error
	}{
		{"held elsewhere", func(context.Context) error { return ErrLocked }},
		{"store error", func(context.Context) error { return errors.New("store error") }},
		{"after the lock timeout", func(ctx context.Context) error { <-ctx.Done(); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lock := &countingLock{}
				audit := &countingAudit{}
				s := testScheduler(t, testLogger(), WithAuditLogger(audit), WithLocker(lockerFunc(func(ctx context.Context) (gocron.Lock, error) {
					return lock, tc.err(ctx)
				})))
				ran := false
				s.runJob(context.Background(), Job{Name: "job", Fn: func(context.Context) (any, error) {
					ran = true
					return nil, nil
				}})

				assert.False(t, ran)
				assert.EqualValues(t, 1, lock.released.Load())
				assert.Zero(t, audit.starts.Load())
			})
		})
	}
}

// A locker that reports neither a lock nor an error has not locked anything.
func TestNilLockSkipsTheRun(t *testing.T) {
	logs := &logBuffer{}
	s := testScheduler(t, slog.New(slog.NewTextHandler(logs, nil)), WithLocker(lockerFunc(func(context.Context) (gocron.Lock, error) {
		return nil, nil
	})))
	ran := false
	s.runJob(context.Background(), Job{Name: "job", Fn: func(context.Context) (any, error) {
		ran = true
		return nil, nil
	}})

	assert.False(t, ran)
	assert.Contains(t, logs.String(), "locker returned a nil lock")
}

// A stop that arrives while the lock is being taken wins: the job does not start,
// nothing is audited and the lock is given back.
func TestStopDuringLockSkipsTheRun(t *testing.T) {
	lock := &countingLock{}
	audit := &countingAudit{}
	var s *Scheduler
	s = testScheduler(t, testLogger(), WithAuditLogger(audit), WithLocker(lockerFunc(func(context.Context) (gocron.Lock, error) {
		assert.NoError(t, s.Shutdown(context.Background()))
		return lock, nil
	})))
	ran := false
	s.runJob(context.Background(), Job{Name: "job", Fn: func(context.Context) (any, error) {
		ran = true
		return nil, nil
	}})

	assert.False(t, ran)
	assert.EqualValues(t, 1, lock.released.Load())
	assert.Zero(t, audit.starts.Load())
}
