package ratelimit

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func limiter(t testing.TB, cfg Config) *Limiter {
	t.Helper()
	l, err := New(cfg)
	require.NoError(t, err)
	return l
}

func TestTake_KeyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(t, Config{Key: Rate{Events: 60, Per: time.Minute, Burst: 3}})
		for range 3 {
			assert.Equal(t, Decision{Allowed: true}, l.Take("a"))
		}
		assert.Equal(t, Decision{Reason: KeyLimit, RetryAfter: time.Second}, l.Take("a"))
		assert.True(t, l.Allow("b"), "others are served")

		time.Sleep(time.Second - time.Nanosecond)
		assert.Equal(t, time.Nanosecond, l.Take("a").RetryAfter)
		time.Sleep(time.Nanosecond)
		assert.True(t, l.Allow("a"))
		assert.False(t, l.Allow("a"))

		time.Sleep(time.Hour)
		for range 3 {
			assert.True(t, l.Allow("a"))
		}
		assert.False(t, l.Allow("a"), "a long rest gives no more than the burst")
	})
}

func TestTake_BurstIsTheEventsByDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(t, Config{Key: PerHour(5)})
		for range 5 {
			assert.True(t, l.Allow("a"))
		}
		assert.Equal(t, 12*time.Minute, l.Take("a").RetryAfter)
	})
}

func TestTake_TotalLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(t, Config{Key: Rate{Events: 1, Per: time.Minute, Burst: 2}, Total: Rate{Events: 60, Per: time.Minute, Burst: 3}})
		assert.True(t, l.Allow("a"))
		assert.True(t, l.Allow("a"))
		for range 10 {
			assert.Equal(t, KeyLimit, l.Take("a").Reason) // and it uses nothing of the total
		}
		assert.True(t, l.Allow("b"))
		assert.Equal(t, Decision{Reason: TotalLimit, RetryAfter: time.Second}, l.Take("b"))
		assert.Equal(t, TotalLimit, l.Take("c").Reason)
		assert.Len(t, l.keys, 2, "a refused key is not remembered")

		time.Sleep(time.Second)
		assert.True(t, l.Allow("b"), "the total refused it, so its own limit was not used")
		assert.Equal(t, KeyLimit, l.Take("b").Reason)
	})
}

func TestTake_TooManyKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(t, Config{Key: Rate{Events: 60, Per: time.Minute, Burst: 2}, MaxKeys: 2})
		assert.True(t, l.Allow("a"))
		assert.True(t, l.Allow("a"))
		time.Sleep(time.Second / 2)
		assert.True(t, l.Allow("b"))
		assert.Equal(t, Decision{Reason: TooManyKeys, RetryAfter: time.Second}, l.Take("c"))
		assert.True(t, l.Allow("b"), "a key that is known has its limit")

		time.Sleep(3 * time.Second / 2)
		assert.True(t, l.Allow("c"), "a key that is free again makes room")
		assert.Len(t, l.keys, 2)
		time.Sleep(time.Minute)
		assert.True(t, l.Allow("d"))
		assert.Len(t, l.keys, 1, "nothing is kept of the keys that are free")
	})
}

// The time to come back is that of all the limits that refuse, not of the first.
func TestTake_RetryAfterIsForEveryLimit(t *testing.T) {
	for key, want := range map[string]Decision{
		"a": {Reason: KeyLimit, RetryAfter: 5 * time.Second},
		"c": {Reason: TooManyKeys, RetryAfter: 5 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			l := limiter(t, Config{Key: Rate{1, 10 * time.Second, 1}, Total: Rate{1, 5 * time.Second, 1}, MaxKeys: 2})
			assert.True(t, l.Allow("a"))
			time.Sleep(9 * time.Second)
			assert.True(t, l.Allow("b"))
			got := l.Take(key)
			assert.Equal(t, want, got)
			time.Sleep(got.RetryAfter - 1)
			assert.Equal(t, Decision{Reason: TotalLimit, RetryAfter: 1}, l.Take(key))
			time.Sleep(time.Nanosecond)
			assert.True(t, l.Allow(key))
		})
	}
}

func TestTake_Bounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		longest := limiter(t, Config{Key: Rate{1, math.MaxInt64, 1}})
		assert.True(t, longest.Allow("a"))
		assert.Equal(t, Decision{Reason: KeyLimit, RetryAfter: math.MaxInt64}, longest.Take("a"))

		uneven := limiter(t, Config{Key: Rate{2, 3, 1}}) // two in three nanoseconds
		allowed := 0
		for range 3000 {
			if uneven.Allow("a") {
				allowed++
			}
			time.Sleep(time.Nanosecond)
		}
		assert.Equal(t, 1500, allowed, "rounded to fewer than 2000, never to more")
	})
}

func TestNew_Errors(t *testing.T) {
	const above = "one key may use more than the total limit allows"
	for name, tt := range map[string]struct {
		cfg  Config
		want string
	}{
		"no limit":       {Config{}, "the limit of a key: 0 events in 0s with a burst of 0"},
		"no time":        {Config{Key: Rate{Events: 1}}, "the limit of a key: 1 events in 0s with a burst of 1"},
		"negative burst": {Config{Key: Rate{1, time.Second, -1}}, "the limit of a key: 1 events in 1s with a burst of -1"},
		"too fast":       {Config{Key: Rate{Events: 2, Per: 1}}, "the limit of a key: more than one event in a nanosecond"},
		"too long": {
			Config{Key: Rate{1, 24 * time.Hour, math.MaxInt}},
			fmt.Sprintf("the limit of a key: a burst of %d takes too long to come back", math.MaxInt),
		},
		"bad total":        {Config{Key: PerMinute(1), Total: Rate{Events: -1}}, "the total limit: -1 events in 0s with a burst of -1"},
		"total is slower":  {Config{Key: PerMinute(2), Total: Rate{1, time.Minute, 9}}, above},
		"total is smaller": {Config{Key: PerMinute(2), Total: Rate{9, time.Minute, 1}}, above},
		"negative keys":    {Config{Key: PerMinute(1), MaxKeys: -1}, "a negative number of keys, -1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(tt.cfg)
			require.EqualError(t, err, "ratelimit: "+tt.want)
		})
	}
}

// However the events come, a key never gets more than its burst and what has come back
// since, and one that keeps asking gets all of it.
func TestTake_AgainstACount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const seed = 7
		random := rand.New(rand.NewPCG(seed, seed))
		l := limiter(t, Config{Key: Rate{Events: 10, Per: time.Second, Burst: 4}, MaxKeys: 3})
		tokens := map[string]float64{"a": 4, "b": 4, "c": 4}
		for range 20_000 {
			rest := time.Duration(random.IntN(60)) * time.Millisecond
			time.Sleep(rest)
			for key := range tokens {
				tokens[key] = min(4, tokens[key]+rest.Seconds()*10)
			}
			key := string(rune('a' + random.IntN(3)))
			allowed := l.Allow(key)
			if want := tokens[key]; math.Abs(want-1) > 1e-6 { // not decided by rounding
				require.Equal(t, want >= 1, allowed, "%s has %f", key, want)
			}
			if allowed {
				tokens[key]--
			}
		}
	})
}

func TestTake_Concurrently(t *testing.T) {
	l := limiter(t, Config{Key: Rate{Events: 1, Per: time.Hour, Burst: 5}, Total: Rate{Events: 1, Per: time.Hour, Burst: 12}})
	var allowed atomic.Int32
	var all sync.WaitGroup
	for i := range 100 {
		all.Go(func() {
			if l.Allow(fmt.Sprint(i % 4)) {
				allowed.Add(1)
			}
		})
	}
	all.Wait()
	assert.EqualValues(t, 12, allowed.Load())
}

func BenchmarkTake(b *testing.B) {
	l := limiter(b, Config{Key: PerMinute(1)})
	keys := make([]string, 2*DefaultMaxKeys) // half of them find no room
	for i := range keys {
		keys[i] = fmt.Sprint(i)
	}
	for i := 0; b.Loop(); i++ {
		l.Take(keys[i%len(keys)])
	}
}
