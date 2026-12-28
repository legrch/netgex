package background

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_StopWaitsForTheFunction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r Run
		done := make(chan error, 1)
		go func() {
			done <- r.Do(t.Context(), "it", func(ctx context.Context) error {
				<-ctx.Done()
				time.Sleep(time.Minute)
				return ctx.Err()
			})
		}()
		synctest.Wait()

		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := r.Stop(short, "it")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualError(t, err, "it has not returned: context deadline exceeded")

		require.NoError(t, r.Stop(t.Context(), "it"))
		require.ErrorIs(t, <-done, context.Canceled, "what the function returned")
	})
}

func TestRun_RunsAtMostOnce(t *testing.T) {
	calls := 0
	count := func(context.Context) error { calls++; return nil }

	var r Run
	require.NoError(t, r.Do(t.Context(), "it", count))
	require.EqualError(t, r.Do(t.Context(), "it", count), "it was run before")
	assert.Equal(t, 1, calls)

	var stopped Run
	require.NoError(t, stopped.Stop(t.Context(), "it"))
	require.NoError(t, stopped.Do(t.Context(), "it", count))
	assert.Equal(t, 1, calls, "it ran after Stop")
}
