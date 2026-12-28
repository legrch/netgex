package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/legrch/netgex/internal/background"
	"github.com/legrch/netgex/internal/safe"
)

// WorkerConfig describes a Worker. Name and Interval are required.
type WorkerConfig struct {
	// Name is the name of the worker in the log and in errors.
	Name string

	// Interval is the time between two ticks of a periodic worker, and how long a polling
	// one waits when there is no work. It is also the wait after a failure. It must be at
	// least MinInterval.
	Interval time.Duration

	// PassLimit ends the context of one pass after this time. Zero sets no limit. The error
	// that a pass then returns is a failure like any other.
	PassLimit time.Duration

	// End is a second end of the worker, beside the stop of the server: when it ends, a pass
	// under way sees its context end with the same cause, and no other follows. The server
	// goes on. Nil is none.
	End context.Context

	// Terminal reports whether no later pass can get over an error. The worker then stops,
	// and the server goes on. It is asked once for every error. Nil is never.
	Terminal func(err error) bool

	// AfterPass is called after every pass, before the wait for the next one, on the
	// goroutine of the passes. It decides what a failure means and how loud it is: the
	// worker itself does not log one. ctx is the context of the worker, without PassLimit.
	// A worker without AfterPass says at its start that nobody hears of its failures.
	AfterPass func(ctx context.Context, result PassResult)

	// Logger gets the start and the stop of the worker and what is wrong with its
	// configuration. Nil is slog.Default.
	Logger *slog.Logger
}

// PassResult is what became of one pass of a Worker.
type PassResult struct {
	// Err is the error of the pass, as it returned it.
	Err error

	// Failures is how many passes in a row have failed, this one included. It is 0 after a
	// pass that succeeded.
	Failures int

	// Recovered says that this pass succeeded and the one before it failed.
	Recovered bool

	// Ended says that the worker had been told to stop when the pass returned. An error is
	// then often only the end of the context, but it may be one that matters. Compare it with
	// context.Canceled by ==: errors.Is also finds that in an error joined to a real failure.
	Ended bool

	// Terminal says that WorkerConfig.Terminal took Err for one that ends the worker.
	Terminal bool
}

// Worker is a process of a server that works in passes, one at a time, until the server
// stops. NewPeriodic and NewPolling create it in one of its two modes. Use a new one for
// every Run.
//
// The first pass starts at once. After a pass that failed the worker always waits the
// whole interval. An error never stops the server, and stops the worker only if Terminal
// says so. No pass starts once the worker was told to stop, by the server, by Shutdown or
// by End, and Shutdown waits for the one under way.
//
// As with Poll, a panic of a pass, or of a function of the configuration, is not
// recovered: it ends the program. A job of a Scheduler, whose panic is logged and whose
// next run comes, differs in that. A worker takes no lock and records no metrics, so it
// runs on every replica: use a Scheduler for a Locker, a cron schedule, audit or metrics.
type Worker struct {
	cfg    WorkerConfig
	mode   string
	pass   func(ctx context.Context) (worked bool, err error) // nil when none was given
	logger *slog.Logger
	once   background.Run

	failures int // in a row; only the goroutine of the passes uses it
}

const (
	modePeriodic = "periodic"
	modePolling  = "polling"
)

// NewPeriodic returns a worker that waits for its next tick after every pass. The ticks
// come at every interval from the first pass on, or from the one after a failure. Those
// that come during a pass are dropped. PreRun and Run refuse a wrong configuration.
func NewPeriodic(cfg WorkerConfig, pass func(ctx context.Context) error) *Worker {
	if pass == nil {
		return newWorker(&cfg, modePeriodic, nil)
	}
	return newWorker(&cfg, modePeriodic, func(ctx context.Context) (bool, error) { return false, pass(ctx) })
}

// NewPolling returns a worker that goes straight on after a pass that found work, and
// waits the interval after one that found none. PreRun and Run refuse a wrong
// configuration.
func NewPolling(cfg WorkerConfig, pass func(ctx context.Context) (worked bool, err error)) *Worker {
	return newWorker(&cfg, modePolling, pass)
}

func newWorker(cfg *WorkerConfig, mode string, pass func(ctx context.Context) (bool, error)) *Worker {
	w := &Worker{cfg: *cfg, mode: mode, pass: pass, logger: cfg.Logger}
	if w.logger == nil {
		w.logger = slog.Default()
	}
	w.logger = safe.Logger(w.logger).With("component", "scheduler", "worker", cfg.Name)
	if w.cfg.End == nil {
		w.cfg.End = context.Background()
	}
	return w
}

// PreRun checks the configuration.
func (w *Worker) PreRun(context.Context) error {
	var err error
	switch {
	case w.cfg.Name == "":
		err = errors.New("name is required")
	case w.pass == nil:
		err = errors.New("pass is required")
	case w.cfg.PassLimit < 0:
		err = errors.New("pass limit must be nonnegative")
	default:
		err = checkInterval(w.cfg.Interval)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", w.what(), err)
	}
	return nil
}

// Run makes passes until ctx or End ends, Shutdown is called or a failure is terminal, and
// then returns nil. It returns an error only for a wrong configuration and a second Run.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.PreRun(ctx); err != nil {
		return err
	}
	return w.once.Do(ctx, w.what(), func(stop context.Context) error {
		w.work(ctx, stop)
		return nil
	})
}

// Shutdown starts no further pass, ends the context of the one under way and waits for it
// to return, or for ctx to end.
func (w *Worker) Shutdown(ctx context.Context) error { return w.once.Stop(ctx, w.what()) }

func (w *Worker) what() string { return fmt.Sprintf("worker %q", w.cfg.Name) }

// work makes the passes. server is the context of Run, and stop the one made from it that
// Shutdown ends.
func (w *Worker) work(server, stop context.Context) {
	ctx, cancel := context.WithCancelCause(stop)
	defer cancel(nil)
	defer context.AfterFunc(w.cfg.End, func() { cancel(context.Cause(w.cfg.End)) })()
	// ended asks both contexts of the application itself, as their end may reach ctx a little
	// later, and asks ctx last: their Err may take its time, and Shutdown may come meanwhile.
	ended := func() bool {
		for _, end := range []context.Context{server, w.cfg.End} {
			if end.Err() != nil {
				cancel(context.Cause(end))
			}
		}
		return ctx.Err() != nil
	}

	w.logger.Info("worker started", "mode", w.mode, "interval", w.cfg.Interval)
	if w.cfg.AfterPass == nil {
		w.logger.Warn("worker has no AfterPass: nobody hears of its failures")
	}
	terminal := false
	var origin time.Time // of the ticks; zero until a pass sets it
	loop(ctx, func(ctx context.Context) time.Duration {
		// The one place that admits a pass. From here on it is under way: an end reaches it
		// through its context, and Shutdown waits for it.
		if ended() {
			return 0
		}
		if origin.IsZero() {
			origin = time.Now()
		}
		worked, err := w.runPass(ctx)
		terminal = w.report(ctx, err, ended())
		switch {
		case terminal:
			cancel(nil)
			return 0
		case err != nil:
			origin = time.Time{}
			return w.cfg.Interval
		case worked:
			return 0
		case w.mode == modePeriodic:
			return untilNextTick(origin, time.Now(), w.cfg.Interval)
		default:
			return w.cfg.Interval
		}
	})
	w.logger.Info("worker stopped", "reason", stopReason(terminal, server.Err() != nil || stop.Err() != nil))
}

// untilNextTick is the time from now to the first tick after it. The ticks come at every
// interval from origin on, whenever the passes between them really started, so that the
// delays of the timers do not add up.
func untilNextTick(origin, now time.Time, interval time.Duration) time.Duration {
	return interval - now.Sub(origin)%interval
}

func (w *Worker) runPass(ctx context.Context) (worked bool, err error) {
	if w.cfg.PassLimit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, w.cfg.PassLimit)
		defer cancel()
	}
	return w.pass(ctx)
}

// report tells AfterPass of a pass that returned err, and returns whether err is terminal.
func (w *Worker) report(ctx context.Context, err error, ended bool) (terminal bool) {
	result := PassResult{Err: err, Ended: ended}
	if err != nil {
		w.failures++
		result.Terminal = w.cfg.Terminal != nil && w.cfg.Terminal(err)
	} else {
		result.Recovered = w.failures > 0
		w.failures = 0
	}
	result.Failures = w.failures
	if w.cfg.AfterPass != nil {
		w.cfg.AfterPass(ctx, result)
	}
	return result.Terminal
}

func stopReason(terminal, shutdown bool) string {
	switch {
	case terminal:
		return "terminal error"
	case shutdown:
		return "shutdown"
	default:
		return "end of its context"
	}
}
