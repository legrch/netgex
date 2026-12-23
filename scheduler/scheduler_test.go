package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

const testWait = 2 * time.Second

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

func noOp(context.Context) (any, error) { return nil, nil }

func TestAddJob(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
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

func TestAddJobRejectsDuplicateLockIDBeforeRegistration(t *testing.T) {
	const lockID int64 = 1042
	locker := &registeringLocker{}
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(locker))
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

// A nil logger means the default one, not a panic at the first record.
func TestNewAcceptsANilLogger(t *testing.T) {
	s := testScheduler(t, nil)
	require.NoError(t, s.AddJob(Job{Name: "job", Schedule: Every(time.Hour), Fn: noOp}))
	require.NotPanics(t, func() { s.runJob(context.Background(), Job{Name: "job", Fn: noOp}) })
}

func TestAddJobAfterShutdown(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	require.NoError(t, s.Shutdown(context.Background()))
	err := s.AddJob(Job{Name: "late", Schedule: Every(time.Hour), Fn: noOp})
	require.ErrorContains(t, err, "after Shutdown")
}

func TestAddJobRequiresALockIDWithALocker(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(&registeringLocker{}))
	err := s.AddJob(Job{Name: "unlocked", Schedule: Every(time.Hour), Fn: noOp})
	require.ErrorContains(t, err, "lock ID is required")
}

func TestAddJobAfterPreRunIsScheduled(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	require.NoError(t, s.PreRun(context.Background()))
	ran := make(chan struct{}, 1)
	require.NoError(t, s.AddJob(Job{Name: "added", Schedule: Every(time.Hour), RunOnStart: true, Fn: func(context.Context) (any, error) {
		ran <- struct{}{}
		return nil, nil
	}}))
	require.NoError(t, s.start(context.Background()))
	testkit.Receive(t, ran)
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
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(locker))
	require.NoError(t, s.PreRun(context.Background()))
	job := Job{Name: "job", Schedule: Every(time.Hour), LockID: 1, Fn: noOp}

	require.ErrorIs(t, s.AddJob(job), refused)
	assert.Empty(t, s.inner.Jobs())

	locker.fail = nil
	require.NoError(t, s.AddJob(job))
	assert.Len(t, s.inner.Jobs(), 1)
}

func TestNewAndAddJobDoNotStartGoroutines(t *testing.T) {
	const allowedGoroutineDelta = 1
	const settleDelay = 100 * time.Millisecond
	runtime.GC()
	before := runtime.NumGoroutine()
	s, err := New(testkit.QuietLogger())
	require.NoError(t, err)
	require.NoError(t, s.AddJob(Job{Name: "queued", Schedule: Every(time.Hour), Fn: noOp}))
	assert.Nil(t, s.inner)

	time.Sleep(settleDelay)
	runtime.GC()
	after := runtime.NumGoroutine()
	assert.LessOrEqual(t, after, before+allowedGoroutineDelta, "New and AddJob should not leave a scheduler goroutine")
}
