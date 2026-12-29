package scheduler

import (
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	jobDuration  *prometheus.HistogramVec
	jobRunsTotal *prometheus.CounterVec
	lastSuccess  *prometheus.GaugeVec
	inProgress   *prometheus.GaugeVec
	owned        []prometheus.Collector // what this scheduler registered itself
}

// newMetrics registers the metrics, or takes those that another scheduler has registered.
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

	err := errors.Join(share(m, reg, &m.jobDuration), share(m, reg, &m.jobRunsTotal),
		share(m, reg, &m.lastSuccess), share(m, reg, &m.inProgress))
	if err != nil {
		m.unregister(reg)
		return nil, fmt.Errorf("register scheduler metrics: %w", err)
	}
	return m, nil
}

// share registers the collector, or puts the one of its kind that is registered already in its place.
func share[C prometheus.Collector](m *metrics, reg prometheus.Registerer, collector *C) error {
	err := reg.Register(*collector)
	if known, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
		if existing, same := known.ExistingCollector.(C); same {
			*collector = existing
			return nil
		}
	}
	if err == nil {
		m.owned = append(m.owned, *collector)
	}
	return err
}

// unregister removes what newMetrics registered, not what it took from another scheduler.
func (m *metrics) unregister(reg prometheus.Registerer) {
	for _, collector := range m.owned {
		reg.Unregister(collector)
	}
	m.owned = nil
}

func (m *metrics) record(name string, status RunStatus, duration time.Duration) {
	m.jobDuration.WithLabelValues(name).Observe(duration.Seconds())
	m.jobRunsTotal.WithLabelValues(name, string(status)).Inc()
	if status == RunStatusSuccess {
		m.lastSuccess.WithLabelValues(name).SetToCurrentTime()
	}
}
