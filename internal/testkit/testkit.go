// Package testkit is what the tests of several packages share. It imports none of
// the packages under test, so that each of them can use it.
package testkit

import (
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"
)

const patience = 5 * time.Second

var handedOut = struct {
	sync.Mutex
	seen map[string]struct{}
}{seen: map[string]struct{}{}}

// FreeAddress returns a loopback address that was free a moment ago. The kernel
// may hand the same port out again once it is closed, so an address is never
// returned twice in one test binary: a server given the same port for two of its
// listeners would fail to start.
func FreeAddress(t testing.TB) string {
	t.Helper()
	for range 100 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := l.Addr().String()
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		handedOut.Lock()
		_, again := handedOut.seen[address]
		handedOut.seen[address] = struct{}{}
		handedOut.Unlock()
		if !again {
			return address
		}
	}
	t.Fatal("no free address that was not handed out before")
	return ""
}

// QuietLogger returns a logger that writes nowhere.
func QuietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Receive waits for a value, failing the test instead of hanging it.
func Receive[T any](t testing.TB, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(patience):
		t.Fatal("nothing arrived")
		var zero T
		return zero
	}
}
