package scheduler

import (
	"context"
	"time"
)

const auditTimeout = 5 * time.Second

// AuditLogger records a job's start and outcome. The implementation owns its storage.
type AuditLogger interface {
	LogStart(ctx context.Context, jobName string, startedAt time.Time) (int64, error)
	LogFinish(ctx context.Context, id int64, status RunStatus, durationMs int64, errMsg string, details any) error
}

func (s *Scheduler) startAudit(ctx, admissionCtx context.Context, name string, startedAt time.Time) (int64, bool) {
	if s.audit == nil {
		return 0, false
	}

	auditCtx, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	if admissionCtx != nil {
		stopAdmission := context.AfterFunc(admissionCtx, cancel)
		defer stopAdmission()
		if admissionCtx.Err() != nil {
			cancel()
		}
	}
	id, err := s.audit.LogStart(auditCtx, name, startedAt)
	if err != nil {
		s.logger.Error("audit log start failed", "job", name, "error", err)
		return 0, false
	}
	return id, true
}

func (s *Scheduler) finishAudit(ctx context.Context, name string, id int64, result runResult, duration time.Duration) {
	// Persist the outcome even when job execution was canceled.
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()
	var message string
	if result.err != nil {
		message = result.err.Error()
	}
	err := s.audit.LogFinish(auditCtx, id, result.status, duration.Milliseconds(), message, result.details)
	if err != nil {
		s.logger.Error("audit log finish failed", "job", name, "error", err)
	}
}
