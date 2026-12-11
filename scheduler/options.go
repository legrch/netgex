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

// WithClock sets the clock used to schedule jobs. Job and shutdown deadlines use real time.
func WithClock(clock clockwork.Clock) Option {
	return func(s *Scheduler) { s.clock = clock }
}

// WithMetrics registers Prometheus metrics for job executions. Use one registry per scheduler.
func WithMetrics(reg prometheus.Registerer) Option {
	return func(s *Scheduler) { s.registerer = reg }
}
