package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func TestShutdownUnregistersMetricsForReplacementScheduler(t *testing.T) {
	registry := prometheus.NewRegistry()
	first := testScheduler(t, testkit.QuietLogger(), WithMetrics(registry))
	require.NoError(t, first.PreRun(context.Background()))
	require.NoError(t, first.Shutdown(context.Background()))

	replacement := testScheduler(t, testkit.QuietLogger(), WithMetrics(registry))
	require.NoError(t, replacement.PreRun(context.Background()))
	require.NoError(t, replacement.Shutdown(context.Background()))
}

// A metric that is taken leaves none of the others registered.
func TestNewMetricsRegistersAllOrNothing(t *testing.T) {
	registry := prometheus.NewRegistry()
	first, err := newMetrics(registry)
	require.NoError(t, err)
	registry.Unregister(first.jobDuration)
	registry.Unregister(first.jobRunsTotal)
	registry.Unregister(first.lastSuccess)

	_, err = newMetrics(registry) // the last of the four is still there

	require.ErrorContains(t, err, "register scheduler metrics")
	registry.Unregister(first.inProgress)
	_, err = newMetrics(registry)
	require.NoError(t, err)
}

func TestMetricsRecordTheLastSuccessOnly(t *testing.T) {
	registry := prometheus.NewRegistry()
	m, err := newMetrics(registry)
	require.NoError(t, err)

	m.record("job", RunStatusError, time.Second)
	require.Equal(t, []string{"scheduler_job_duration_seconds", "scheduler_job_runs_total"}, gathered(t, registry))
	m.record("job", RunStatusSuccess, time.Second)

	require.Contains(t, gathered(t, registry), "scheduler_job_last_success_timestamp")
}

// gathered returns the names of the metrics that have a value.
func gathered(t *testing.T, registry *prometheus.Registry) (names []string) {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		names = append(names, family.GetName())
	}
	return names
}
