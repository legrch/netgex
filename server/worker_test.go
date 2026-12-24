package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorker_StopWaitsForTheFunction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		finished := false
		w := NewWorker("sweep", func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(time.Second)
			finished = true
			return nil
		})
		require.NoError(t, w.PreRun(t.Context()))
		done := make(chan error, 1)
		go func() { done <- w.Run(t.Context()) }()
		synctest.Wait()

		require.NoError(t, w.Shutdown(t.Context()))
		assert.True(t, finished)
		require.NoError(t, <-done)
		require.NoError(t, w.Shutdown(t.Context()), "a second stop is harmless")
	})
}

func TestWorker_StopGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		w := NewWorker("sweep", func(context.Context) error { <-release; return nil })
		go func() { _ = w.Run(t.Context()) }()
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := w.Shutdown(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, `worker "sweep" has not returned`)
		close(release)
	})
}

func TestWorker_Errors(t *testing.T) {
	broken := errors.New("broken")
	w := NewWorker("sweep", func(context.Context) error { return broken })
	err := w.Run(t.Context())
	require.ErrorIs(t, err, broken)
	require.EqualError(t, err, `worker "sweep": broken`)
	require.EqualError(t, w.Run(t.Context()), `worker "sweep" was run before`)
	require.NoError(t, w.Shutdown(t.Context()))

	require.EqualError(t, NewWorker("empty", nil).PreRun(t.Context()), `worker "empty" has no function`)
}

// The server stops what it has prepared when a later process fails to prepare, and may
// stop a process before its Run has begun.
func TestWorker_StoppedBeforeItRuns(t *testing.T) {
	w := NewWorker("sweep", func(context.Context) error { t.Error("it ran"); return nil })
	require.NoError(t, w.Shutdown(t.Context()))
	require.NoError(t, w.Run(t.Context()))
}

// slowText is an error whose text waits for something.
type slowText struct{ ready <-chan struct{} }

func (e slowText) Error() string { <-e.ready; return "slow" }

func TestWorker_DoesNotAskAFailureForItsText(t *testing.T) {
	w := NewWorker("sweep", func(ctx context.Context) error { return slowText{ctx.Done()} })
	done := make(chan error, 1)
	go func() { done <- w.Run(t.Context()) }()
	select {
	case err := <-done:
		require.EqualError(t, err, `worker "sweep": slow`)
	case <-time.After(5 * time.Second):
		t.Fatal("the failure is not reported")
	}
}
