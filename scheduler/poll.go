package scheduler

import (
	"context"
	"errors"
	"time"
)

// Poll runs step until ctx ends and then returns nil. After a step that
// reports work and no error it runs step again at once; after an idle or
// failed step it waits interval, or until ctx ends. A failure is passed to
// onError unless ctx had already ended when step returned (the cancellation
// caused it), and never ends the loop; onError may be nil. A step that always
// reports work runs back to back, so ctx is its only brake.
//
// Poll returns an error without calling step if interval is shorter than 1ms
// or step is nil. It runs on the caller's goroutine and does not recover
// panics, take locks or record metrics: run it on every replica only when
// step itself claims its work, and use a Scheduler job when the work needs a
// Locker.
func Poll(ctx context.Context, interval time.Duration, step func(ctx context.Context) (worked bool, err error), onError func(error)) error {
	if interval < time.Millisecond {
		return errors.New("interval must be at least 1ms")
	}
	if step == nil {
		return errors.New("step is required")
	}
	for ctx.Err() == nil {
		worked, err := step(ctx)
		if err != nil && onError != nil && ctx.Err() == nil {
			onError(err)
		}
		if err == nil && worked {
			continue
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	return nil
}
