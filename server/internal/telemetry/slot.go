package telemetry

import (
	"context"
	"sync"
	"sync/atomic"
)

// delegatesMu guards the delegates of the process-wide objects. It is a leaf: nothing
// is called with it held.
var delegatesMu sync.Mutex

// delegate is what one server published to a slot. Retiring it gives the slot back to
// the one that was there before, if that is still running, so a server that fails to
// start does not take the providers of another that runs. The chain of delegates holds
// the ones that run, and the no-op one at its end: a retired delegate is unlinked from
// it, so that its providers can be collected.
type delegate[T any] struct {
	value T
	prev  *delegate[T] // guarded by delegatesMu
}

// installation is the writing of a process-wide object into the OpenTelemetry
// globals: whoever claims it publishes its delegate and writes, whoever finds it
// claimed waits for done, and publishes its delegate after that. It is made once, and
// tried once: a write that does not return is marked failed, and is not repeated.
type installation struct {
	claimed atomic.Bool
	failed  atomic.Bool
	// given is set when the claim was given back: nothing was written, and the next
	// caller finds a new installation
	given atomic.Bool
	done  chan struct{}
}

func newInstallation() *installation { return &installation{done: make(chan struct{})} }

// slot is where a process-wide object keeps what it delegates to.
type slot[T any] struct {
	current atomic.Pointer[delegate[T]]
	noop    *delegate[T]
	install atomic.Pointer[installation]
}

func newSlot[T any](noop T) *slot[T] {
	s := &slot[T]{noop: &delegate[T]{value: noop}}
	s.current.Store(s.noop)
	s.install.Store(newInstallation())
	return s
}

// publish makes value what the slot delegates to, and returns the function that
// retires it.
func (s *slot[T]) publish(value T) (retire func()) {
	delegatesMu.Lock()
	defer delegatesMu.Unlock()
	mine := &delegate[T]{value: value, prev: s.current.Load()}
	s.current.Store(mine)
	return func() {
		delegatesMu.Lock()
		defer delegatesMu.Unlock()
		if s.current.Load() == mine {
			s.current.Store(mine.prev)
		} else {
			// Another server published after this one: it is unlinked from the
			// chain below that one, which is left as it is
			for n := s.current.Load(); n != nil; n = n.prev {
				if n.prev == mine {
					n.prev = mine.prev
					break
				}
			}
		}
		mine.prev = nil
	}
}

// installResult is what became of a server's part in installing one object.
type installResult uint8

const (
	// installed: the delegate of the server is published, and the object is in the
	// globals
	installed installResult = iota
	// installFailed: the write did not return, once, and is not repeated; the
	// delegate of the server is not published, so the server runs with its own
	// providers and no global
	installFailed
	// installAbandoned: ctx ended before the server could take part
	installAbandoned
)

// ensureInstalled writes the object into the OpenTelemetry globals with set, once per
// process, and has publish make the delegate of the server current. The first caller
// publishes, then writes, outside every lock of netgex: what OpenTelemetry handed
// over when it binds, the instruments taken before any provider was set, is created
// with the delegate that is current then, which must be the one that writes. Any other
// caller waits until the write is done, and publishes after it: one whose ctx ends
// while it waits was never current, so it takes nothing that was buffered. publish
// reports whether it published: it looks at the context of the server again, with
// the lock of the publications held, and publishes nothing for one that has ended.
// A caller whose ctx has ended does not claim the write, and does not wait for it.
// One that claims it and finds its ctx has ended, before it publishes or when publish
// finds so, gives the claim back instead, with nothing published and nothing written:
// the buffered instruments would be bound to a provider that is about to stop, for
// good. The waiters then try again, and the next server claims it. The write is tried
// once. A set that does not return leaves the object marked as failed: the servers
// that follow find it done, publish nothing for it, and run with their own providers
// only.
func (s *slot[T]) ensureInstalled(ctx context.Context, publish func() bool, set func()) installResult {
	for {
		if ctx.Err() != nil {
			return installAbandoned
		}
		inst := s.install.Load()
		if inst.claimed.CompareAndSwap(false, true) {
			if ctx.Err() != nil {
				s.giveBack(inst)
				return installAbandoned
			}
			return s.write(inst, publish, set)
		}
		select {
		case <-inst.done:
		case <-ctx.Done():
			return installAbandoned
		}
		if ctx.Err() != nil {
			return installAbandoned
		}
		if inst.given.Load() {
			continue
		}
		if inst.failed.Load() {
			return installFailed
		}
		if !publish() {
			return installAbandoned
		}
		return installed
	}
}

// giveBack gives the claim of inst back: nothing was written, and the next caller
// finds a new installation, which is put in place before the waiters wake.
func (s *slot[T]) giveBack(inst *installation) {
	s.install.Store(newInstallation())
	inst.given.Store(true)
	close(inst.done)
}

// write publishes and writes, under the close of done: whatever happens in either, a
// waiter is let go, and finds the write failed if it did not return. A server that
// publishes nothing writes nothing, and gives the claim back.
func (s *slot[T]) write(inst *installation, publish func() bool, set func()) installResult {
	returned, gaveBack := false, false
	defer func() {
		switch {
		case gaveBack:
		case !returned:
			inst.failed.Store(true)
			close(inst.done)
		default:
			close(inst.done)
		}
	}()
	if !publish() {
		gaveBack = true
		s.giveBack(inst)
		return installAbandoned
	}
	set()
	returned = true
	return installed
}
