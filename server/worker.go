package server

import (
	"context"
	"fmt"
	"sync"

	"github.com/legrch/netgex/server/internal/errjoin"
)

// Worker is a Process made of one function. Create it with NewWorker, and use a new one
// for every Run of a server.
type Worker struct {
	name string
	run  func(ctx context.Context) error

	mu      sync.Mutex
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{} // nil until Run
}

var _ Process = (*Worker)(nil)

// NewWorker returns a Process that runs a function in the background, such as a loop of
// scheduler.Poll. Its context has the values of the one given to the server's Run and
// ends when the server begins to stop.
//
// An error the function returns before that stops the whole server: handle in the
// function what must not. A function that returns nil has done its work, and the server
// goes on. The stop waits for the function, for up to CLOSE_TIMEOUT, before it goes on
// to the processes given before the worker, so what the function uses may be one of
// them.
func NewWorker(name string, run func(ctx context.Context) error) *Worker {
	return &Worker{name: name, run: run}
}

// PreRun checks that there is a function to run.
func (w *Worker) PreRun(context.Context) error {
	if w.run == nil {
		return fmt.Errorf("worker %q has no function", w.name)
	}
	return nil
}

// Run runs the function, unless Shutdown was called before.
func (w *Worker) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return nil
	}
	if w.done != nil {
		w.mu.Unlock()
		return fmt.Errorf("worker %q was run before", w.name)
	}
	w.cancel, w.done = cancel, make(chan struct{})
	w.mu.Unlock()

	defer close(w.done)
	if err := w.run(ctx); err != nil {
		// Its text is asked for after the server has begun to stop
		return errjoin.Wrap(fmt.Sprintf("worker %q", w.name), err)
	}
	return nil
}

// Shutdown ends the context of the function and waits for it to return.
func (w *Worker) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	w.stopped = true
	cancel, done := w.cancel, w.done
	w.mu.Unlock()
	if done == nil {
		return nil
	}
	cancel()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("worker %q has not returned: %w", w.name, ctx.Err())
	}
}
