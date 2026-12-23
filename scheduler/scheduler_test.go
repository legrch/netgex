package scheduler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testWait = 2 * time.Second

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testScheduler(t *testing.T, logger *slog.Logger, opts ...Option) *Scheduler {
	t.Helper()
	s, err := New(logger, opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(testWait):
		t.Fatal("timed out waiting for scheduler")
		var zero T
		return zero
	}
}

func noOp(context.Context) (any, error) { return nil, nil }

func TestCronScheduleLocation(t *testing.T) {
	const offsetHour = 2
	const fakeClockYear = 2026
	const fakeClockDay = 11
	now := time.Date(fakeClockYear, time.December, fakeClockDay, 0, 0, 0, 0, time.UTC)
	override := time.FixedZone("test zone", int((offsetHour*time.Hour)/time.Second))
	for _, tc := range []struct {
		name string
		loc  *time.Location
		want time.Time
	}{
		{"default UTC", nil, now.Add(3 * time.Hour)},
		{"override", override, now.Add(time.Hour).In(override)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(now)
			opts := []Option{WithClock(clock)}
			if tc.loc != nil {
				opts = append(opts, WithLocation(tc.loc))
			}
			s := testScheduler(t, testLogger(), opts...)
			schedule := Cron("0 3 * * *")
			validate := schedule.validate
			schedule.validate = func(loc *time.Location, validatedAt time.Time) error {
				require.Equal(t, clock.Now(), validatedAt)
				return validate(loc, validatedAt)
			}
			ran := make(chan struct{}, 1)
			require.NoError(t, s.AddJob(Job{Name: "cron", Schedule: schedule, Fn: func(context.Context) (any, error) {
				ran <- struct{}{}
				return nil, nil
			}}))
			require.NoError(t, s.start(context.Background()))

			next, err := s.inner.Jobs()[0].NextRun()
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(next), "next run is %v, want %v", next, tc.want)
			assert.Same(t, tc.want.Location(), next.Location())
			clock.Advance(tc.want.Sub(now))
			receive(t, ran)
		})
	}
}

func TestEverySchedule(t *testing.T) {
	for _, interval := range []time.Duration{time.Millisecond, 100 * time.Millisecond, time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkEverySchedule(t, interval) })
		})
	}
}

func checkEverySchedule(t *testing.T, interval time.Duration) {
	t.Helper()
	clock := clockwork.NewFakeClockAt(time.Now())
	s := testScheduler(t, testLogger(), WithClock(clock))
	ran := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{Name: "interval", Schedule: Every(interval), Fn: func(context.Context) (any, error) {
		ran <- struct{}{}
		return nil, nil
	}}))
	require.NoError(t, s.start(context.Background()))
	next, err := s.inner.Jobs()[0].NextRun()
	require.NoError(t, err)
	assert.Equal(t, interval, next.Sub(clock.Now()))

	clock.Advance(interval)
	receive(t, ran)

	// A tick is skipped while the run before it is not over, so let the scheduler
	// finish the first one.
	synctest.Wait()

	// The job is rescheduled one interval after its first run and runs again.
	second := nextRun(t, s)
	assert.Equal(t, interval, second.Sub(next))
	clock.Advance(interval)
	receive(t, ran)
}

func TestEveryMinimumInterval(t *testing.T) {
	const minimumInterval = time.Millisecond
	const belowMinimumInterval = minimumInterval - time.Nanosecond
	s := testScheduler(t, testLogger())

	err := s.AddJob(Job{Name: "too-short", Schedule: Every(belowMinimumInterval), Fn: noOp})
	require.ErrorContains(t, err, "interval must be at least 1ms")
	require.NoError(t, s.AddJob(Job{Name: "minimum", Schedule: Every(minimumInterval), Fn: noOp}))
}

func TestAddJob(t *testing.T) {
	s := testScheduler(t, testLogger())
	valid := Job{Name: "test", Schedule: Every(time.Hour), Fn: noOp}
	for _, tc := range []struct {
		name string
		edit func(*Job)
	}{
		{"missing name", func(j *Job) { j.Name = "" }},
		{"missing function", func(j *Job) { j.Fn = nil }},
		{"missing schedule", func(j *Job) { j.Schedule = Schedule{} }},
		{"invalid cron", func(j *Job) { j.Schedule = Cron("bad") }},
		{"invalid cron time zone", func(j *Job) { j.Schedule = Cron("TZ=UTC") }},
		{"invalid interval", func(j *Job) { j.Schedule = Every(0) }},
		{"invalid timeout", func(j *Job) { j.Timeout = -time.Second }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := valid
			tc.edit(&job)
			require.Error(t, s.AddJob(job))
			require.Empty(t, s.jobDefs)
		})
	}
	require.NoError(t, s.AddJob(valid))
	require.Len(t, s.jobDefs, 1)
	require.ErrorContains(t, s.AddJob(valid), "already registered")
	require.NoError(t, s.start(context.Background()))
	valid.Name = "late"
	require.ErrorContains(t, s.AddJob(valid), "after Run")
}

func TestSingletonSkips(t *testing.T) {
	const interval = time.Second
	s := testScheduler(t, testLogger())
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
	require.EqualValues(t, 1, receive(t, ran))
	const overlappingTicks = 5
	select {
	case count := <-ran:
		t.Fatalf("job overlapped with run %d", count)
	case <-time.After(overlappingTicks * interval):
	}

	releaseOnce.Do(func() { close(release) })
	assert.EqualValues(t, 2, receive(t, ran))
}

func TestTimeoutCancelsJob(t *testing.T) {
	s := testScheduler(t, testLogger())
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
	require.ErrorIs(t, receive(t, errs), context.DeadlineExceeded)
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
	receive(t, ran)
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Contains(t, log.String(), "job panicked")
	assert.Contains(t, log.String(), "job=panic-job")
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
			receive(t, locker.tried)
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

func TestAddJobRejectsDuplicateLockIDBeforeRegistration(t *testing.T) {
	const lockID int64 = 1042
	locker := &registeringLocker{}
	s := testScheduler(t, testLogger(), WithLocker(locker))
	require.NoError(t, s.AddJob(Job{Name: "first", Schedule: Every(time.Hour), LockID: lockID, Fn: noOp}))
	require.NoError(t, s.PreRun(context.Background()))
	assert.EqualValues(t, 1, locker.registrations.Load())

	err := s.AddJob(Job{Name: "duplicate", Schedule: Every(time.Hour), LockID: lockID, Fn: noOp})
	require.ErrorContains(t, err, "already registered")
	assert.EqualValues(t, 1, locker.registrations.Load(), "duplicate lock ID reached the locker")
}

type registeringLocker struct {
	registrations atomic.Int32
}

func (l *registeringLocker) RegisterLock(string, int64) error {
	l.registrations.Add(1)
	return nil
}

func (*registeringLocker) Lock(context.Context, string) (gocron.Lock, error) {
	return &noOpLock{}, nil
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

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  Option
		want string
	}{
		{"nil location", WithLocation(nil), "location must not be nil"},
		{"zero shutdown timeout", WithShutdownTimeout(0), "shutdown timeout must be positive"},
		{"negative shutdown timeout", WithShutdownTimeout(-time.Second), "shutdown timeout must be positive"},
		{"zero lock timeout", WithLockTimeout(0), "lock timeout must be positive"},
		{"negative lock timeout", WithLockTimeout(-time.Second), "lock timeout must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(testLogger(), tc.opt)
			require.ErrorContains(t, err, tc.want)
			assert.Nil(t, s)
		})
	}
}

// A nil logger means the default one, not a panic at the first record.
func TestNewAcceptsANilLogger(t *testing.T) {
	s := testScheduler(t, nil)
	require.NoError(t, s.AddJob(Job{Name: "job", Schedule: Every(time.Hour), Fn: noOp}))
	require.NotPanics(t, func() { s.runJob(context.Background(), Job{Name: "job", Fn: noOp}) })
}

func TestAddJobAfterShutdown(t *testing.T) {
	s := testScheduler(t, testLogger())
	require.NoError(t, s.Shutdown(context.Background()))
	err := s.AddJob(Job{Name: "late", Schedule: Every(time.Hour), Fn: noOp})
	require.ErrorContains(t, err, "after Shutdown")
}

func TestAddJobRequiresALockIDWithALocker(t *testing.T) {
	s := testScheduler(t, testLogger(), WithLocker(&registeringLocker{}))
	err := s.AddJob(Job{Name: "unlocked", Schedule: Every(time.Hour), Fn: noOp})
	require.ErrorContains(t, err, "lock ID is required")
}

// A date no month has parses but never comes; it is refused rather than left to never run.
func TestAddJobRejectsACronThatNeverFires(t *testing.T) {
	s := testScheduler(t, testLogger())
	err := s.AddJob(Job{Name: "never", Schedule: Cron("0 0 30 2 *"), Fn: noOp})
	require.ErrorIs(t, err, gocron.ErrCronJobInvalid)
}

func TestAddJobAfterPreRunIsScheduled(t *testing.T) {
	s := testScheduler(t, testLogger())
	require.NoError(t, s.PreRun(context.Background()))
	ran := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{Name: "added", Schedule: Every(time.Hour), RunOnStart: true, Fn: func(context.Context) (any, error) {
		ran <- struct{}{}
		return nil, nil
	}}))
	require.NoError(t, s.start(context.Background()))
	receive(t, ran)
}

// flakyLocker refuses the registrations made while fail is set.
type flakyLocker struct {
	registeringLocker
	fail error
}

func (l *flakyLocker) RegisterLock(name string, id int64) error {
	if l.fail != nil {
		return l.fail
	}
	return l.registeringLocker.RegisterLock(name, id)
}

// A job the locker refused is not half added: it leaves nothing scheduled, and its
// name and lock ID are free for another attempt.
func TestAddJobWhoseLockRegistrationFailsCanBeAddedAgain(t *testing.T) {
	refused := errors.New("lock table is read-only")
	locker := &flakyLocker{fail: refused}
	s := testScheduler(t, testLogger(), WithLocker(locker))
	require.NoError(t, s.PreRun(context.Background()))
	job := Job{Name: "job", Schedule: Every(time.Hour), LockID: 1, Fn: noOp}

	require.ErrorIs(t, s.AddJob(job), refused)
	assert.Empty(t, s.inner.Jobs())

	locker.fail = nil
	require.NoError(t, s.AddJob(job))
	assert.Len(t, s.inner.Jobs(), 1)
}
