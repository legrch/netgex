package scheduler

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	jobDuration  *prometheus.HistogramVec
	jobRunsTotal *prometheus.CounterVec
	lastSuccess  *prometheus.GaugeVec
	inProgress   *prometheus.GaugeVec
}

func newMetrics(reg prometheus.Registerer) (*metrics, error) {
	const namespace, jobLabel = "scheduler", "job"
	m := &metrics{
		jobDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "job_duration_seconds",
			Help:      "Job execution duration in seconds.",
			Buckets:   []float64{0.5, 1, 5, 10, 30, 60, 120, 300, 600},
		}, []string{jobLabel}),
		jobRunsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "job_runs_total",
			Help:      "Total number of job executions by status.",
		}, []string{jobLabel, "status"}),
		lastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "job_last_success_timestamp",
			Help:      "Unix timestamp of the last successful job execution.",
		}, []string{jobLabel}),
		inProgress: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "job_in_progress",
			Help:      "Whether a job is currently running (0 or 1).",
		}, []string{jobLabel}),
	}

	collectors := []prometheus.Collector{m.jobDuration, m.jobRunsTotal, m.lastSuccess, m.inProgress}
	for i, collector := range collectors {
		if err := reg.Register(collector); err != nil {
			for _, registered := range collectors[:i] {
				reg.Unregister(registered)
			}
			return nil, fmt.Errorf("register scheduler metrics: %w", err)
		}
	}

	return m, nil
}

func (m *metrics) record(name string, status RunStatus, duration time.Duration) {
	m.jobDuration.WithLabelValues(name).Observe(duration.Seconds())
	m.jobRunsTotal.WithLabelValues(name, string(status)).Inc()
	if status == RunStatusSuccess {
		m.lastSuccess.WithLabelValues(name).SetToCurrentTime()
	}
}
