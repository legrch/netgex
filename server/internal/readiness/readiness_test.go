package readiness

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func passing(context.Context) error { return nil }

func get(r *Readiness) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	return w
}

func TestReady(t *testing.T) {
	refused := errors.New("dial 10.0.0.7: refused")
	for name, tt := range map[string]struct {
		checks []Check
		want   bool
		logged string
	}{
		"no checks": {nil, true, ""},
		"all pass":  {[]Check{{"a", passing}, {"b", passing}}, true, ""},
		"one fails": {
			[]Check{{"a", passing}, {"database", func(context.Context) error { return refused }}}, false,
			`msg="not ready" check=database error="dial 10.0.0.7: refused"`,
		},
		"a panic": {
			[]Check{{"database", func(context.Context) error { panic("boom") }}}, false,
			`msg="not ready" check=database error="the check panicked: boom"`,
		},
		"no return": {
			[]Check{{"database", func(context.Context) error { runtime.Goexit(); return nil }}}, false,
			"without returning",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				r := New(slog.New(slog.NewTextHandler(&log, nil)), tt.checks...)
				w := get(r)
				synctest.Wait() // for what is logged after the answer

				code, body := http.StatusOK, `{"status":"ready"}`
				if !tt.want {
					code, body = http.StatusServiceUnavailable, `{"status":"unavailable"}`
				}
				assert.Equal(t, code, w.Code)
				assert.Equal(t, body, strings.TrimSpace(w.Body.String()), "the cause is not for the caller")
				assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
				assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
				if tt.logged == "" {
					assert.Empty(t, log.String())
				} else {
					assert.Contains(t, log.String(), tt.logged)
				}
			})
		})
	}
}

// However many ask, the checks run once, and again only when the answer is old.
func TestReady_SharesTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32
		r := New(testkit.QuietLogger(), Check{"database", func(context.Context) error {
			runs.Add(1)
			time.Sleep(time.Second)
			return nil
		}})
		var all sync.WaitGroup
		for range 50 {
			all.Go(func() { assert.True(t, r.Ready(t.Context())) })
		}
		all.Wait()
		assert.EqualValues(t, 1, runs.Load())

		time.Sleep(TTL - time.Millisecond)
		assert.True(t, r.Ready(t.Context()))
		assert.EqualValues(t, 1, runs.Load(), "a recent answer is given again")

		time.Sleep(time.Millisecond)
		assert.True(t, r.Ready(t.Context()))
		assert.EqualValues(t, 2, runs.Load(), "an old one is not")
	})
}

// A caller that gives up does not take the answer from the others.
func TestReady_CallerGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(testkit.QuietLogger(), Check{"database", func(ctx context.Context) error {
			time.Sleep(time.Second)
			return ctx.Err()
		}})
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		assert.False(t, r.Ready(ctx))
		assert.True(t, r.Ready(t.Context()))
	})
}

// A check that ignores its context costs one goroutine, not one for every probe.
func TestReady_StuckCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		var runs atomic.Int32
		release := make(chan struct{})
		r := New(slog.New(slog.NewTextHandler(&log, nil)), Check{"database", func(context.Context) error {
			runs.Add(1)
			<-release
			return nil
		}}, Check{"cache", passing})

		start := time.Now()
		assert.False(t, r.Ready(t.Context()))
		assert.Equal(t, Timeout, time.Since(start))
		for range 3 {
			time.Sleep(TTL)
			assert.False(t, r.Ready(t.Context()))
		}
		synctest.Wait()
		assert.EqualValues(t, 1, runs.Load())
		assert.Contains(t, log.String(), `check=database error="no answer in 2s"`)
		assert.Contains(t, log.String(), "has not returned yet")
		assert.NotContains(t, log.String(), "check=cache")

		close(release)
		time.Sleep(TTL)
		assert.True(t, r.Ready(t.Context()), "it recovers with the check")
		synctest.Wait()
		assert.Contains(t, log.String(), "ready again")
	})
}

// A check that passes after its time has failed, whoever looks at the result and when.
func TestReady_LateCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(testkit.QuietLogger())
		c := &check{Check: Check{"database", func(ctx context.Context) error { <-ctx.Done(); return nil }}}
		ctx, cancel := context.WithTimeout(t.Context(), Timeout)
		defer cancel()
		results := make(chan result, 1)
		r.runCheck(ctx, 0, c, results)
		assert.ErrorIs(t, (<-results).err, context.DeadlineExceeded)
	})
}

func TestStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		var runs atomic.Int32
		returned := false
		r := New(slog.New(slog.NewTextHandler(&log, nil)), Check{"database", func(ctx context.Context) error {
			runs.Add(1)
			<-ctx.Done()
			time.Sleep(time.Second) // to clean up
			returned = true
			return ctx.Err()
		}})
		waiting := make(chan bool, 1)
		go func() { waiting <- r.Ready(t.Context()) }()
		synctest.Wait()

		start := time.Now()
		r.Stop()
		require.False(t, <-waiting, "whoever waits is told at once")
		assert.Zero(t, time.Since(start))
		require.NoError(t, r.Shutdown(t.Context()))
		assert.True(t, returned, "what the check uses may be closed now")
		assert.False(t, r.Ready(t.Context()))
		assert.EqualValues(t, 1, runs.Load(), "nothing is checked after the stop")
		assert.Empty(t, log.String(), "the stop is no failure of the check")
	})
}

func TestShutdown_StuckCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		release := make(chan struct{})
		r := New(slog.New(slog.NewTextHandler(&log, nil)), Check{"database", func(context.Context) error { <-release; return nil }})
		require.NoError(t, r.PreRun(t.Context()))
		require.NoError(t, r.Run(t.Context()))
		go r.Ready(t.Context())
		synctest.Wait()

		start := time.Now()
		require.NoError(t, r.Shutdown(t.Context()))
		assert.Equal(t, Timeout, time.Since(start))
		assert.Contains(t, log.String(), "still running after the stop")
		close(release)
	})
}
