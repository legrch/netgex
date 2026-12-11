package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/server"
)

var _ server.Process = (*Scheduler)(nil)

func TestProcessLifecycle(t *testing.T) {
	s := testScheduler(t, testLogger())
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
	receive(t, ran)
	select {
	case err := <-done:
		t.Fatalf("Run returned before context cancellation: %v", err)
	default:
	}
	cancel()
	require.NoError(t, receive(t, done))
	require.NoError(t, s.Shutdown(context.Background()))
	require.Empty(t, ran)
}

func TestShutdownBeforeRun(t *testing.T) {
	s := testScheduler(t, testLogger())
	require.NoError(t, s.PreRun(context.Background()))
	require.NoError(t, s.Shutdown(context.Background()))
	require.NoError(t, s.Run(context.Background()))
	require.NoError(t, s.Shutdown(context.Background()))
}

func TestShutdownUnregistersMetricsForReplacementScheduler(t *testing.T) {
	registry := prometheus.NewRegistry()
	first := testScheduler(t, testLogger(), WithMetrics(registry))
	require.NoError(t, first.PreRun(context.Background()))
	require.NoError(t, first.Shutdown(context.Background()))

	replacement := testScheduler(t, testLogger(), WithMetrics(registry))
	require.NoError(t, replacement.PreRun(context.Background()))
	require.NoError(t, replacement.Shutdown(context.Background()))
}

func TestShutdownCancelsAndStopsWaiting(t *testing.T) {
	const shutdownTimeout = 50 * time.Millisecond
	s := testScheduler(t, testLogger(), WithShutdownTimeout(shutdownTimeout))
	started := make(chan struct{})
	canceled := make(chan error, 1)
	release := make(chan struct{})
	finished := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		receive(t, finished)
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
	receive(t, started)
	stoppingAt := time.Now()
	require.Error(t, s.Shutdown(context.Background()))
	const upperBound = 500 * time.Millisecond
	assert.Less(t, time.Since(stoppingAt), upperBound)
	require.ErrorIs(t, receive(t, canceled), context.Canceled)
	require.NoError(t, receive(t, done))
}
