package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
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

	"github.com/legrch/netgex/internal/testkit"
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
	testkit.Receive(t, locker.firstDone)
	firstCompleted := waitForLastCompletedRunAfter(t, s, time.Time{})
	next := waitForNextRunAfter(t, s, clock.Now())
	clock.Advance(next.Sub(clock.Now()))
	testkit.Receive(t, ran)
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
	s := testScheduler(t, testkit.QuietLogger(), WithClock(clock), WithAuditLogger(audit))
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
	require.NoError(t, testkit.Receive(t, runDone))

	clock.Advance(next.Sub(clock.Now()))
	waitForLastCompletedRunAfter(t, s, time.Time{})
	assert.Zero(t, runs.Load())
	assert.Zero(t, audit.starts.Load())
}

// With WithRunContext a job sees the values of the context of Run and ends with it. Without the option
// it sees neither, and only Shutdown ends it.
func TestWithRunContext(t *testing.T) {
	type key struct{}
	for name, tt := range map[string]struct {
		opts     []Option
		value    any
		endsWith string
	}{
		"the end of Run":     {[]Option{WithRunContext()}, "value", "run"},
		"a shutdown":         {[]Option{WithRunContext()}, "value", "shutdown"},
		"a timeout":          {[]Option{WithRunContext()}, "value", "timeout"},
		"without the option": {nil, nil, "shutdown"},
	} {
		t.Run(name, func(t *testing.T) {
			s := testScheduler(t, slog.New(slog.DiscardHandler), tt.opts...)
			job := Job{Name: "context", Schedule: Every(time.Hour), RunOnStart: true}
			if tt.endsWith == "timeout" {
				job.Timeout = 20 * time.Millisecond
			}
			started, ended := make(chan any, 1), make(chan error, 1)
			job.Fn = func(ctx context.Context) (any, error) {
				started <- ctx.Value(key{})
				<-ctx.Done()
				ended <- ctx.Err()
				return nil, ctx.Err()
			}
			require.NoError(t, s.AddJob(job))
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "value"))
			defer cancel()
			running := make(chan error, 1)
			go func() { running <- s.Run(ctx) }()
			assert.Equal(t, tt.value, testkit.Receive(t, started))

			want := context.Canceled
			switch tt.endsWith {
			case "run":
				cancel()
			case "shutdown":
				go func() { _ = s.Shutdown(context.Background()) }()
			case "timeout":
				want = context.DeadlineExceeded
			}
			assert.Equal(t, want, testkit.Receive(t, ended))
			require.NoError(t, s.Shutdown(context.Background()))
			require.NoError(t, testkit.Receive(t, running))
		})
	}
}

// Without WithRunContext a running job goes on after the end of Run, until Shutdown.
func TestJobOutlivesRunByDefault(t *testing.T) {
	s := testScheduler(t, slog.New(slog.DiscardHandler))
	started, ended := make(chan context.Context, 1), make(chan error, 1)
	require.NoError(t, s.AddJob(Job{
		Name: "outlives", Schedule: Every(time.Hour), RunOnStart: true,
		Fn: func(ctx context.Context) (any, error) {
			started <- ctx
			<-ctx.Done()
			ended <- ctx.Err()
			return nil, nil
		},
	}))
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	running := make(chan error, 1)
	go func() { running <- s.Run(runCtx) }()
	jobCtx := testkit.Receive(t, started)
	cancel()
	require.NoError(t, testkit.Receive(t, running))
	require.NoError(t, jobCtx.Err(), "the job ended with Run")

	require.NoError(t, s.Shutdown(context.Background()))
	assert.Equal(t, context.Canceled, testkit.Receive(t, ended))
}

// With WithRunContext a job has the deadline of the context of Run, or that of its own timeout when it is earlier.
func TestWithRunContextInheritsTheDeadline(t *testing.T) {
	const runFor = time.Hour
	for name, tt := range map[string]struct {
		opts    []Option
		timeout time.Duration
		want    time.Duration // from the start; zero for no deadline
	}{
		"no timeout":         {[]Option{WithRunContext()}, 0, runFor},
		"a later timeout":    {[]Option{WithRunContext()}, 2 * runFor, runFor},
		"an earlier timeout": {[]Option{WithRunContext()}, runFor / 2, runFor / 2},
		"without the option": {nil, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := testScheduler(t, slog.New(slog.DiscardHandler), tt.opts...)
			deadlines := make(chan time.Time, 1)
			require.NoError(t, s.AddJob(Job{
				Name: "deadline", Schedule: Every(2 * runFor), RunOnStart: true, Timeout: tt.timeout,
				Fn: func(ctx context.Context) (any, error) {
					deadline, _ := ctx.Deadline()
					deadlines <- deadline
					return nil, nil
				},
			}))
			startedAt := time.Now()
			ctx, cancel := context.WithDeadline(context.Background(), startedAt.Add(runFor))
			defer cancel()
			require.NoError(t, s.start(ctx))
			got := testkit.Receive(t, deadlines)
			if tt.want == 0 {
				assert.Zero(t, got)
				return
			}
			assert.WithinDuration(t, startedAt.Add(tt.want), got, testWait)
		})
	}
}

type runKey struct{}

// A run that has begun is recorded after the end of Run: only the job gets the context of Run, with its values and its
// end, and neither the audit nor the lock does.
func TestWithRunContextStillRecordsTheRun(t *testing.T) {
	audit := &contextAudit{finished: make(chan error, 1)}
	locker := &contextLocker{unlocked: make(chan struct{})}
	s := testScheduler(t, slog.New(slog.DiscardHandler), WithRunContext(), WithAuditLogger(audit), WithLocker(locker))
	started := make(chan struct{})
	require.NoError(t, s.AddJob(Job{
		Name: "recorded", Schedule: Every(time.Hour), RunOnStart: true, LockID: 1,
		Fn: func(ctx context.Context) (any, error) {
			assert.Equal(t, "value", ctx.Value(runKey{}))
			close(started)
			<-ctx.Done()
			return nil, nil
		},
	}))
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), runKey{}, "value"))
	defer cancel()
	require.NoError(t, s.start(ctx))
	testkit.Receive(t, started)
	cancel()
	require.NoError(t, testkit.Receive(t, audit.finished), "the audit got a context that had ended")
	testkit.Receive(t, locker.unlocked)
	assert.Equal(t, []any{nil, nil}, audit.values, "the audit got the context of Run")
	assert.Equal(t, []any{nil, nil}, locker.values, "the lock got the context of Run")
}

// contextAudit keeps the value of the context of Run in each of its calls.
type contextAudit struct {
	values   []any
	finished chan error
}

func (a *contextAudit) LogStart(ctx context.Context, _ string, _ time.Time) (int64, error) {
	a.values = append(a.values, ctx.Value(runKey{}))
	return 1, nil
}

func (a *contextAudit) LogFinish(ctx context.Context, _ int64, _ RunStatus, _ int64, _ string, _ any) error {
	a.values = append(a.values, ctx.Value(runKey{}))
	a.finished <- ctx.Err()
	return nil
}

// contextLocker is a locker, and its lock, that keeps the same.
type contextLocker struct {
	values   []any
	unlocked chan struct{}
}

func (*contextLocker) RegisterLock(string, int64) error { return nil }

func (l *contextLocker) Lock(ctx context.Context, _ string) (gocron.Lock, error) {
	l.values = append(l.values, ctx.Value(runKey{}))
	return l, nil
}

func (l *contextLocker) Unlock(ctx context.Context) error {
	l.values = append(l.values, ctx.Value(runKey{}))
	close(l.unlocked)
	return nil
}

func TestRunCancellationDuringAuditStartFinishesWithoutRunningCallback(t *testing.T) {
	const interval = time.Second
	clock := clockwork.NewFakeClockAt(time.Now())
	audit := &pendingStartAudit{
		started:  make(chan struct{}, 1),
		finishes: make(chan auditedResult, 1),
	}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testkit.QuietLogger(), WithClock(clock), WithAuditLogger(audit), WithMetrics(registry))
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
	testkit.Receive(t, audit.started)
	cancel()
	require.NoError(t, testkit.Receive(t, runDone))

	finished := testkit.Receive(t, audit.finishes)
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

	firstFinish := testkit.Receive(t, audit.finishes)
	assert.Equal(t, RunStatusError, firstFinish.status)
	require.EqualError(t, firstFinish.err, "first callback failed")
	testkit.Receive(t, locker.unlocked)
	assert.EqualValues(t, 1, errorLogCalls.Load())
	firstCompleted := waitForLastCompletedRunAfter(t, s, time.Time{})
	next := waitForNextRunAfter(t, s, clock.Now())
	clock.Advance(next.Sub(clock.Now()))
	testkit.Receive(t, secondRun)
	waitForLastCompletedRunAfter(t, s, firstCompleted)
	secondFinish := testkit.Receive(t, audit.finishes)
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
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(locker))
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
	testkit.Receive(t, started)

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
	assert.NoError(t, testkit.Receive(t, locker.unlocked))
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
	firstResult := testkit.Receive(t, audit.finishes)
	assert.Equal(t, RunStatusError, firstResult.status)
	require.EqualError(t, firstResult.err, "job exited without returning")
	testkit.Receive(t, secondRun)
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Contains(t, log.String(), "job exited without returning")
}

func TestRunDurationExcludesSlowAuditCalls(t *testing.T) {
	const auditDelay = 80 * time.Millisecond
	const callbackDelay = 35 * time.Millisecond
	const histogramTolerance = 0.002
	const durationMsTolerance = 2
	audit := &slowTimingAudit{delay: auditDelay}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testkit.QuietLogger(), WithAuditLogger(audit), WithMetrics(registry))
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
			s1 := testScheduler(t, testkit.QuietLogger(), WithLocker(shared), WithClock(clock1))
			s2 := testScheduler(t, testkit.QuietLogger(), WithLocker(shared), WithClock(clock2))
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
			testkit.Receive(t, started)
			testkit.Receive(t, shared.attempts)
			require.NoError(t, s2.start(context.Background()))
			firstNext := nextRun(t, s2)
			clock2.Advance(firstNext.Sub(clock2.Now()))
			testkit.Receive(t, shared.contended)
			firstCompletion := waitForLastCompletedRunAfter(t, s2, time.Time{})

			if outcome == "cancel" {
				ctx, cancel := context.WithTimeout(context.Background(), testWait)
				require.NoError(t, s1.Shutdown(ctx))
				cancel()
			} else {
				close(release)
				testkit.Receive(t, finished)
				require.NoError(t, s1.Shutdown(context.Background()))
			}
			result := testkit.Receive(t, firstResult)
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
			testkit.Receive(t, secondRan)
			waitForLastCompletedRunAfter(t, s2, firstCompletion)
			require.NoError(t, s2.Shutdown(context.Background()))
		})
	}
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
				s := testScheduler(t, testkit.QuietLogger(), WithAuditLogger(audit),
					WithLocker(lockerFunc(func(ctx context.Context) (gocron.Lock, error) {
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
	s = testScheduler(t, testkit.QuietLogger(), WithAuditLogger(audit), WithLocker(lockerFunc(func(context.Context) (gocron.Lock, error) {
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

func TestSingletonSkips(t *testing.T) {
	const interval = time.Second
	s := testScheduler(t, testkit.QuietLogger())
	ran := make(chan int32, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var runs atomic.Int32

	require.NoError(t, s.AddJob(Job{
		Name:       "singleton",
		Schedule:   Every(interval),
		RunOnStart: true,
		Fn: func(ctx context.Context) (any, error) {
			count := runs.Add(1)
			select {
			case ran <- count:
			case <-ctx.Done():
			}
			if count == 1 {
				<-release
			}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))
	require.EqualValues(t, 1, testkit.Receive(t, ran))
	const overlappingTicks = 5
	select {
	case count := <-ran:
		t.Fatalf("job overlapped with run %d", count)
	case <-time.After(overlappingTicks * interval):
	}

	releaseOnce.Do(func() { close(release) })
	assert.EqualValues(t, 2, testkit.Receive(t, ran))
}

func TestTimeoutCancelsJob(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	errs := make(chan error, 1)
	const timeout = 15 * time.Millisecond
	require.NoError(t, s.AddJob(Job{
		Name:       "timeout",
		Schedule:   Every(time.Hour),
		RunOnStart: true,
		Timeout:    timeout,
		Fn: func(ctx context.Context) (any, error) {
			<-ctx.Done()
			errs <- ctx.Err()
			return nil, ctx.Err()
		},
	}))
	require.NoError(t, s.start(context.Background()))
	require.ErrorIs(t, testkit.Receive(t, errs), context.DeadlineExceeded)
}

func TestPanicDoesNotStopJob(t *testing.T) {
	var log logBuffer
	s := testScheduler(t, slog.New(slog.NewTextHandler(&log, nil)))
	ran := make(chan struct{}, 1)
	var runs atomic.Int32
	const interval = time.Second
	require.NoError(t, s.AddJob(Job{
		Name:       "panic-job",
		Schedule:   Every(interval),
		RunOnStart: true,
		Fn: func(context.Context) (any, error) {
			switch runs.Add(1) {
			case 1:
				panic("test panic")
			case 2:
				ran <- struct{}{}
			}
			return nil, nil
		},
	}))
	require.NoError(t, s.start(context.Background()))
	testkit.Receive(t, ran)
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Contains(t, log.String(), "job panicked")
	assert.Contains(t, log.String(), "job=panic-job")
	assert.NotContains(t, log.String(), "test panic")
}

// spread panics with a number that its caller handed over.
//
//go:noinline
func spread(secret uint64) { panic(secret) }

func TestLogCountsFailuresInARowAndQuotesNoPanic(t *testing.T) {
	const secret uint64 = 0xdecafbad
	var log logBuffer
	s := testScheduler(t, slog.New(slog.NewTextHandler(&log, nil)))
	run := func(fn JobFunc) { s.runJob(t.Context(), Job{Name: "job", Fn: fn}) }
	fault := func(context.Context) (any, error) {
		spread(secret)
		return nil, nil
	}

	run(fault)
	run(func(context.Context) (any, error) { return nil, errors.New("refused") })
	s.runJob(t.Context(), Job{Name: "other", Fn: fault})
	run(noOp)
	run(fault)

	said := strings.Split(strings.TrimSpace(log.String()), "\n")
	require.Len(t, said, 4)
	for i, want := range []string{
		`msg="job panicked" component=scheduler job=job failures=1 panic="a value of type uint64"`,
		`msg="job failed" component=scheduler job=job failures=2 error=refused`,
		`msg="job panicked" component=scheduler job=other failures=1`,
		`msg="job panicked" component=scheduler job=job failures=1`,
	} {
		assert.Contains(t, said[i], want)
	}
	assert.Contains(t, said[0], "run_test.go")
	assert.NotContains(t, log.String(), "decafbad")
	assert.NotContains(t, log.String(), strconv.FormatUint(secret, 10))
}

func TestLockSkipsRun(t *testing.T) {
	const jobLockID int64 = 1
	storeError := errors.New("store is down")
	for _, tc := range []struct {
		err error
		log string
	}{
		{ErrLocked, `level=DEBUG msg="job lock held, skipping run"`},
		{storeError, `level=WARN msg="job lock acquisition failed"`},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			var log logBuffer
			logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
			locker := &failingLocker{err: tc.err, tried: make(chan struct{}, 1)}
			s := testScheduler(t, logger, WithLocker(locker))
			var ran atomic.Bool
			require.NoError(t, s.AddJob(Job{
				Name:       "locked",
				Schedule:   Every(time.Hour),
				RunOnStart: true,
				LockID:     jobLockID,
				Fn: func(context.Context) (any, error) {
					ran.Store(true)
					return nil, nil
				},
			}))
			require.NoError(t, s.start(context.Background()))
			testkit.Receive(t, locker.tried)
			require.NoError(t, s.Shutdown(context.Background()))
			assert.False(t, ran.Load())
			assert.Contains(t, log.String(), tc.log)
			assert.Contains(t, log.String(), "job=locked")
			if errors.Is(tc.err, storeError) {
				assert.Contains(t, log.String(), storeError.Error())
			}
		})
	}
}

type failingLocker struct {
	err   error
	tried chan struct{}
}

func (*failingLocker) RegisterLock(string, int64) error { return nil }

func (l *failingLocker) Lock(context.Context, string) (gocron.Lock, error) {
	l.tried <- struct{}{}
	return nil, l.err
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
		testkit.Receive(t, ran)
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

// Under this setting recover returns nil for it, as it does for runtime.Goexit.
func TestPanicWithNilIsAPanic(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	s := testScheduler(t, testkit.QuietLogger())
	result, _ := s.invoke(t.Context(), Job{Name: "nil", Fn: func(context.Context) (any, error) { panic(nil) }})
	assert.Equal(t, RunStatusPanic, result.status)
	assert.EqualError(t, result.err, "panic: a value of type <nil>")
}
