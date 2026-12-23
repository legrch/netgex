package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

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
	s := testScheduler(t, testkit.QuietLogger(), WithClock(clock))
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
	testkit.Receive(t, ran)

	// A tick is skipped while the run before it is not over, so let the scheduler
	// finish the first one.
	synctest.Wait()

	// The job is rescheduled one interval after its first run and runs again.
	second := nextRun(t, s)
	assert.Equal(t, interval, second.Sub(next))
	clock.Advance(interval)
	testkit.Receive(t, ran)
}

func TestEveryMinimumInterval(t *testing.T) {
	const minimumInterval = time.Millisecond
	const belowMinimumInterval = minimumInterval - time.Nanosecond
	s := testScheduler(t, testkit.QuietLogger())

	err := s.AddJob(Job{Name: "too-short", Schedule: Every(belowMinimumInterval), Fn: noOp})
	require.ErrorContains(t, err, "interval must be at least 1ms")
	require.NoError(t, s.AddJob(Job{Name: "minimum", Schedule: Every(minimumInterval), Fn: noOp}))
}
