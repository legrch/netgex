package scheduler

import (
	"context"
	"errors"
	"time"

	"github.com/legrch/netgex/internal/loop"
)

// MinInterval is the shortest interval that Every and Poll accept.
const MinInterval = loop.MinInterval

// Poll runs step until ctx ends and then returns nil. After a step that
// reports work and no error it runs step again at once; after an idle or
// failed step it waits interval, or until ctx ends. A failure is passed to
// onError, which may be nil, and never ends the loop. The one failure left
// out is one the end of ctx caused: ctx had ended when step returned and the
// error matches ctx.Err() or context.Cause(ctx) with errors.Is. Any other
// failure is reported even during shutdown, and no step follows it. A step
// that always reports work runs back to back, so ctx is its only brake.
//
// Poll returns an error without calling step if interval is shorter than MinInterval
// or step is nil. It runs on the caller's goroutine and does not recover
// panics, take locks or record metrics: run it on every replica only when
// step itself claims its work, and use a Scheduler job when the work needs a
// Locker.
func Poll(ctx context.Context, interval time.Duration, step func(ctx context.Context) (worked bool, err error), onError func(error)) error {
	if err := loop.CheckInterval(interval); err != nil {
		return err
	}
	if step == nil {
		return errors.New("step is required")
	}
	loop.Run(ctx, nil, func(ctx context.Context) time.Duration {
		worked, err := step(ctx)
		if err != nil && onError != nil && !endedBy(ctx, err) {
			onError(err)
		}
		if err == nil && worked {
			return 0
		}
		return interval
	})
	return nil
}

// endedBy reports whether err is the end of ctx: ctx has ended and err is its
// error or the cause it was canceled with.
func endedBy(ctx context.Context, err error) bool {
	ended := ctx.Err()
	return ended != nil && (errors.Is(err, ended) || errors.Is(err, context.Cause(ctx)))
}
