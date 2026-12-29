// Package scheduler runs the background work of a program. A Scheduler runs jobs on
// a schedule using gocron, with locks, audit and metrics, and can be passed directly
// to server.WithProcesses. Poll is the bare polling loop. A job that needs none of this and
// works in passes is a worker.Worker.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/legrch/netgex/internal/safe"
)

const defaultShutdownTimeout = 60 * time.Second
const defaultLockTimeout = 10 * time.Second

// Scheduler schedules periodic jobs. Register jobs before Run.
type Scheduler struct {
	inner           gocron.Scheduler
	logger          *slog.Logger
	locker          Locker
	audit           AuditLogger
	registerer      prometheus.Registerer
	metrics         *metrics
	clock           clockwork.Clock
	location        *time.Location
	shutdownTimeout time.Duration
	lockTimeout     time.Duration
	runCtx          context.Context
	// jobsInRunContext derives the context of a job from runCtx.
	jobsInRunContext bool

	mu                sync.Mutex
	jobs              map[string]struct{}
	failures          map[string]int // of each job in a row
	lockIDs           map[int64]string
	jobDefs           []Job
	prepared          bool
	metricsRegistered bool
	started           bool
	admissionClosed   atomic.Bool
	stopping          context.Context // ends when Shutdown begins
	beginStop         context.CancelFunc
	stopOnce          sync.Once      // ends stopping and starts stop without mu
	runs              sync.WaitGroup // the runs in progress; mu guards Add, and none is added once stopping ended
	shutdownDone      chan struct{}
	shutdownErr       error
}

// New validates and stores the options with UTC as the default time zone. It does not create
// the underlying gocron scheduler; that happens in PreRun or at the start of Run.
func New(logger *slog.Logger, opts ...Option) (*Scheduler, error) {
	if logger == nil {
		logger = slog.Default()
	}
	stopping, beginStop := context.WithCancel(context.Background())
	s := &Scheduler{
		// A panicking handler must not end a run or the process.
		logger:          safe.Logger(logger).With("component", "scheduler"),
		location:        time.UTC,
		shutdownTimeout: defaultShutdownTimeout,
		lockTimeout:     defaultLockTimeout,
		jobs:            make(map[string]struct{}),
		failures:        make(map[string]int),
		lockIDs:         make(map[int64]string),
		stopping:        stopping,
		beginStop:       beginStop,
		shutdownDone:    make(chan struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.location == nil {
		return nil, errors.New("scheduler location must not be nil")
	}
	if s.shutdownTimeout <= 0 {
		return nil, errors.New("scheduler shutdown timeout must be positive")
	}
	if s.lockTimeout <= 0 {
		return nil, errors.New("scheduler lock timeout must be positive")
	}
	return s, nil
}

// AddJob registers a job. Register all jobs before Run.
func (s *Scheduler) AddJob(job Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateJob(job); err != nil {
		return err
	}
	if s.prepared {
		if err := s.registerJobLocked(job); err != nil {
			return err
		}
	} else {
		s.jobDefs = append(s.jobDefs, job)
	}
	s.jobs[job.Name] = struct{}{}
	if s.locker != nil {
		s.lockIDs[job.LockID] = job.Name
	}
	return nil
}

func (s *Scheduler) validateJob(job Job) error {
	switch {
	case s.started:
		return fmt.Errorf("cannot add job %q after Run", job.Name)
	case s.isStopping():
		return fmt.Errorf("cannot add job %q after Shutdown", job.Name)
	case job.Name == "":
		return errors.New("job name is required")
	case job.Schedule.build == nil:
		return fmt.Errorf("schedule is required for job %q", job.Name)
	case job.Fn == nil:
		return fmt.Errorf("function is required for job %q", job.Name)
	case job.Timeout < 0:
		return fmt.Errorf("timeout must be nonnegative for job %q", job.Name)
	case s.locker != nil && job.LockID == 0:
		return fmt.Errorf("lock ID is required for job %q when a locker is configured", job.Name)
	case job.Schedule.validate == nil:
		return fmt.Errorf("schedule is invalid for job %q", job.Name)
	}
	if s.locker != nil {
		if existingJob, exists := s.lockIDs[job.LockID]; exists {
			return fmt.Errorf("lock ID %d is already registered for job %q", job.LockID, existingJob)
		}
	}
	if err := job.Schedule.validate(s.location, s.now()); err != nil {
		return fmt.Errorf("invalid schedule for job %q: %w", job.Name, err)
	}
	if _, exists := s.jobs[job.Name]; exists {
		return fmt.Errorf("job %q is already registered", job.Name)
	}
	return nil
}

func (s *Scheduler) registerJobLocked(job Job) error {
	definition, opts := job.Schedule.build()
	opts = append(opts, gocron.WithName(job.Name))
	if job.RunOnStart {
		opts = append(opts, gocron.WithStartAt(gocron.WithStartImmediately()))
	}
	task := gocron.NewTask(func(ctx context.Context) { s.runJob(ctx, job) })
	registered, err := s.inner.NewJob(definition, task, opts...)
	if err != nil {
		return fmt.Errorf("add job %q: %w", job.Name, err)
	}
	if s.locker != nil {
		if lockErr := s.locker.RegisterLock(job.Name, job.LockID); lockErr != nil {
			removeErr := s.inner.RemoveJob(registered.ID())
			return errors.Join(fmt.Errorf("register lock for job %q: %w", job.Name, lockErr), removeErr)
		}
	}
	return nil
}

// prepareLocked creates and configures gocron after New and AddJob have completed.
// The caller must hold s.mu.
func (s *Scheduler) prepareLocked() error {
	if s.prepared {
		return nil
	}
	gocronOpts := []gocron.SchedulerOption{
		gocron.WithLocation(s.location),
		gocron.WithLogger(newSlogAdapter(s.logger)),
		gocron.WithStopTimeout(s.shutdownTimeout),
		gocron.WithGlobalJobOptions(gocron.WithSingletonMode(gocron.LimitModeReschedule)),
	}
	if s.clock != nil {
		gocronOpts = append(gocronOpts, gocron.WithClock(s.clock))
	}
	inner, err := gocron.NewScheduler(gocronOpts...)
	if err != nil {
		return fmt.Errorf("create gocron scheduler: %w", err)
	}
	s.inner = inner
	if s.registerer != nil {
		s.metrics, err = newMetrics(s.registerer)
		if err != nil {
			return errors.Join(err, s.cleanupPreparedLocked())
		}
		s.metricsRegistered = true
	}
	for _, job := range s.jobDefs {
		if err := s.registerJobLocked(job); err != nil {
			return errors.Join(err, s.cleanupPreparedLocked())
		}
	}
	s.prepared = true
	return nil
}

// cleanupPreparedLocked releases resources made during an unsuccessful preparation.
// The caller must hold s.mu.
func (s *Scheduler) cleanupPreparedLocked() error {
	var errs []error
	if s.inner != nil {
		errs = append(errs, s.inner.Shutdown())
		s.inner = nil
	}
	s.unregisterMetricsLocked()
	if s.metrics != nil {
		s.metrics = nil
	}
	return errors.Join(errs...)
}

// unregisterMetricsLocked removes the collectors owned by this scheduler once.
// The caller must hold s.mu.
func (s *Scheduler) unregisterMetricsLocked() {
	if s.metrics == nil || !s.metricsRegistered {
		return
	}
	collectors := []prometheus.Collector{
		s.metrics.jobDuration,
		s.metrics.jobRunsTotal,
		s.metrics.lastSuccess,
		s.metrics.inProgress,
	}
	for _, collector := range collectors {
		s.registerer.Unregister(collector)
	}
	s.metricsRegistered = false
}

func (s *Scheduler) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}
