package scheduler

import (
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
)

// Option configures a Scheduler.
type Option func(*Scheduler)

// WithLocker enables distributed locking of jobs.
func WithLocker(l Locker) Option {
	return func(s *Scheduler) { s.locker = l }
}

// WithAuditLogger enables audit records for job executions.
func WithAuditLogger(al AuditLogger) Option {
	return func(s *Scheduler) { s.audit = al }
}

// WithLocation sets the time zone for cron expressions. The default is UTC.
func WithLocation(loc *time.Location) Option {
	return func(s *Scheduler) { s.location = loc }
}

// WithShutdownTimeout sets how long shutdown may wait for jobs to finish.
// The default is 60 seconds.
func WithShutdownTimeout(d time.Duration) Option {
	return func(s *Scheduler) { s.shutdownTimeout = d }
}

// WithLockTimeout sets the maximum time allowed for Locker.Lock, including pool checkout.
// d must be positive. The default is 10 seconds.
func WithLockTimeout(d time.Duration) Option {
	return func(s *Scheduler) { s.lockTimeout = d }
}

// WithRunContext gives jobs a context that comes from the one of Run: it has its values
// and its deadline, and ends as soon as it ends. Without this option a job has a context
// without values, which ends only when Shutdown begins. In both cases Shutdown and
// Job.Timeout end it as well. The Locker and the AuditLogger do not get this context, so
// that a run which has begun is still recorded.
func WithRunContext() Option {
	return func(s *Scheduler) { s.jobsInRunContext = true }
}

// WithClock sets the clock used to schedule jobs. Job and shutdown deadlines use real time.
func WithClock(clock clockwork.Clock) Option {
	return func(s *Scheduler) { s.clock = clock }
}

// WithMetrics registers Prometheus metrics for job executions. Schedulers with one registry
// share the metrics; the one that registered them removes them when it stops, so give one that outlives it a
// registry of its own.
func WithMetrics(reg prometheus.Registerer) Option {
	return func(s *Scheduler) { s.registerer = reg }
}
