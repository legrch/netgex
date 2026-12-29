package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

var _ server.Process = (*Scheduler)(nil)

func TestProcessLifecycle(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	ran := make(chan struct{}, 2)
	require.NoError(t, s.AddJob(Job{
		Name:       "startup",
		Schedule:   Cron("0 2 * * *"),
		RunOnStart: true,
		Fn: func(context.Context) (any, error) {
			ran <- struct{}{}
			return nil, nil
		},
	}))
	require.NoError(t, s.PreRun(context.Background()))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	testkit.Receive(t, ran)
	select {
	case err := <-done:
		t.Fatalf("Run returned before context cancellation: %v", err)
	default:
	}
	cancel()
	require.NoError(t, testkit.Receive(t, done))
	require.NoError(t, s.Shutdown(context.Background()))
	require.Empty(t, ran)
}

func TestShutdownBeforeRun(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	require.NoError(t, s.PreRun(context.Background()))
	require.NoError(t, s.Shutdown(context.Background()))
	require.NoError(t, s.Run(context.Background()))
	require.NoError(t, s.Shutdown(context.Background()))
}

func TestShutdownCancelsAndStopsWaiting(t *testing.T) {
	const shutdownTimeout = 50 * time.Millisecond
	s := testScheduler(t, testkit.QuietLogger(), WithShutdownTimeout(shutdownTimeout))
	started := make(chan struct{})
	canceled := make(chan error, 1)
	release := make(chan struct{})
	finished := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		testkit.Receive(t, finished)
	})
	require.NoError(t, s.AddJob(Job{
		Name:       "slow-shutdown",
		Schedule:   Every(time.Hour),
		RunOnStart: true,
		Fn: func(ctx context.Context) (any, error) {
			defer close(finished)
			close(started)
			<-ctx.Done()
			canceled <- ctx.Err()
			<-release
			return nil, nil
		},
	}))
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	testkit.Receive(t, started)
	stoppingAt := time.Now()
	require.Error(t, s.Shutdown(context.Background()))
	const upperBound = 500 * time.Millisecond
	assert.Less(t, time.Since(stoppingAt), upperBound)
	require.ErrorIs(t, testkit.Receive(t, canceled), context.Canceled)
	require.NoError(t, testkit.Receive(t, done))
}

func TestSecondRunIsRefused(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	waitForStarted(t, s)

	require.ErrorContains(t, s.Run(ctx), "already started")

	cancel()
	require.NoError(t, testkit.Receive(t, done))
}

// Run prepares a scheduler that PreRun was not called on, and returns what failed.
func TestRunReturnsAPreparationFailure(t *testing.T) {
	refused := errors.New("lock store is down")
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(&flakyLocker{fail: refused}))
	require.NoError(t, s.AddJob(Job{Name: "job", Schedule: Every(time.Hour), LockID: 1, Fn: noOp}))

	require.ErrorIs(t, s.Run(context.Background()), refused)
}

// A start that is abandoned before it begins takes no resources, such as locks.
func TestEndedContextPreparesNothing(t *testing.T) {
	locker := &registeringLocker{}
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(locker))
	require.NoError(t, s.AddJob(Job{Name: "job", Schedule: Every(time.Hour), LockID: 1, Fn: noOp}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, s.PreRun(ctx))
	require.NoError(t, s.Run(ctx))
	assert.Zero(t, locker.registrations.Load())
}

func TestPreparationFailureCleansUpCreatedResources(t *testing.T) {
	registry := prometheus.NewRegistry()
	existingRuns := prometheus.NewGaugeVec(prometheus.GaugeOpts{ // of another kind than the scheduler's
		Namespace: "scheduler",
		Name:      "job_runs_total",
		Help:      "Total number of job executions by status.",
	}, []string{"job", "status"})
	require.NoError(t, registry.Register(existingRuns))
	s := testScheduler(t, testkit.QuietLogger(), WithMetrics(registry))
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

// A preparation that fails over a lock leaves no metrics behind, and the next one
// registers the same jobs from the start.
func TestPreRunAfterAFailedLockRegistrationStartsOver(t *testing.T) {
	refused := errors.New("lock store is down")
	locker := &flakyLocker{fail: refused}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testkit.QuietLogger(), WithLocker(locker), WithMetrics(registry))
	require.NoError(t, s.AddJob(Job{Name: "queued", Schedule: Every(time.Hour), LockID: 1, Fn: noOp}))

	require.ErrorIs(t, s.PreRun(context.Background()), refused)
	assert.Nil(t, s.inner)
	// Another owner of the same registry finds the names free
	other := testScheduler(t, testkit.QuietLogger(), WithMetrics(registry))
	require.NoError(t, other.PreRun(context.Background()))
	require.NoError(t, other.Shutdown(context.Background()))

	locker.fail = nil
	require.NoError(t, s.PreRun(context.Background()))
	assert.Len(t, s.inner.Jobs(), 1)
	assert.EqualValues(t, 1, locker.registrations.Load())
}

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
			s := testScheduler(t, testkit.QuietLogger(), WithLocker(locker))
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
			testkit.Receive(t, locker.entered)

			ctx, cancel := context.WithTimeout(context.Background(), shortWait)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- s.Shutdown(ctx) }()
			require.ErrorIs(t, testkit.Receive(t, stopped), context.DeadlineExceeded)

			release()
			require.NoError(t, testkit.Receive(t, prepared))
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
