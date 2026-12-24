// Package ratelimit limits how often something may happen for each key, such as the
// address of a client, in the memory of one process.
//
// Several replicas each allow the whole limit. That is enough against a loop and
// against one caller who takes everything; an exact limit for all replicas needs a
// store they share.
package ratelimit

import (
	"container/heap"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// DefaultMaxKeys is how many keys a Limiter remembers unless told otherwise.
const DefaultMaxKeys = 10_000

// Rate allows Events in every Per, evenly: after Burst events at once the next one is
// allowed Per/Events later, rounded up to a nanosecond.
type Rate struct {
	Events int
	Per    time.Duration
	// Burst is how many events may come at once. Zero is as many as Events.
	Burst int
}

// PerMinute is a Rate of a number of events a minute.
func PerMinute(events int) Rate { return Rate{Events: events, Per: time.Minute} }

// PerHour is a Rate of a number of events an hour.
func PerHour(events int) Rate { return Rate{Events: events, Per: time.Hour} }

// Config describes a Limiter.
type Config struct {
	// Key is the limit of each key.
	Key Rate
	// Total, unless it is zero, is the limit of all the keys together. It is for what
	// costs you the same whoever asks: a caller with many addresses has many keys. It
	// must allow at least as much as Key.
	Total Rate
	// MaxKeys bounds the memory, together with the length of your keys: do not use a
	// text of any length from a request as one. Zero is DefaultMaxKeys. A key is remembered only
	// while it has used some of its limit. While there are as many of those, a new key
	// is refused: to forget one instead would give its owner the limit anew.
	MaxKeys int
}

// Reason says why an event was refused.
type Reason string

// The reasons.
const (
	// KeyLimit is the limit of the key itself. Others are served.
	KeyLimit Reason = "key"
	// TotalLimit is the limit of all the keys together.
	TotalLimit Reason = "total"
	// TooManyKeys is the bound of the memory.
	TooManyKeys Reason = "keys"
)

// Decision is the answer for one event.
type Decision struct {
	Allowed bool
	// Reason and RetryAfter are for a refusal. When several limits refuse, Reason is
	// that of the key first, and RetryAfter is for all of them: after it the same event
	// is allowed, if no other comes first.
	Reason     Reason
	RetryAfter time.Duration
}

// Limiter is safe for concurrent use.
type Limiter struct {
	key, total pace
	maxKeys    int
	now        func() time.Time

	mu    sync.Mutex
	free  time.Time // when all of the total limit is free again
	keys  map[string]*entry
	queue queue
}

// New returns a Limiter, or what is wrong with the configuration.
func New(cfg Config) (*Limiter, error) {
	key, err := cfg.Key.pace()
	if err != nil {
		return nil, fmt.Errorf("ratelimit: the limit of a key: %w", err)
	}
	l := &Limiter{key: key, maxKeys: cfg.MaxKeys, now: time.Now, keys: make(map[string]*entry)}
	if cfg.Total != (Rate{}) {
		if l.total, err = cfg.Total.pace(); err != nil {
			return nil, fmt.Errorf("ratelimit: the total limit: %w", err)
		}
		if l.total.every > key.every || l.total.events() < key.events() {
			return nil, errors.New("ratelimit: one key may use more than the total limit allows")
		}
	}
	if cfg.MaxKeys < 0 {
		return nil, fmt.Errorf("ratelimit: a negative number of keys, %d", cfg.MaxKeys)
	}
	if cfg.MaxKeys == 0 {
		l.maxKeys = DefaultMaxKeys
	}
	return l, nil
}

// Allow reports whether an event of the key may happen now, and counts it if so.
func (l *Limiter) Allow(key string) bool { return l.Take(key).Allowed }

// Take is Allow with the reason of a refusal. A refused event uses nothing: neither of
// its key nor of the total.
func (l *Limiter) Take(key string) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.forget(now)

	known := l.keys[key]
	var free time.Time
	if known != nil {
		free = known.free
	}
	// Every limit is asked before one refuses: the event has to wait for all of them
	keyWait, totalWait, roomWait := l.key.wait(free, now), l.total.wait(l.free, now), time.Duration(0)
	if known == nil && len(l.keys) >= l.maxKeys {
		roomWait = l.queue[0].free.Sub(now)
	}
	if wait := max(keyWait, totalWait, roomWait); wait > 0 {
		reason := TotalLimit
		switch {
		case keyWait > 0:
			reason = KeyLimit
		case roomWait > 0:
			reason = TooManyKeys
		}
		return Decision{Reason: reason, RetryAfter: wait}
	}

	l.free = l.total.use(l.free, now)
	free = l.key.use(free, now)
	if known == nil {
		key = strings.Clone(key) // it may be a part of a long request
		known = &entry{key: key, free: free}
		l.keys[key] = known
		heap.Push(&l.queue, known)
	} else {
		known.free = free
		heap.Fix(&l.queue, known.index)
	}
	return Decision{Allowed: true}
}

// forget drops the keys that have all of their limit again: a new key has the same.
func (l *Limiter) forget(now time.Time) {
	for len(l.queue) > 0 && !l.queue[0].free.After(now) {
		delete(l.keys, heap.Pop(&l.queue).(*entry).key)
	}
}

// pace is a Rate as the time an event takes. Every event moves the moment at which the
// whole limit is free again by that time, and is refused when the moment would be
// further away than a burst takes.
type pace struct {
	every time.Duration
	burst time.Duration
}

func (r Rate) pace() (pace, error) {
	burst := r.Burst
	if burst == 0 {
		burst = r.Events
	}
	if r.Events < 1 || r.Per <= 0 || burst < 1 {
		return pace{}, fmt.Errorf("%d events in %s with a burst of %d", r.Events, r.Per, burst)
	}
	if r.Per < time.Duration(r.Events) {
		return pace{}, errors.New("more than one event in a nanosecond")
	}
	every := r.Per / time.Duration(r.Events)
	if r.Per%time.Duration(r.Events) != 0 {
		every++ // rounded so that a key never gets more
	}
	total := every * time.Duration(burst)
	if total/every != time.Duration(burst) {
		return pace{}, fmt.Errorf("a burst of %d takes too long to come back", burst)
	}
	return pace{every: every, burst: total}, nil
}

// events is how many may come at once.
func (p pace) events() time.Duration { return p.burst / p.every }

// wait returns how long until an event is allowed. The zero pace allows every one.
func (p pace) wait(free, now time.Time) time.Duration {
	if !free.After(now) {
		return 0
	}
	return max(0, free.Sub(now)-(p.burst-p.every))
}

// use returns the new moment at which the limit is free, after an event.
func (p pace) use(free, now time.Time) time.Time {
	if free.Before(now) {
		free = now
	}
	return free.Add(p.every)
}

// entry is a key that has used some of its limit, until free.
type entry struct {
	key   string
	free  time.Time
	index int
}

// queue is a heap of the entries: the one that is free first is first.
type queue []*entry

func (q queue) Len() int           { return len(q) }
func (q queue) Less(i, j int) bool { return q[i].free.Before(q[j].free) }
func (q queue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index, q[j].index = i, j
}

// Push implements heap.Interface.
func (q *queue) Push(x any) {
	e := x.(*entry)
	e.index = len(*q)
	*q = append(*q, e)
}

// Pop implements heap.Interface.
func (q *queue) Pop() any {
	last := len(*q) - 1
	e := (*q)[last]
	(*q)[last] = nil
	*q = (*q)[:last]
	return e
}
