package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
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
	assert.Equal(t, "panic: a value of type string", audit.message)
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

// quoting is an error whose text, which quotes private data, nobody may ask for.
type quoting struct{ asked *bool }

func (e quoting) Error() string {
	*e.asked = true
	return "private"
}

func TestAuditOfAPanicSaysOnlyTheTypeOfItsValue(t *testing.T) {
	audit := &recordingAudit{}
	s := testScheduler(t, slog.New(slog.NewTextHandler(io.Discard, nil)), WithAuditLogger(audit))
	asked := false
	s.runJob(t.Context(), Job{Name: "quoting", Fn: func(context.Context) (any, error) { panic(quoting{&asked}) }})
	assert.Equal(t, RunStatusPanic, audit.status)
	assert.Equal(t, "panic: a value of type scheduler.quoting", audit.message)
	assert.False(t, asked)
}
