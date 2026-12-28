package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/worker"
)

// The old names are those of package worker, so values pass between the two.
var (
	_ *worker.Worker     = (*Worker)(nil)
	_ *worker.Config     = (*WorkerConfig)(nil)
	_ *worker.Result     = (*PassResult)(nil)
	_ *worker.PanicError = (*PanicError)(nil)
)

// A program written for the old names works as it did.
func TestWorkerUnderItsOldNames(t *testing.T) {
	for name, build := range map[string]func(cfg WorkerConfig, pass func() error) *Worker{
		"periodic": func(cfg WorkerConfig, pass func() error) *Worker {
			return NewPeriodic(cfg, func(context.Context) error { return pass() })
		},
		"polling": func(cfg WorkerConfig, pass func() error) *Worker {
			return NewPolling(cfg, func(context.Context) (bool, error) { return false, pass() })
		},
	} {
		t.Run(name, func(t *testing.T) {
			var results []PassResult
			cfg := WorkerConfig{
				Name: "sweep", Interval: MinInterval, PassLimit: time.Minute, DrainTimeout: time.Second,
				End: t.Context(), RecoverPanic: true, Logger: testkit.QuietLogger(),
				Terminal:  func(err error) bool { var panicked *PanicError; return errors.As(err, &panicked) },
				AfterPass: func(_ context.Context, result PassResult) { results = append(results, result) },
			}
			passes := 0
			w := build(cfg, func() error {
				passes++
				if passes == 2 {
					panic("boom")
				}
				return nil
			})
			require.NoError(t, w.PreRun(t.Context()))
			w.Wake()
			require.NoError(t, w.Run(t.Context()))
			require.NoError(t, w.Shutdown(t.Context()))
			require.Len(t, results, 2)
			assert.Equal(t, PassResult{}, results[0])
			assert.True(t, results[1].Terminal)
		})
	}
	require.EqualError(t, NewPeriodic(WorkerConfig{Name: "sweep", Interval: time.Second}, nil).PreRun(t.Context()),
		`worker "sweep": pass is required`)
}
