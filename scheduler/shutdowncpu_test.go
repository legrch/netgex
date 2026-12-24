//go:build unix

package scheduler

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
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

	before := processorTime(t)
	require.ErrorIs(t, s.Shutdown(context.Background()), gocron.ErrStopJobsTimedOut)
	time.Sleep(wait)
	assert.Less(t, processorTime(t)-before, wait/2)

	close(release)
	testkit.Receive(t, finished)
	require.NoError(t, testkit.Receive(t, done))
	// gocron ends once the late job has returned: it has no jobs any more.
	require.Eventually(t, func() bool { return len(s.inner.Jobs()) == 0 }, 5*time.Second, 10*time.Millisecond)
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
