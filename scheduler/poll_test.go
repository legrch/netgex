package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

// quiet is how long a test watches for a step that must not come. A wrong
// wait shows up as an extra step; the check never depends on a step arriving
// within this time.
const quiet = 50 * time.Millisecond

type stepResult struct {
	worked bool
	err    error
}

// pollRun runs Poll on its own goroutine and reports each step it runs.
type pollRun struct {
	steps    chan int
	done     chan error
	mu       sync.Mutex
	reported []error
}

func startPoll(ctx context.Context, interval time.Duration, result func(step int) stepResult) *pollRun {
	const maxSteps = 100
	run := &pollRun{steps: make(chan int, maxSteps), done: make(chan error, 1)}
	count := 0
	go func() {
		run.done <- Poll(ctx, interval, func(context.Context) (bool, error) {
			count++
			run.steps <- count
			r := result(count)
			return r.worked, r.err
		}, func(err error) {
			run.mu.Lock()
			defer run.mu.Unlock()
			run.reported = append(run.reported, err)
		})
	}()
	return run
}

func (r *pollRun) errors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]error(nil), r.reported...)
}

func (r *pollRun) assertNoStep(t *testing.T) {
	t.Helper()
	select {
	case step := <-r.steps:
		t.Fatalf("step %d ran before the interval ended", step)
	case <-time.After(quiet):
	}
}

func TestPollRefusesAnIntervalBelowOneMillisecondAndANilStep(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second, time.Millisecond - time.Nanosecond} {
		stepped := false
		err := Poll(t.Context(), interval, func(context.Context) (bool, error) { stepped = true; return false, nil }, nil)
		require.EqualError(t, err, "interval must be at least 1ms", "interval %s", interval)
		assert.False(t, stepped)
	}
	require.EqualError(t, Poll(t.Context(), time.Second, nil, nil), "step is required")
}

func TestPollReturnsWithoutAStepWhenTheContextHasEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stepped := false
	require.NoError(t, Poll(ctx, time.Millisecond, func(context.Context) (bool, error) { stepped = true; return true, nil }, nil))
	assert.False(t, stepped)
}

func TestPollRunsAgainAtOnceAfterWork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The interval is an hour: only an immediate step reaches the third one.
	run := startPoll(ctx, time.Hour, func(step int) stepResult {
		if step == 3 {
			cancel()
		}
		return stepResult{worked: true}
	})
	require.NoError(t, testkit.Receive(t, run.done))
	assert.Len(t, run.steps, 3)
	assert.Empty(t, run.errors())
}

func TestPollWaitsTheIntervalAfterAnIdleOrFailedStep(t *testing.T) {
	failure := errors.New("step failed")
	for name, result := range map[string]stepResult{
		"idle":               {},
		"failed":             {err: failure},
		"worked, but failed": {worked: true, err: failure},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := startPoll(ctx, time.Hour, func(int) stepResult { return result })
			assert.Equal(t, 1, testkit.Receive(t, run.steps))
			run.assertNoStep(t)
			cancel()
			require.NoError(t, testkit.Receive(t, run.done), "the wait ends with the context")
			assert.Empty(t, run.steps)
			if result.err != nil {
				assert.Equal(t, []error{failure}, run.errors())
			} else {
				assert.Empty(t, run.errors())
			}
		})
	}
}

func TestPollRunsAgainAfterTheIntervalAndReportsEveryFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const last = 4
	failure := errors.New("step failed")
	run := startPoll(ctx, time.Millisecond, func(step int) stepResult {
		if step == last {
			cancel()
		}
		if step%2 == 0 {
			return stepResult{err: failure}
		}
		return stepResult{}
	})
	require.NoError(t, testkit.Receive(t, run.done))
	assert.Len(t, run.steps, last)
	// The cancellation did not cause the last step's failure, so it is
	// reported too, and no step follows it.
	assert.Equal(t, []error{failure, failure}, run.errors())
}

func TestPollDoesNotReportAFailureTheCancellationCaused(t *testing.T) {
	fence := errors.New("fence latched")
	cases := map[string]func(t *testing.T) (context.Context, func(context.Context) error){
		"canceled": func(t *testing.T) (context.Context, func(context.Context) error) {
			ctx, cancel := context.WithCancel(t.Context())
			return ctx, func(context.Context) error { cancel(); return context.Canceled }
		},
		"wrapped cancellation": func(t *testing.T) (context.Context, func(context.Context) error) {
			ctx, cancel := context.WithCancel(t.Context())
			return ctx, func(ctx context.Context) error { cancel(); return fmt.Errorf("claim: %w", ctx.Err()) }
		},
		"wrapped cause": func(t *testing.T) (context.Context, func(context.Context) error) {
			ctx, cancel := context.WithCancelCause(t.Context())
			return ctx, func(ctx context.Context) error { cancel(fence); return fmt.Errorf("claim: %w", context.Cause(ctx)) }
		},
		"deadline": func(t *testing.T) (context.Context, func(context.Context) error) {
			// Long enough for the first step to start on a busy machine.
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			t.Cleanup(cancel)
			return ctx, func(ctx context.Context) error { <-ctx.Done(); return fmt.Errorf("claim: %w", ctx.Err()) }
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, fail := build(t)
			run := startPoll(ctx, time.Hour, func(int) stepResult { return stepResult{err: fail(ctx)} })
			require.NoError(t, testkit.Receive(t, run.done))
			assert.Len(t, run.steps, 1)
			assert.Empty(t, run.errors())
		})
	}
}

func TestPollReportsAnUnrelatedFailureDuringShutdownAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	failure := errors.New("disk full")
	run := startPoll(ctx, time.Millisecond, func(int) stepResult {
		cancel()
		return stepResult{worked: true, err: failure}
	})
	require.NoError(t, testkit.Receive(t, run.done))
	assert.Len(t, run.steps, 1)
	assert.Equal(t, []error{failure}, run.errors())
}

func TestPollAcceptsANilOnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	steps := 0
	err := Poll(ctx, time.Millisecond, func(context.Context) (bool, error) {
		steps++
		if steps == 2 {
			cancel()
		}
		return false, errors.New("step failed")
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, steps)
}

func TestPollPassesItsContextToTheStep(t *testing.T) {
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "value"))
	var got any
	require.NoError(t, Poll(ctx, time.Millisecond, func(stepCtx context.Context) (bool, error) {
		got = stepCtx.Value(key{})
		cancel()
		return false, nil
	}, nil))
	assert.Equal(t, "value", got)
}
