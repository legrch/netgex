package scheduler

import (
	"context"
	"errors"
	"time"

	"github.com/go-co-op/gocron/v2"
)

// JobFunc runs one iteration of a job and returns optional audit details.
type JobFunc func(ctx context.Context) (details any, err error)

// Schedule defines when a job runs. Construct it with Cron or Every.
type Schedule struct {
	build    func() (gocron.JobDefinition, []gocron.JobOption)
	validate func(*time.Location, time.Time) error
}

// Cron creates a schedule from a five-field cron expression.
func Cron(expr string) Schedule {
	return Schedule{build: func() (gocron.JobDefinition, []gocron.JobOption) {
		return gocron.CronJob(expr, false), []gocron.JobOption{gocron.WithCronImplementation(&cronSchedule{})}
	}, validate: func(loc *time.Location, now time.Time) error {
		return (&cronSchedule{}).IsValid(expr, loc, now)
	}}
}

// Every creates a fixed-duration schedule. Intervals must be at least 1ms.
func Every(d time.Duration) Schedule {
	return Schedule{build: func() (gocron.JobDefinition, []gocron.JobOption) {
		return gocron.DurationJob(d), nil
	}, validate: func(*time.Location, time.Time) error {
		if d < time.Millisecond {
			return errors.New("interval must be at least 1ms")
		}
		return nil
	}}
}

// Job describes a periodic task. Each field is copied when AddJob is called.
type Job struct {
	Name       string
	Schedule   Schedule
	Fn         JobFunc
	RunOnStart bool

	// Timeout cancels Fn's context after this duration. Zero disables the per-run deadline.
	Timeout time.Duration

	// LockID must be nonzero and unique per job when a Locker is configured.
	// Use the same ID for the same job on every replica.
	LockID int64
}

// RunStatus is the outcome of a job execution.
type RunStatus string

const (
	RunStatusSuccess RunStatus = "success"
	RunStatusError   RunStatus = "error"
	RunStatusPanic   RunStatus = "panic"
)
