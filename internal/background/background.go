// Package background runs one function in the background, once, and stops it.
package background

import (
	"context"
	"fmt"
	"sync"
)

// Run is one run of a function. The zero value is ready for use.
type Run struct {
	mu      sync.Mutex
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{} // nil until Do
}

// Do runs the function and returns what it returns, unless Stop was called before. Its
// context ends with ctx and when Stop is called. what names the function in an error.
func (r *Run) Do(ctx context.Context, what string, run func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil
	}
	if r.done != nil {
		r.mu.Unlock()
		return fmt.Errorf("%s was run before", what)
	}
	r.cancel, r.done = cancel, make(chan struct{})
	r.mu.Unlock()

	defer close(r.done)
	return run(ctx)
}

// Stop ends the context of the function and waits for it to return, or for ctx to end.
func (r *Run) Stop(ctx context.Context, what string) error {
	r.mu.Lock()
	r.stopped = true
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	cancel()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s has not returned: %w", what, ctx.Err())
	}
}
