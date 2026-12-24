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

	mu      sync.Mutex
	last    *run
	stopped chan struct{}
	stop    sync.Once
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
	r := &Readiness{logger: logger, now: time.Now, stopped: make(chan struct{})}
	for _, c := range checks {
		r.checks = append(r.checks, &check{Check: c})
	}
	return r
}

// Stop makes every answer from now on, also to those who wait for one, a no.
func (r *Readiness) Stop() { r.stop.Do(func() { close(r.stopped) }) }

// Ready reports whether every check passes. The checks do not run in ctx: it only ends
// the wait of this caller, as others may wait for the same run.
func (r *Readiness) Ready(ctx context.Context) bool {
	if r.isStopped() {
		return false
	}
	current := r.current()
	select {
	case <-current.done:
		return current.ready && !r.isStopped()
	case <-r.stopped:
		return false
	case <-ctx.Done():
		return false
	}
}

func (r *Readiness) isStopped() bool {
	select {
	case <-r.stopped:
		return true
	default:
		return false
	}
}

// current returns the run under way or a recent one, and starts one if there is none.
func (r *Readiness) current() *run {
	r.mu.Lock()
	defer r.mu.Unlock()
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
	go r.do(r.last, previous)
	return r.last
}

func (r *Readiness) do(current, previous *run) {
	failed := r.failures()
	current.ready, current.at = len(failed) == 0, r.now()
	close(current.done)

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
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	failed := make(map[int]error)
	results := make(chan result, len(r.checks))
	for i, c := range r.checks {
		failed[i] = fmt.Errorf("no answer in %s", Timeout)
		if !c.running.CompareAndSwap(false, true) {
			results <- result{i, errStillRunning}
			continue
		}
		go func() { r.runCheck(ctx, i, c, results) }()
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
