// Package readiness answers whether the server can take traffic, by the checks of the
// application.
package readiness

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/legrch/netgex/internal/safe"
)

const (
	// Timeout is how long one run of the checks may take.
	Timeout = 2 * time.Second
	// TTL is how long the answer of a run is given again.
	TTL = 1500 * time.Millisecond
)

var (
	errStillRunning = errors.New("the previous check has not returned yet")
	errNoReturn     = errors.New("the check ended its goroutine without returning")
)

// Check is one thing the application needs to take traffic.
type Check struct {
	Name string
	Run  func(ctx context.Context) error
}

// Readiness runs the checks, at most once for all callers that ask at a time.
type Readiness struct {
	logger *slog.Logger
	checks []*check
	now    func() time.Time

	// ctx ends with Stop, and with it that of every check
	ctx  context.Context
	stop context.CancelFunc

	mu     sync.Mutex // Stop holds it, so no run starts after it
	last   *run
	active sync.WaitGroup // the runs, and the checks that outlive them
}

// check is a Check that never runs twice at a time, also when it outlives its run.
type check struct {
	Check
	running atomic.Bool
}

// run is one run of all the checks. The fields are set before done is closed.
type run struct {
	done  chan struct{}
	ready bool
	at    time.Time
}

type result struct {
	index int
	err   error
}

// New returns a Readiness that writes the causes of a failure to the logger, which
// must survive a panic of its handler.
func New(logger *slog.Logger, checks ...Check) *Readiness {
	r := &Readiness{logger: logger, now: time.Now}
	r.ctx, r.stop = context.WithCancel(context.Background())
	for _, c := range checks {
		r.checks = append(r.checks, &check{Check: c})
	}
	return r
}

// Stop makes every answer from now on, also to those who wait for one, a no, and ends
// the context of the checks that run.
func (r *Readiness) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stop()
}

// PreRun makes a Readiness a process of the server, for its Shutdown.
func (*Readiness) PreRun(context.Context) error { return nil }

// Run makes a Readiness a process of the server, for its Shutdown.
func (*Readiness) Run(context.Context) error { return nil }

// Shutdown waits for the checks that still run, so that what they use can be closed
// after it. One that ignores its context is waited for no longer than Timeout.
func (r *Readiness) Shutdown(ctx context.Context) error {
	r.Stop()
	done := make(chan struct{})
	go func() {
		r.active.Wait()
		close(done)
	}()
	timer := time.NewTimer(Timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	case <-timer.C:
	}
	for _, c := range r.checks {
		if c.running.Load() {
			r.logger.Warn("a readiness check is still running after the stop", "check", c.Name)
		}
	}
	return nil
}

// Ready reports whether every check passes. The checks do not run in ctx: it only ends
// the wait of this caller, as others may wait for the same run.
func (r *Readiness) Ready(ctx context.Context) bool {
	current := r.current()
	if current == nil {
		return false
	}
	select {
	case <-current.done:
		return current.ready && r.ctx.Err() == nil
	case <-r.ctx.Done():
		return false
	case <-ctx.Done():
		return false
	}
}

// current returns the run under way or a recent one, and starts one if there is none.
// It returns nil after Stop.
func (r *Readiness) current() *run {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return nil
	}
	if r.last != nil {
		select {
		case <-r.last.done:
			if r.now().Sub(r.last.at) < TTL {
				return r.last
			}
		default:
			return r.last
		}
	}
	previous := r.last
	r.last = &run{done: make(chan struct{})}
	current := r.last
	r.active.Go(func() { r.do(current, previous) })
	return current
}

func (r *Readiness) do(current, previous *run) {
	failed := r.failures()
	current.ready, current.at = len(failed) == 0, r.now()
	close(current.done)

	// A check that the stop has ended has not failed
	if r.ctx.Err() != nil {
		return
	}
	// Logged after the answer is given: the handler is code of the application
	for i, err := range failed {
		r.logger.Warn("not ready", "check", r.checks[i].Name, "error", err)
	}
	if current.ready && previous != nil && !previous.ready {
		r.logger.Info("ready again")
	}
}

// failures runs the checks at the same time and returns the errors by the index of the
// check. A check that ignores its context is not waited for.
func (r *Readiness) failures() map[int]error {
	ctx, cancel := context.WithTimeout(r.ctx, Timeout)
	defer cancel()

	failed := make(map[int]error)
	results := make(chan result, len(r.checks))
	for i, c := range r.checks {
		failed[i] = fmt.Errorf("no answer in %s", Timeout)
		if !c.running.CompareAndSwap(false, true) {
			results <- result{i, errStillRunning}
			continue
		}
		r.active.Go(func() { r.runCheck(ctx, i, c, results) })
	}
	for range r.checks {
		select {
		case got := <-results:
			if failed[got.index] = got.err; got.err == nil {
				delete(failed, got.index)
			}
		case <-ctx.Done():
			return failed
		}
	}
	return failed
}

func (r *Readiness) runCheck(ctx context.Context, i int, c *check, results chan<- result) {
	err := errNoReturn
	defer func() {
		if err == nil { // the time counts, and not when somebody looks at the result
			err = ctx.Err()
		}
		c.running.Store(false)
		results <- result{i, err}
	}()
	safe.Call(func() { err = c.Run(ctx) }, func(p any, stack []byte) {
		err = fmt.Errorf("the check panicked: %v", p)
		r.logger.Error("a readiness check panicked", "check", c.Name, "panic", p, "stack", string(stack))
	})
}

// ServeHTTP answers with the status and nothing else: whoever reaches the gateway may
// ask, and the causes are for the log.
func (r *Readiness) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	code, body := http.StatusOK, `{"status":"ready"}`
	if !r.Ready(req.Context()) {
		code, body = http.StatusServiceUnavailable, `{"status":"unavailable"}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body + "\n"))
}
