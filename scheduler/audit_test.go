package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func TestAuditAndMetrics(t *testing.T) {
	audit := &recordingAudit{}
	registry := prometheus.NewRegistry()
	s := testScheduler(t, testkit.QuietLogger(), WithAuditLogger(audit), WithMetrics(registry))
	require.NoError(t, s.PreRun(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.runJob(ctx, Job{Name: "panicking", Fn: func(context.Context) (any, error) {
		cancel()
		panic("failure")
	}})

	assert.Equal(t, "panicking", audit.name)
	assert.EqualValues(t, 1, audit.finishedID)
	assert.Equal(t, RunStatusPanic, audit.status)
	assert.Equal(t, "panic: failure", audit.message)
	require.NoError(t, audit.finishContextErr)

	s.runJob(context.Background(), Job{Name: "successful", Fn: noOp})
	assert.Equal(t, RunStatusSuccess, audit.status)
	metricFamilies, err := registry.Gather()
	require.NoError(t, err)
	const metricFamilyCount = 4
	assert.Len(t, metricFamilies, metricFamilyCount)
	for _, family := range metricFamilies {
		if family.GetName() == "scheduler_job_runs_total" {
			assert.Len(t, family.GetMetric(), 2)
			return
		}
	}
	t.Error("scheduler job run counter is missing")
}

func TestAuditStartErrorAllowsJob(t *testing.T) {
	audit := &recordingAudit{startErr: errors.New("audit unavailable")}
	s := testScheduler(t, testkit.QuietLogger(), WithAuditLogger(audit))
	var ran bool
	s.runJob(context.Background(), Job{Name: "test", Fn: func(context.Context) (any, error) {
		ran = true
		return nil, nil
	}})
	assert.True(t, ran)
	assert.Zero(t, audit.finishedID)
}

type recordingAudit struct {
	startErr         error
	name             string
	finishedID       int64
	status           RunStatus
	message          string
	finishContextErr error
}

func (a *recordingAudit) LogStart(_ context.Context, name string, _ time.Time) (int64, error) {
	a.name = name
	return 1, a.startErr
}

func (a *recordingAudit) LogFinish(ctx context.Context, id int64, status RunStatus, _ int64, msg string, _ any) error {
	a.finishedID = id
	a.status = status
	a.message = msg
	a.finishContextErr = ctx.Err()
	return nil
}

// onceReadable is an error whose text can be asked for once.
type onceReadable struct{ asked *int }

func (e onceReadable) Error() string {
	*e.asked++
	if *e.asked > 1 {
		runtime.Goexit()
	}
	return "boom"
}

// The text of a panic is taken once, so the log cannot spoil what the audit gets.
func TestAuditGetsThePanicThatTheLogCannotFormat(t *testing.T) {
	audit := &recordingAudit{}
	s := testScheduler(t, slog.New(slog.NewTextHandler(io.Discard, nil)), WithAuditLogger(audit))
	s.runJob(t.Context(), Job{Name: "once", Fn: func(context.Context) (any, error) { panic(onceReadable{new(int)}) }})
	assert.Equal(t, RunStatusPanic, audit.status)
	assert.Equal(t, "panic: boom", audit.message)
}

// exiting is an error whose text ends the goroutine that asks for it.
type exiting struct{}

func (exiting) Error() string { runtime.Goexit(); return "" }

func TestAPanicThatCannotBeFormattedStillEndsItsRun(t *testing.T) {
	audit := &recordingAudit{}
	s := testScheduler(t, slog.New(slog.NewTextHandler(io.Discard, nil)), WithAuditLogger(audit))
	s.runJob(t.Context(), Job{Name: "exiting", Fn: func(context.Context) (any, error) { panic(exiting{}) }})
	assert.Equal(t, RunStatusPanic, audit.status)
	assert.Equal(t, "panic: a value that cannot be formatted", audit.message)
}
