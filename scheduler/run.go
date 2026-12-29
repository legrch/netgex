package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-co-op/gocron/v2"

	"github.com/legrch/netgex/internal/safe"
)

type runResult struct {
	details any
	err     error
	status  RunStatus
}

type callbackResult struct {
	result   runResult
	duration time.Duration
	panicked *safe.Panic // nil if the job did not panic
}

var (
	errJobExitedWithoutReturning = errors.New("job exited without returning")
)

const unlockTimeout = 5 * time.Second

func (s *Scheduler) runJob(ctx context.Context, job Job) {
	admissionCtx, ok := s.beginRun()
	if !ok {
		return
	}
	defer s.runs.Done()
	// gocron ends ctx when drain removes the job, which can wait for a preparation; Shutdown ends it at once.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.stopping, cancel)()
	if !s.isAdmitted(ctx, admissionCtx) {
		return
	}
	release, proceed := s.acquireRunLock(ctx, job)
	if !proceed {
		return
	}
	if release != nil {
		defer release()
	}
	if !s.isAdmitted(ctx, admissionCtx) {
		return
	}

	startedAt := time.Now()
	// Once the audit start is written the run always finishes, so no audit row is left open.
	runID, audited := s.startAudit(ctx, admissionCtx, job.Name, startedAt)
	if !s.isAdmitted(ctx, admissionCtx) {
		if audited {
			s.finishAudit(ctx, job.Name, runID, runResult{status: RunStatusError, err: context.Canceled}, 0)
		}
		return
	}
	if s.metrics != nil {
		gauge := s.metrics.inProgress.WithLabelValues(job.Name)
		gauge.Inc()
		defer gauge.Dec()
	}
	jobCtx, release := s.jobContext(ctx, admissionCtx)
	defer release()
	result, duration := s.invoke(jobCtx, job)
	if audited {
		s.finishAudit(ctx, job.Name, runID, result, duration)
	}
	if s.metrics != nil {
		s.metrics.record(job.Name, result.status, duration)
	}
}

func (s *Scheduler) acquireRunLock(ctx context.Context, job Job) (func(), bool) {
	if s.locker == nil {
		return nil, true
	}
	lockCtx, cancel := context.WithTimeout(ctx, s.lockTimeout)
	lock, err := s.locker.Lock(lockCtx, job.Name)
	if err == nil && lockCtx.Err() != nil {
		err = lockCtx.Err()
	}
	cancel()
	switch {
	case errors.Is(err, ErrLocked):
		if lock != nil {
			s.releaseLock(ctx, job.Name, lock)
		}
		s.logger.Debug("job lock held, skipping run", "job", job.Name)
		return nil, false
	case err != nil:
		if lock != nil {
			s.releaseLock(ctx, job.Name, lock)
		}
		s.logger.Warn("job lock acquisition failed", "job", job.Name, "error", err)
		return nil, false
	case lock == nil:
		s.logger.Warn("job lock acquisition failed", "job", job.Name, "error", "locker returned a nil lock")
		return nil, false
	default:
		return func() { s.releaseLock(ctx, job.Name, lock) }, true
	}
}

func (s *Scheduler) isAdmitted(ctx, admissionCtx context.Context) bool {
	return !s.admissionClosed.Load() && ctx.Err() == nil && (admissionCtx == nil || admissionCtx.Err() == nil)
}

// jobContext is the context a job runs in: ctx, which ends when Shutdown begins, or with
// WithRunContext one from the context of Run that ends with ctx too.
func (s *Scheduler) jobContext(ctx, runCtx context.Context) (context.Context, context.CancelFunc) {
	if !s.jobsInRunContext || runCtx == nil {
		return ctx, func() {}
	}
	jobCtx, cancel := context.WithCancelCause(runCtx)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	return jobCtx, func() {
		stop()
		cancel(nil)
	}
}

// beginRun counts a run in, for Shutdown to wait for, and returns the context of Run. It refuses a run
// once Shutdown has begun. The caller of a run that was not refused calls s.runs.Done at its end.
func (s *Scheduler) beginRun() (context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isStopping() {
		return nil, false
	}
	s.runs.Add(1)
	return s.runCtx, true
}

func (s *Scheduler) invoke(ctx context.Context, job Job) (runResult, time.Duration) {
	if job.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, job.Timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return runResult{status: RunStatusError, err: err}, 0
	}

	completed := make(chan callbackResult, 1)
	go func() {
		var result runResult
		var panicked *safe.Panic
		returned := false
		var startedAt time.Time
		defer func() {
			duration := time.Since(startedAt)
			switch {
			case panicked != nil:
				// Not the text of the value, which may quote private data.
				result = runResult{status: RunStatusPanic, err: fmt.Errorf("panic: %s", panicked.What())}
			case !returned: // runtime.Goexit
				result = runResult{status: RunStatusError, err: errJobExitedWithoutReturning}
			case result.err != nil:
				result.status = RunStatusError
			default:
				result.status = RunStatusSuccess
			}
			completed <- callbackResult{result: result, duration: duration, panicked: panicked}
		}()
		startedAt = time.Now()
		panicked = safe.Catch(func() { result.details, result.err = job.Fn(ctx) })
		returned = true
	}()
	completion := <-completed
	s.logCallbackResult(job, &completion)
	return completion.result, completion.duration
}

func (s *Scheduler) logCallbackResult(job Job, completion *callbackResult) {
	failures := s.countFailure(job.Name, completion.result.status)
	if failures == 0 {
		return
	}
	safe.Log(func() {
		switch {
		case completion.panicked != nil:
			s.logger.Error("job panicked", "job", job.Name, "failures", failures,
				"panic", completion.panicked.What(), "stack", safe.Sites(completion.panicked.Stack))
		case errors.Is(completion.result.err, errJobExitedWithoutReturning):
			s.logger.Error("job exited without returning", "job", job.Name, "failures", failures)
		default:
			s.logger.Error("job failed", "job", job.Name, "failures", failures, "error", completion.result.err)
		}
	})
}

// countFailure returns how many runs of the job have failed in a row, the one with this status included.
func (s *Scheduler) countFailure(name string, status RunStatus) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == RunStatusSuccess {
		delete(s.failures, name)
		return 0
	}
	s.failures[name]++
	return s.failures[name]
}

func (s *Scheduler) releaseLock(ctx context.Context, jobName string, lock gocron.Lock) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
	defer cancel()
	if err := lock.Unlock(unlockCtx); err != nil {
		s.logger.Warn("job lock release failed", "job", jobName, "error", err)
	}
}
