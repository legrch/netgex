package server

import (
	"context"
	"fmt"

	"github.com/legrch/netgex/internal/background"
	"github.com/legrch/netgex/server/internal/errjoin"
)

// Worker is a Process made of one function. Create it with NewWorker, and use a new one
// for every Run of a server.
type Worker struct {
	name string
	run  func(ctx context.Context) error
	once background.Run
}

var _ Process = (*Worker)(nil)

// NewWorker returns a Process that runs a function in the background. For one that works
// in passes there is scheduler.Worker. The context of the function has the values of the
// one given to the server's Run and ends when the server begins to stop.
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
		return fmt.Errorf("%s has no function", w.what())
	}
	return nil
}

// Run runs the function, unless Shutdown was called before.
func (w *Worker) Run(ctx context.Context) error {
	return w.once.Do(ctx, w.what(), func(ctx context.Context) error {
		if err := w.run(ctx); err != nil {
			// Its text is asked for after the server has begun to stop
			return errjoin.Wrap(w.what(), err)
		}
		return nil
	})
}

// Shutdown ends the context of the function and waits for it to return.
func (w *Worker) Shutdown(ctx context.Context) error { return w.once.Stop(ctx, w.what()) }

func (w *Worker) what() string { return fmt.Sprintf("worker %q", w.name) }
