// Package worker runs a background job that works in passes, periodic or polling, until the
// server stops. A Worker can be passed directly to server.WithProcesses. The package brings
// in no other library. For a lock, a cron schedule, audit or metrics use package scheduler.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/legrch/netgex/internal/background"
	"github.com/legrch/netgex/internal/loop"
	"github.com/legrch/netgex/internal/safe"
)

// MinInterval is the shortest interval that a Worker accepts.
const MinInterval = loop.MinInterval

// Config describes a Worker. Name and Interval are required.
type Config struct {
	// Name is the name of the worker in the log and in errors.
	Name string

	// Interval is the time between two ticks of a periodic worker, and how long a polling
	// one waits when there is no work. It is also the wait after a failure. It must be at
	// least MinInterval.
	Interval time.Duration

	// InitialDelay is the wait before the first pass. Wake cuts it short, and a stop or End
	// ends it with no pass made. Zero starts the first pass at once.
	InitialDelay time.Duration

	// PassLimit ends the context of one pass after this time. Zero sets no limit. The error
	// that a pass then returns is a failure like any other.
	PassLimit time.Duration

	// DrainTimeout lets a pass under way finish when the worker is told to stop, by the server
	// or by Shutdown. No further pass starts then, but the context of this one, and of its
	// AfterPass, stays alive for up to this time, counted from the first of the two. PassLimit
	// goes on as before and may end the pass earlier. Zero ends the context at once. Shutdown
	// waits no longer than its own context, so keep this shorter than the time it is given.
	DrainTimeout time.Duration

	// End is a second end of the worker, beside the stop of the server: when it ends, a pass
	// under way sees its context end with the same cause, and no other follows. It means now:
	// DrainTimeout does not delay it, and it cuts short a drain that has begun. The server
	// goes on. Nil is none.
	End context.Context

	// RecoverPanic makes a panic of a pass the error of that pass, a *PanicError, and so a
	// failure like any other: the worker waits the interval and goes on. The worker logs every
	// such panic itself, once, at Error with its stack, before it calls Terminal and AfterPass,
	// also after it was told to stop. The log says what was panicked as PanicError.Error does,
	// without a text that may quote private data, and leaves the arguments of the calls out of
	// the stack. A panic of AfterPass, of Terminal or of End
	// still ends the program. runtime.Goexit in a pass is not a panic, and does what it does
	// without this setting: it ends the goroutine of Run, and with it the worker.
	RecoverPanic bool

	// Terminal reports whether no later pass can get over an error. The worker then stops,
	// and the server goes on. It is asked once for every error. Nil is never.
	Terminal func(err error) bool

	// AfterPass is called after every pass, before the wait for the next one, on the
	// goroutine of the passes. It decides what a failure means and how loud it is: the
	// worker itself logs none but a panic that RecoverPanic caught. ctx is the context of the
	// worker, without PassLimit. A worker without AfterPass says at its start that nobody
	// hears of its failures.
	AfterPass func(ctx context.Context, result Result)

	// Logger gets the start and the stop of the worker and what is wrong with its
	// configuration. Nil is slog.Default.
	Logger *slog.Logger
}

// Result is what became of one pass of a Worker.
type Result struct {
	// Err is the error of the pass, as it returned it.
	Err error

	// Failures is how many passes in a row have failed, this one included. It is 0 after a
	// pass that succeeded.
	Failures int

	// Recovered says that this pass succeeded and the one before it failed.
	Recovered bool

	// Ended says that the worker had been told to stop when the pass returned, also if the
	// pass then finished in its DrainTimeout, with a nil Err if it succeeded. An error is
	// then often only the end of the context, but it may be one that matters. Compare it with
	// context.Canceled by ==: errors.Is also finds that in an error joined to a real failure.
	Ended bool

	// Terminal says that Config.Terminal took Err for one that ends the worker.
	Terminal bool
}

// Worker is a process of a server that works in passes, one at a time, until the server
// stops. NewPeriodic and NewPolling create it in one of its two modes. Use a new one for
// every Run.
//
// The first pass starts at once, or after InitialDelay. After a pass that failed the worker
// always waits the whole interval, unless Wake is called. An error never stops the server,
// and stops the worker only if Terminal says so. No pass starts once the worker was told to
// stop, by the server, by Shutdown or by End, and Shutdown waits for the one under way.
//
// As with scheduler.Poll, a panic of a pass, or of a function of the configuration, is not
// recovered: it ends the program. RecoverPanic changes that for the pass. A job of a
// scheduler.Scheduler differs: its panic is always recovered, and its next run comes. A
// worker takes no lock and records no metrics, so it runs on every replica: use a
// scheduler.Scheduler for a Locker, a cron schedule, audit or metrics.
type Worker struct {
	cfg    Config
	mode   string
	pass   func(ctx context.Context) (worked bool, err error) // nil when none was given
	logger *slog.Logger
	once   background.Run
	wake   chan struct{} // holds one call of Wake until a pass starts

	failures int // in a row; only the goroutine of the passes uses it
}

const (
	modePeriodic = "periodic"
	modePolling  = "polling"
)

// NewPeriodic returns a worker that waits for its next tick after every pass. The ticks
// come at every interval from the first pass on, or from the one after a failure. Those
// that come during a pass are dropped. PreRun and Run refuse a wrong configuration.
//
//nolint:gocritic // the API takes a value
func NewPeriodic(cfg Config, pass func(ctx context.Context) error) *Worker {
	if pass == nil {
		return newWorker(&cfg, modePeriodic, nil)
	}
	return newWorker(&cfg, modePeriodic, func(ctx context.Context) (bool, error) { return false, pass(ctx) })
}

// NewPolling returns a worker that goes straight on after a pass that found work, and
// waits the interval after one that found none. PreRun and Run refuse a wrong
// configuration.
//
//nolint:gocritic // the API takes a value
func NewPolling(cfg Config, pass func(ctx context.Context) (worked bool, err error)) *Worker {
	return newWorker(&cfg, modePolling, pass)
}

func newWorker(cfg *Config, mode string, pass func(ctx context.Context) (bool, error)) *Worker {
	w := &Worker{cfg: *cfg, mode: mode, pass: pass, logger: cfg.Logger, wake: make(chan struct{}, 1)}
	if w.logger == nil {
		w.logger = slog.Default()
	}
	w.logger = safe.Logger(w.logger).With("component", "worker", "worker", cfg.Name)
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
	case w.cfg.InitialDelay < 0:
		err = errors.New("initial delay must be nonnegative")
	case w.cfg.PassLimit < 0:
		err = errors.New("pass limit must be nonnegative")
	case w.cfg.DrainTimeout < 0:
		err = errors.New("drain timeout must be nonnegative")
	default:
		err = loop.CheckInterval(w.cfg.Interval)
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

// Wake asks for a pass now. A waiting worker starts one at once, also in the wait after a
// failure. Calls during a pass are remembered as one, and one pass follows it directly,
// even if it failed. A pass answers every call made before it started, so failures alone
// never make passes follow each other without a wait; a pass, or an AfterPass, that always
// calls Wake does.
//
// The ticks of a periodic worker stay where they are: the extra pass comes in between, and
// those that come during it are dropped, as during any pass. Only after a failure do they
// begin anew, with the next pass, whatever started it.
//
// Wake never blocks and may be called from any goroutine. Before Run it adds no pass, but
// the first one then does not wait for InitialDelay. Once the worker was told to stop it
// does nothing.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default: // a call is remembered already
	}
}

// Shutdown starts no further pass, ends the context of the one under way, after DrainTimeout
// if there is one, and waits for it to return, or for ctx to end.
func (w *Worker) Shutdown(ctx context.Context) error { return w.once.Stop(ctx, w.what()) }

func (w *Worker) what() string { return fmt.Sprintf("worker %q", w.cfg.Name) }

// work makes the passes. server is the context of Run, and stop the one made from it that
// Shutdown ends.
func (w *Worker) work(server, stop context.Context) {
	// admit ends when no further pass may start, and ctx, that of the passes, no earlier.
	admit, halt := context.WithCancelCause(stop)
	defer halt(nil)
	ctx, cut := w.passContext(admit)
	defer cut(nil)
	endNow := func() {
		cause := context.Cause(w.cfg.End)
		halt(cause)
		cut(cause)
	}
	defer context.AfterFunc(w.cfg.End, endNow)()
	// ended asks both contexts of the application itself, as their end may reach admit a little
	// later, and asks admit last: their Err may take its time, and Shutdown may come meanwhile.
	ended := func() bool {
		if server.Err() != nil {
			halt(context.Cause(server))
		}
		if w.cfg.End.Err() != nil {
			endNow()
		}
		return admit.Err() != nil
	}

	w.logger.Info("worker started", "mode", w.mode, "interval", w.cfg.Interval)
	if w.cfg.AfterPass == nil {
		w.logger.Warn("worker has no AfterPass: nobody hears of its failures")
	}
	terminal := false
	var origin time.Time // of the ticks; zero until a pass sets it
	loop.Wait(admit, w.wake, w.cfg.InitialDelay)
	loop.Run(admit, w.wake, func(context.Context) time.Duration {
		// The one place that admits a pass. From here on it is under way: an end reaches it
		// through its context, and Shutdown waits for it.
		if ended() {
			return 0
		}
		select {
		case <-w.wake: // this pass answers it
		default:
		}
		if origin.IsZero() {
			origin = time.Now()
		}
		worked, err := w.runPass(ctx)
		terminal = w.report(ctx, err, ended())
		switch {
		case terminal:
			halt(nil)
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

// passContext returns the context of the passes. It ends with admit or, if there is a
// DrainTimeout, that much later, with the same cause and the values of admit.
func (w *Worker) passContext(admit context.Context) (context.Context, context.CancelCauseFunc) {
	if w.cfg.DrainTimeout == 0 {
		return context.WithCancelCause(admit)
	}
	ctx, cut := context.WithCancelCause(context.WithoutCancel(admit))
	context.AfterFunc(admit, func() {
		select {
		case <-time.After(w.cfg.DrainTimeout):
			cut(context.Cause(admit))
		case <-ctx.Done(): // End, or the worker has returned
		}
	})
	return ctx, cut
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
	if !w.cfg.RecoverPanic {
		return w.pass(ctx)
	}
	panicked := catchPanic(func() { worked, err = w.pass(ctx) })
	if panicked == nil {
		return worked, err
	}
	failures := w.failures + 1 // report counts this one
	safe.Log(func() {
		w.logger.Error("pass panicked", "failures", failures, "panic", panicked.what(), "stack", safe.Sites(panicked.Stack))
	})
	return false, panicked
}

// report tells AfterPass of a pass that returned err, and returns whether err is terminal.
func (w *Worker) report(ctx context.Context, err error, ended bool) (terminal bool) {
	result := Result{Err: err, Ended: ended}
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
