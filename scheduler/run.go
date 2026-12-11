package scheduler

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/go-co-op/gocron/v2"
)

type runResult struct {
	details any
	err     error
	status  RunStatus
}

const unlockTimeout = 5 * time.Second

func (s *Scheduler) runJob(ctx context.Context, job Job) {
	if s.admissionClosed.Load() {
		return
	}
	if s.locker != nil {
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
			return
		case err != nil:
			if lock != nil {
				s.releaseLock(ctx, job.Name, lock)
			}
			s.logger.Warn("job lock acquisition failed", "job", job.Name, "error", err)
			return
		case lock == nil:
			s.logger.Warn("job lock acquisition failed", "job", job.Name, "error", "locker returned a nil lock")
			return
		}
		defer s.releaseLock(ctx, job.Name, lock)
	}
	if s.admissionClosed.Load() || ctx.Err() != nil {
		return
	}

	startedAt := time.Now()
	if s.metrics != nil {
		gauge := s.metrics.inProgress.WithLabelValues(job.Name)
		gauge.Inc()
		defer gauge.Dec()
	}
	if s.admissionClosed.Load() || ctx.Err() != nil {
		return
	}
	// Once the audit start is written the run always finishes, so no audit row is left open.
	runID, audited := s.startAudit(ctx, job.Name, startedAt)
	result, duration := s.invoke(ctx, job)
	if audited {
		s.finishAudit(ctx, job.Name, runID, result, duration)
	}
	if s.metrics != nil {
		s.metrics.record(job.Name, result.status, duration)
	}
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

	type callbackResult struct {
		result   runResult
		duration time.Duration
	}
	completed := make(chan callbackResult, 1)
	go func() {
		var result runResult
		returned := false
		var startedAt time.Time
		defer func() {
			duration := time.Since(startedAt)
			if value := recover(); value != nil {
				s.logger.Error("job panicked", "job", job.Name, "panic", value, "stack", string(debug.Stack()))
				result = runResult{status: RunStatusPanic, err: fmt.Errorf("panic: %v", value)}
			} else if !returned {
				result = runResult{status: RunStatusError, err: errors.New("job exited without returning")}
				s.logger.Error("job exited without returning", "job", job.Name)
			} else if result.err != nil {
				s.logger.Error("job failed", "job", job.Name, "error", result.err)
				result.status = RunStatusError
			} else {
				result.status = RunStatusSuccess
			}
			completed <- callbackResult{result: result, duration: duration}
		}()
		startedAt = time.Now()
		result.details, result.err = job.Fn(ctx)
		returned = true
	}()
	result := <-completed
	return result.result, result.duration
}

func (s *Scheduler) releaseLock(ctx context.Context, jobName string, lock gocron.Lock) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
	defer cancel()
	if err := lock.Unlock(unlockCtx); err != nil {
		s.logger.Warn("job lock release failed", "job", jobName, "error", err)
	}
}
