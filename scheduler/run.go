package scheduler

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"
)

type runResult struct {
	details any
	err     error
	status  RunStatus
}

func (s *Scheduler) runJob(ctx context.Context, job Job) {
	if s.locker != nil {
		lock, err := s.locker.Lock(ctx, job.Name)
		switch {
		case errors.Is(err, ErrLocked):
			s.logger.Debug("job lock held, skipping run", "job", job.Name)
			return
		case err != nil:
			s.logger.Warn("job lock acquisition failed", "job", job.Name, "error", err)
			return
		}
		defer func() {
			if unlockErr := lock.Unlock(ctx); unlockErr != nil {
				s.logger.Warn("job lock release failed", "job", job.Name, "error", unlockErr)
			}
		}()
	}
	if ctx.Err() != nil {
		return
	}

	startedAt := time.Now()
	if s.metrics != nil {
		gauge := s.metrics.inProgress.WithLabelValues(job.Name)
		gauge.Inc()
		defer gauge.Dec()
	}
	runID, audited := s.startAudit(ctx, job.Name, startedAt)
	result := s.invoke(ctx, job)
	if audited {
		s.finishAudit(ctx, job.Name, runID, result, time.Since(startedAt))
	}
	if s.metrics != nil {
		s.metrics.record(job.Name, result.status, time.Since(startedAt))
	}
}

func (s *Scheduler) invoke(ctx context.Context, job Job) (result runResult) {
	defer func() {
		if value := recover(); value != nil {
			s.logger.Error("job panicked", "job", job.Name, "panic", value, "stack", string(debug.Stack()))
			result = runResult{status: RunStatusPanic, err: fmt.Errorf("panic: %v", value)}
		}
	}()

	if job.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, job.Timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return runResult{status: RunStatusError, err: err}
	}
	details, err := job.Fn(ctx)
	result = runResult{details: details, err: err, status: RunStatusSuccess}
	if err != nil {
		s.logger.Error("job failed", "job", job.Name, "error", err)
		result.status = RunStatusError
	}
	return result
}
