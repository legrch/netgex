package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

var _ server.Process = (*Worker)(nil)

var errPass = errors.New("pass failed")

// workerRun is a worker in a synctest bubble, whose time passes only while it waits.
type workerRun struct {
	began   time.Time
	starts  []time.Duration // when each pass started
	results []PassResult
	done    chan error
	*Worker
}

type passFunc func(ctx context.Context, n int) (worked bool, err error)

// startWorker runs a worker with an interval of a minute. Its AfterPass records the results.
func startWorker(ctx context.Context, polling bool, cfg WorkerConfig, pass passFunc) *workerRun {
	r := &workerRun{began: time.Now(), done: make(chan error, 1)}
	cfg.Name, cfg.Interval = "sweep", time.Minute
	if cfg.Logger == nil {
		cfg.Logger = testkit.QuietLogger()
	}
	cfg.AfterPass = func(_ context.Context, result PassResult) { r.results = append(r.results, result) }
	counted := func(ctx context.Context) (bool, error) {
		r.starts = append(r.starts, time.Since(r.began))
		return pass(ctx, len(r.starts))
	}
	if polling {
		r.Worker = NewPolling(cfg, counted)
	} else {
		r.Worker = NewPeriodic(cfg, func(ctx context.Context) error { _, err := counted(ctx); return err })
	}
	go func() { r.done <- r.Run(ctx) }()
	return r
}

// stopAfter lets d pass and stops the worker.
func (r *workerRun) stopAfter(t *testing.T, d time.Duration) {
	t.Helper()
	time.Sleep(d)
	require.NoError(t, r.Shutdown(t.Context()))
	require.NoError(t, <-r.done)
}

func TestWorker_PeriodicWaitsForItsNextTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startWorker(t.Context(), false, WorkerConfig{}, func(_ context.Context, n int) (bool, error) {
			switch n {
			case 1:
				time.Sleep(20 * time.Second)
			case 2:
				time.Sleep(90 * time.Second) // the tick at 2m is dropped
			}
			return true, nil
		})
		r.stopAfter(t, 4*time.Minute+time.Second)
		assert.Equal(t, []time.Duration{0, time.Minute, 3 * time.Minute, 4 * time.Minute}, r.starts)
	})
}

func TestUntilNextTick(t *testing.T) {
	origin := time.Now()
	for _, tt := range []struct{ sinceOrigin, want time.Duration }{
		{0, time.Minute},
		{time.Second, 59 * time.Second},
		{time.Minute - 1, 1},
		{time.Minute, time.Minute}, // a tick that is now is not after now
		{time.Minute + 1, time.Minute - 1},
		{10*time.Minute + 20*time.Second, 40 * time.Second},
	} {
		assert.Equal(t, tt.want, untilNextTick(origin, origin.Add(tt.sinceOrigin), time.Minute), "%s after the origin", tt.sinceOrigin)
	}
}

// Every pass starts late, here by the second that End takes to answer, and the delays do
// not add up. The first pass after a failure begins new ticks.
func TestWorker_DelaysDoNotAddUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		end := errHook{t.Context(), func() { time.Sleep(time.Second) }}
		r := startWorker(t.Context(), false, WorkerConfig{End: end}, func(_ context.Context, n int) (bool, error) {
			if n == 3 {
				time.Sleep(10 * time.Second)
				return false, errPass
			}
			return false, nil
		})
		r.stopAfter(t, 330*time.Second)
		assert.Equal(t, []time.Duration{
			time.Second, 62 * time.Second, 122 * time.Second, // ticks at 1s, 61s and 121s
			194 * time.Second, 255 * time.Second, 315 * time.Second, // failed at 133s: ticks at 194s, 254s and 314s
		}, r.starts)
	})
}

func TestWorker_PollingGoesOnWhileThereIsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startWorker(t.Context(), true, WorkerConfig{}, func(_ context.Context, n int) (bool, error) {
			time.Sleep(time.Second)
			return n < 3, nil
		})
		r.stopAfter(t, 90*time.Second)
		assert.Equal(t, []time.Duration{0, time.Second, 2 * time.Second, 63 * time.Second}, r.starts)
	})
}

func TestWorker_WaitsTheWholeIntervalAfterAFailure(t *testing.T) {
	for name, polling := range map[string]bool{modePeriodic: false, modePolling: true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startWorker(t.Context(), polling, WorkerConfig{}, func(_ context.Context, n int) (bool, error) {
					time.Sleep(50 * time.Second)
					if n <= 2 {
						return true, errPass
					}
					return false, nil
				})
				r.stopAfter(t, 225*time.Second) // before a fourth pass of either mode ends
				assert.Equal(t, []time.Duration{0, 110 * time.Second, 220 * time.Second}, r.starts)
				require.Len(t, r.results, 3)
				assert.Equal(t, PassResult{Err: errPass, Failures: 1}, r.results[0])
				assert.Equal(t, PassResult{Err: errPass, Failures: 2}, r.results[1])
				assert.Equal(t, PassResult{Recovered: true, Ended: true}, r.results[2])
			})
		})
	}
}

func TestWorker_RecoveredIsSaidOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startWorker(t.Context(), false, WorkerConfig{}, func(_ context.Context, n int) (bool, error) {
			if n == 1 {
				return false, errPass
			}
			return false, nil
		})
		r.stopAfter(t, 150*time.Second)
		assert.Equal(t, []PassResult{{Err: errPass, Failures: 1}, {Recovered: true}, {}}, r.results)
	})
}

func TestWorker_PassLimitIsAFailureOfThePassAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startWorker(t.Context(), false, WorkerConfig{PassLimit: 5 * time.Second}, func(ctx context.Context, n int) (bool, error) {
			if n == 1 {
				<-ctx.Done()
			}
			return false, ctx.Err()
		})
		r.stopAfter(t, 70*time.Second)
		assert.Equal(t, []time.Duration{0, 65 * time.Second}, r.starts)
		assert.Equal(t, []PassResult{{Err: context.DeadlineExceeded, Failures: 1}, {Recovered: true}}, r.results)
	})
}

func TestWorker_StartsNoPassOnceItHasEnded(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tt := range map[string]struct {
		ctx context.Context
		end context.Context
	}{
		"context of Run": {ctx: ended},
		"End":            {ctx: t.Context(), end: ended},
	} {
		t.Run(name, func(t *testing.T) {
			r := startWorker(tt.ctx, true, WorkerConfig{End: tt.end}, func(context.Context, int) (bool, error) { return true, nil })
			require.NoError(t, testkit.Receive(t, r.done))
			assert.Empty(t, r.starts)
			assert.Empty(t, r.results)
		})
	}
}

// Both ends reach a pass under way, whose error is still told, and no other pass follows.
func TestWorker_EndDuringAPass(t *testing.T) {
	latched := errors.New("latched")
	for _, tt := range []struct {
		name      string
		stop      func(w *Worker, end context.CancelCauseFunc)
		wantCause error
	}{
		{"Shutdown", func(w *Worker, _ context.CancelCauseFunc) { _ = w.Shutdown(context.Background()) }, context.Canceled},
		{"End", func(_ *Worker, end context.CancelCauseFunc) { end(latched) }, latched},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				end, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				var cause error
				r := startWorker(t.Context(), true, WorkerConfig{End: end}, func(ctx context.Context, _ int) (bool, error) {
					<-ctx.Done()
					cause = context.Cause(ctx)
					return true, errPass
				})
				synctest.Wait()
				tt.stop(r.Worker, cancel)
				require.NoError(t, <-r.done)
				require.ErrorIs(t, cause, tt.wantCause)
				assert.Equal(t, []PassResult{{Err: errPass, Failures: 1, Ended: true}}, r.results)
			})
		})
	}
}

// errHook is a context that never ends, and calls a function when it is asked whether it has.
type errHook struct {
	context.Context
	asked func()
}

func (c errHook) Err() error { c.asked(); return nil }

// The stop comes after the worker began to look whether it may start a pass, and before
// the pass: it does not start.
func TestWorker_StopWhileAPassIsAdmitted(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, stop := range map[string]func(w *Worker, cancelRun func()){
		// With an ended context Shutdown stops the worker and does not wait for it
		"Shutdown":       func(w *Worker, _ func()) { _ = w.Shutdown(ended) },
		"context of Run": func(_ *Worker, cancelRun func()) { cancelRun() },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()
			passes := 0
			var w *Worker
			w = NewPolling(WorkerConfig{
				Name: "sweep", Interval: time.Hour, Logger: testkit.QuietLogger(),
				End: errHook{t.Context(), func() { stop(w, cancelRun) }},
			}, func(context.Context) (bool, error) { passes++; return true, nil })
			require.NoError(t, w.Run(ctx))
			assert.Zero(t, passes)
		})
	}
}

// A pass that ends the worker itself is back before the end has reached its context: no
// other pass starts, and the result says that the worker has ended.
func TestWorker_PassThatEndsTheWorker(t *testing.T) {
	const tries = 200 // the end arrives on another goroutine
	for range tries {
		end, cancel := context.WithCancel(t.Context())
		r := startWorker(t.Context(), true, WorkerConfig{End: end}, func(context.Context, int) (bool, error) {
			cancel()
			return true, nil
		})
		require.NoError(t, testkit.Receive(t, r.done))
		require.Equal(t, []PassResult{{Ended: true}}, r.results)
	}
}

func TestWorker_TerminalErrorStopsTheWorkerAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fatal := errors.New("fatal")
		cfg := WorkerConfig{Terminal: func(err error) bool { return errors.Is(err, fatal) }}
		r := startWorker(t.Context(), false, cfg, func(_ context.Context, n int) (bool, error) {
			if n == 1 {
				return false, errPass
			}
			return false, fatal
		})
		require.NoError(t, <-r.done, "an error would stop the server")
		assert.Equal(t, []PassResult{{Err: errPass, Failures: 1}, {Err: fatal, Failures: 2, Terminal: true}}, r.results)
		require.NoError(t, r.Shutdown(t.Context()))
	})
}

func TestWorker_ShutdownGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startWorker(t.Context(), false, WorkerConfig{}, func(context.Context, int) (bool, error) {
			time.Sleep(time.Hour)
			return false, nil
		})
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := r.Shutdown(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, `worker "sweep" has not returned`)
		require.NoError(t, <-r.done)
	})
}

func TestWorker_RefusesAWrongConfiguration(t *testing.T) {
	pass := func(context.Context) error { t.Error("it ran"); return nil }
	good := WorkerConfig{Name: "sweep", Interval: MinInterval}
	for want, worker := range map[string]*Worker{
		`worker "": name is required`:                    NewPeriodic(WorkerConfig{Interval: time.Second}, pass),
		`worker "sweep": interval must be at least 1ms`:  NewPeriodic(WorkerConfig{Name: "sweep", Interval: MinInterval - 1}, pass),
		`worker "sweep": pass limit must be nonnegative`: NewPeriodic(WorkerConfig{Name: "sweep", Interval: time.Second, PassLimit: -1}, pass),
		`worker "sweep": pass is required`:               NewPeriodic(good, nil),
	} {
		require.EqualError(t, worker.PreRun(t.Context()), want)
		require.EqualError(t, worker.Run(t.Context()), want)
		require.NoError(t, worker.Shutdown(t.Context()))
	}
	require.EqualError(t, NewPolling(good, nil).PreRun(t.Context()), `worker "sweep": pass is required`)
	require.NoError(t, NewPeriodic(good, pass).PreRun(t.Context()))
}

func TestWorker_RunsOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := startWorker(ctx, false, WorkerConfig{}, func(context.Context, int) (bool, error) { cancel(); return false, nil })
	require.NoError(t, testkit.Receive(t, r.done))
	require.EqualError(t, r.Run(t.Context()), `worker "sweep" was run before`)
}

// Like Poll, a worker does not hide a panic.
func TestWorker_DoesNotRecoverAPanic(t *testing.T) {
	w := NewPeriodic(WorkerConfig{Name: "sweep", Interval: time.Second, Logger: testkit.QuietLogger()},
		func(context.Context) error { panic("boom") })
	assert.PanicsWithValue(t, "boom", func() { _ = w.Run(t.Context()) })
	require.NoError(t, w.Shutdown(t.Context()), "it has returned")
}

// The log has the start, the stop and its reason, and never the error of a pass.
func TestWorker_Log(t *testing.T) {
	for _, tt := range []struct{ name, reason string }{
		{"terminal", `"terminal error"`},
		{"shutdown", "shutdown"},
		{"end", `"end of its context"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			end, endNow := context.WithCancel(t.Context())
			defer endNow()
			w := NewPeriodic(WorkerConfig{
				Name: "sweep", Interval: time.Hour, End: end, Logger: slog.New(slog.NewTextHandler(&out, nil)),
				Terminal: func(error) bool { return tt.name == "terminal" },
			}, func(context.Context) error {
				switch tt.name {
				case "shutdown":
					cancel()
				case "end":
					endNow()
				}
				return errPass
			})
			require.NoError(t, w.Run(ctx))
			assert.Contains(t, out.String(), `msg="worker started" component=scheduler worker=sweep mode=periodic interval=1h0m0s`)
			assert.Contains(t, out.String(), "worker has no AfterPass")
			assert.Contains(t, out.String(), `msg="worker stopped" component=scheduler worker=sweep reason=`+tt.reason)
			assert.NotContains(t, out.String(), errPass.Error())
		})
	}
}

func TestWorker_AfterPassHasTheContextOfTheWorker(t *testing.T) {
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "value"))
	defer cancel()
	var value any
	var limited bool
	w := NewPeriodic(WorkerConfig{
		Name: "sweep", Interval: time.Hour, PassLimit: time.Minute, // no Logger: the default one
		AfterPass: func(ctx context.Context, _ PassResult) {
			value = ctx.Value(key{})
			_, limited = ctx.Deadline()
			cancel()
		},
	}, func(context.Context) error { return nil })
	require.NoError(t, w.Run(ctx))
	assert.Equal(t, "value", value)
	assert.False(t, limited, "the limit is that of the pass")
}
