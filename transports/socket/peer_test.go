//go:build darwin || linux

package socket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/legrch/netgex/transports/stream"
)

// unixConn is the connection of a descriptor, which it takes.
func unixConn(t *testing.T, fd int) *net.UnixConn {
	t.Helper()
	file := os.NewFile(uintptr(fd), "pair")
	defer func() { _ = file.Close() }()
	conn, err := net.FileConn(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn.(*net.UnixConn)
}

func socketPath(t *testing.T) string {
	t.Helper()
	// The path of a socket is short, and the temporary directory of macOS is long
	dir, err := os.MkdirTemp("/tmp", "sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "s")
}

type logged struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func replacePeer(t *testing.T, with func(*net.UnixConn) (uint32, error)) {
	t.Helper()
	old := peerUser
	peerUser = with
	t.Cleanup(func() { peerUser = old })
}

// ended checks that the server closes a new connection with nothing sent to it, so
// before a byte is read.
func ended(t *testing.T, path string) {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read %d bytes, %v", n, err)
	}
}

func TestAnotherUserIsRefused(t *testing.T) {
	for name, peer := range map[string]func(*net.UnixConn) (uint32, error){
		"another user": func(*net.UnixConn) (uint32, error) { return currentUser() + 1, nil },
		"no name":      func(*net.UnixConn) (uint32, error) { return currentUser(), errors.New("no name") },
	} {
		t.Run(name, func(t *testing.T) {
			replacePeer(t, peer)
			path := socketPath(t)
			log := &logged{}
			listener, err := Listen(path, WithLogger(slog.New(slog.NewTextHandler(log, nil))))
			if err != nil {
				t.Fatal(err)
			}
			server, err := stream.New(nil, "v1")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			served := make(chan error)
			go func() { served <- listener.Serve(ctx, server) }()

			ended(t, path)
			if _, err := Dial(ctx, path); err == nil || !strings.Contains(err.Error(), "the server is refused") {
				t.Errorf("Dial: %v", err)
			}
			// The server may accept the connection of Dial after Dial has returned
			for deadline := time.Now().Add(5 * time.Second); strings.Count(log.String(), "refused") < 2; {
				if time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			if err := <-served; err != nil {
				t.Error(err)
			}
			text := log.String()
			// One for each of the two connections
			if strings.Count(text, "level=WARN") != 2 || strings.Count(text, "connection refused") != 2 {
				t.Errorf("logged %q", text)
			}
			if strings.Contains(text, filepath.Dir(path)) {
				t.Errorf("the path is logged: %q", text)
			}
		})
	}
}

func TestAConnectionOfAnotherKindIsRefused(t *testing.T) {
	one, other := net.Pipe()
	defer func() { _, _ = one.Close(), other.Close() }()
	if err := sameUser(one); err == nil {
		t.Error("accepted")
	}
}
