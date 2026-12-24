//go:build unix

package scheduler

import (
	"context"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func processorTime(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// The wait is measured on both sides of the timeout: a job that outlives it must not leave a busy loop behind.
func TestShutdownWaitsWithoutKeepingACoreBusy(t *testing.T) {
	const wait = 500 * time.Millisecond
	s := testScheduler(t, testkit.QuietLogger(), WithShutdownTimeout(wait))
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	require.NoError(t, s.AddJob(Job{
		Name: "slow", Schedule: Every(time.Hour), RunOnStart: true,
		Fn: func(context.Context) (any, error) {
			defer close(finished)
			close(started)
			<-release
			return nil, nil
		},
	}))
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	testkit.Receive(t, started)

	inner := watchInner(s)

	before := processorTime(t)
	require.ErrorIs(t, s.Shutdown(context.Background()), gocron.ErrStopJobsTimedOut)
	time.Sleep(wait)
	assert.Less(t, processorTime(t)-before, wait/2)

	assert.Empty(t, inner.shutDown, "gocron was shut down while the job still ran")
	close(release)
	testkit.Receive(t, finished)
	require.NoError(t, testkit.Receive(t, done))
	// gocron ends once the late job has returned.
	require.NoError(t, testkit.Receive(t, inner.shutDown))
}

// watchedInner reports the end of gocron's own shutdown.
type watchedInner struct {
	gocron.Scheduler
	shutDown chan error
}

func (w *watchedInner) Shutdown() error {
	err := w.Scheduler.Shutdown()
	w.shutDown <- err
	return err
}

func watchInner(s *Scheduler) *watchedInner {
	s.mu.Lock()
	defer s.mu.Unlock()
	watched := &watchedInner{Scheduler: s.inner, shutDown: make(chan error, 1)}
	s.inner = watched
	return watched
}

// timerClock is the real clock and counts the timers set on it: gocron sets one for every next run.
type timerClock struct {
	clockwork.Clock
	timers atomic.Int64
}

func (c *timerClock) AfterFunc(d time.Duration, f func()) clockwork.Timer {
	c.timers.Add(1)
	return c.Clock.AfterFunc(d, f)
}

// A job that never returns must not keep the schedules of the other jobs alive after the timeout.
func TestShutdownStopsTheOtherJobsWhileOneHangs(t *testing.T) {
	clock := &timerClock{Clock: clockwork.NewRealClock()}
	s := testScheduler(t, testkit.QuietLogger(), WithClock(clock), WithShutdownTimeout(50*time.Millisecond))
	started, release := make(chan struct{}), make(chan struct{})
	require.NoError(t, s.AddJob(Job{
		Name: "hung", Schedule: Every(time.Hour), RunOnStart: true,
		Fn: func(context.Context) (any, error) {
			close(started)
			<-release
			return nil, nil
		},
	}))
	require.NoError(t, s.AddJob(Job{Name: "ticking", Schedule: Every(time.Millisecond), Fn: noOp}))
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	testkit.Receive(t, started)
	inner := watchInner(s)
	running := clock.timers.Load()
	require.Eventually(t, func() bool { return clock.timers.Load() > running+5 }, 5*time.Second, time.Millisecond)

	require.ErrorIs(t, s.Shutdown(context.Background()), gocron.ErrStopJobsTimedOut)
	stopped := clock.timers.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, stopped, clock.timers.Load(), "a job was scheduled again after Shutdown")

	close(release)
	require.NoError(t, testkit.Receive(t, inner.shutDown))
	require.NoError(t, testkit.Receive(t, done))
}

// A job that needs a while to return after its context ended is waited for, and Shutdown succeeds.
func TestShutdownWaitsForAJobThatFinishesItsWork(t *testing.T) {
	const work = 300 * time.Millisecond
	s := testScheduler(t, testkit.QuietLogger())
	started := make(chan struct{})
	returned := false // read after Shutdown, which waits for the job
	require.NoError(t, s.AddJob(Job{
		Name: "finishing", Schedule: Every(time.Hour), RunOnStart: true,
		Fn: func(ctx context.Context) (any, error) {
			close(started)
			<-ctx.Done()
			time.Sleep(work)
			returned = true
			return nil, nil
		},
	}))
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	testkit.Receive(t, started)

	before := processorTime(t)
	require.NoError(t, s.Shutdown(context.Background()))
	require.True(t, returned)
	assert.Less(t, processorTime(t)-before, work/2)
	require.NoError(t, testkit.Receive(t, done))
}
