package gateway

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"
)

// A slow BODY is the case ReadHeaderTimeout never covered, and the case that was
// measured in production: two requests held open for roughly 183 s and 420 s,
// both ended by the client. These tests drive a real socket rather than reading
// a struct field, because the question is what the SERVER does, and a field can
// be set and never reach the listener.
func serveWith(t *testing.T, apply func(*http.Server)) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	apply(srv)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln
}

// dripBody sends valid headers promptly and then a body one byte at a time,
// reporting how long the server tolerated it and whether the server hung up.
func dripBody(t *testing.T, addr string, budget time.Duration) (time.Duration, bool) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	const declared = 40
	head := fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", declared)
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write headers: %v", err)
	}

	start := time.Now()
	_ = conn.SetDeadline(time.Now().Add(budget))
	for i := 0; i < declared; i++ {
		if _, err := conn.Write([]byte("a")); err != nil {
			return time.Since(start), true // the server hung up on us
		}
		time.Sleep(30 * time.Millisecond)
	}
	// The body finished; see whether an answer comes or the connection is dead.
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		return time.Since(start), true
	}
	return time.Since(start), false
}

func TestReadHeaderTimeoutDoesNotBoundASlowBody(t *testing.T) {
	// The state this change came from, kept as a test: with only the header
	// budget set, a dribbling body is served to completion. If this ever starts
	// failing, net/http changed its semantics and the whole reasoning above needs
	// re-reading — that is worth knowing loudly.
	ln := serveWith(t, func(*http.Server) {})
	elapsed, closed := dripBody(t, ln.Addr().String(), 5*time.Second)
	if closed {
		t.Fatalf("ReadHeaderTimeout alone unexpectedly bounded the body after %v", elapsed)
	}
}

func TestReadTimeoutBoundsASlowBody(t *testing.T) {
	ln := serveWith(t, func(s *http.Server) { s.ReadTimeout = 200 * time.Millisecond })
	elapsed, closed := dripBody(t, ln.Addr().String(), 5*time.Second)
	if !closed {
		t.Fatalf("a dribbling body survived a 200ms ReadTimeout (%v)", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the body was bounded, but only after %v", elapsed)
	}
}

func TestWithTimeoutsReachesTheListener(t *testing.T) {
	// The wiring, not the field: an option that sets a struct nobody serves with
	// is exactly the shape of a fix that buys nothing.
	s := NewServer(nil, time.Second, ":0", "127.0.0.1:0",
		WithTimeouts(150*time.Millisecond, 5*time.Second, 0, 90*time.Second))
	if s.server.ReadTimeout != 150*time.Millisecond {
		t.Fatalf("ReadTimeout not applied: %v", s.server.ReadTimeout)
	}
	if s.server.IdleTimeout != 90*time.Second {
		t.Fatalf("IdleTimeout not applied: %v", s.server.IdleTimeout)
	}
	if s.server.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout must stay unlimited when asked for 0, got %v", s.server.WriteTimeout)
	}
}
