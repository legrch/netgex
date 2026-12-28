package loop

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckInterval(t *testing.T) {
	require.NoError(t, CheckInterval(MinInterval))
	for _, d := range []time.Duration{MinInterval - 1, 0, -time.Second} {
		require.EqualError(t, CheckInterval(d), "interval must be at least 1ms", "%s", d)
	}
}

func TestRun_WaitsAsLongAsThePassSays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		began := time.Now()
		waits := []time.Duration{0, time.Minute, -1, time.Hour}
		var starts []time.Duration
		Run(ctx, nil, func(context.Context) time.Duration {
			starts = append(starts, time.Since(began))
			if len(starts) == len(waits) {
				cancel()
			}
			return waits[len(starts)-1]
		})
		assert.Equal(t, []time.Duration{0, 0, time.Minute, time.Minute}, starts)
		assert.Equal(t, time.Minute, time.Since(began), "the end cuts the last wait short")
	})
}

func TestRun_MakesNoPassOnceTheContextHasEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	Run(ctx, nil, func(context.Context) time.Duration { t.Error("it ran"); return 0 })
}

func TestWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		wake := make(chan struct{}, 1)
		wake <- struct{}{}

		Wait(t.Context(), wake, 0)
		assert.Len(t, wake, 1, "no wait receives nothing")
		Wait(t.Context(), wake, time.Hour)
		assert.Empty(t, wake)
		assert.Zero(t, time.Since(began), "wake cuts the wait short")

		Wait(t.Context(), wake, time.Hour)
		assert.Equal(t, time.Hour, time.Since(began))
	})
}
