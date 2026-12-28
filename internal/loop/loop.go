// Package loop runs passes one after another with a wait between them. Package worker and
// scheduler.Poll are built on it.
package loop

import (
	"context"
	"fmt"
	"time"
)

// MinInterval is the shortest interval that CheckInterval accepts.
const MinInterval = time.Millisecond

// CheckInterval refuses an interval shorter than MinInterval.
func CheckInterval(d time.Duration) error {
	if d < MinInterval {
		return fmt.Errorf("interval must be at least %s", MinInterval)
	}
	return nil
}

// Run runs pass until ctx ends, and waits after each one for as long as it says, or until
// it receives from wake, which may be nil.
func Run(ctx context.Context, wake <-chan struct{}, pass func(ctx context.Context) (wait time.Duration)) {
	for ctx.Err() == nil {
		Wait(ctx, wake, pass(ctx))
	}
}

// Wait returns after d, when ctx ends, or when it receives from wake, which may be nil. If
// d is not positive it returns at once and receives nothing.
func Wait(ctx context.Context, wake <-chan struct{}, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-wake:
	case <-timer.C:
	}
}
