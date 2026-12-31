//go:build darwin || linux

package socket_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/socket"
	"github.com/legrch/netgex/transports/stream"
)

const patience = 5 * time.Second

// ledger holds a call of the account "held" until release is closed, and panics
// for the account "broken".
type ledger struct {
	testapiconnect.UnimplementedLedgerHandler
	started, release chan struct{}
}

func (l ledger) Balance(ctx context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
	switch req.GetAccount() {
	case "broken":
		panic("broken")
	case "held":
		l.started <- struct{}{}
		select {
		case <-l.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &testapi.BalanceResponse{Amount: 1}, nil
}

func newServer(t *testing.T, on ledger) *stream.Server {
	t.Helper()
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, on)
	name := func(m protoreflect.MethodDescriptor) string { return strings.ToLower(string(m.Name())) }
	methods, err := rpc.Bind(srv, name, testapiconnect.LedgerBalanceProcedure)
	if err != nil {
		t.Fatal(err)
	}
	server, err := stream.New(methods, "v1", stream.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func tempDir(t *testing.T) string {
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
	return dir
}

// running serves a socket. cancel stops it, and served takes what Serve returned.
func running(t *testing.T, on ledger, opts ...socket.Option) (path string, cancel func(), served <-chan error) {
	t.Helper()
	path = filepath.Join(tempDir(t), "s")
	opts = append([]socket.Option{socket.WithLogger(slog.New(slog.DiscardHandler))}, opts...)
	listener, err := socket.Listen(path, opts...)
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(t, on)
	ctx, stop := context.WithCancel(context.Background())
	result, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		result <- listener.Serve(ctx, server)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	return path, stop, result
}

func client(t *testing.T, path string) *stream.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	conn, err := socket.Dial(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := stream.NewClient(ctx, conn, conn, "v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func call(c *stream.Client, account string) error {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	return c.Call(ctx, "balance", &testapi.BalanceRequest{Account: account}, &testapi.BalanceResponse{})
}

// ended checks that the server closes a new connection before it sends anything.
func ended(t *testing.T, path string) {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("read %d bytes, %v", n, err)
	}
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket is still there: %v", err)
	}
}

func TestClientsAtOnce(t *testing.T) {
	on := ledger{started: make(chan struct{}), release: make(chan struct{})}
	path, cancel, served := running(t, on)
	one, other := client(t, path), client(t, path)

	results := make(chan error)
	for _, c := range []*stream.Client{one, other} {
		go func() { results <- call(c, "held") }()
	}
	<-on.started
	<-on.started // both run at once
	close(on.release)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	cancel()
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func TestOneConnectionDoesNotEndTheOthers(t *testing.T) {
	path, _, _ := running(t, ledger{})
	good := client(t, path)

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte{0, 0, 0, 0}); err != nil { // an empty frame
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(conn); err != nil {
		t.Error(err)
	}
	if err := call(client(t, path), "broken"); !errors.Is(err, stream.ErrOutcomeUnknown) {
		t.Errorf("the panic: %v", err)
	}
	if err := call(good, "a"); err != nil {
		t.Error(err)
	}
}

func TestMaxConnections(t *testing.T) {
	path, _, _ := running(t, ledger{}, socket.WithMaxConnections(1))
	first := client(t, path)
	ended(t, path)
	if err := call(first, "a"); err != nil {
		t.Fatal(err)
	}

	_ = first.Close()
	for deadline := time.Now().Add(patience); ; time.Sleep(time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		conn, err := socket.Dial(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		next, err := stream.NewClient(ctx, conn, conn, "v1")
		cancel()
		if err == nil {
			_ = next.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the place of a closed connection stays taken: %v", err)
		}
	}
}

func TestTheEndDrains(t *testing.T) {
	on := ledger{started: make(chan struct{}), release: make(chan struct{})}
	path, cancel, served := running(t, on)
	c := client(t, path)
	result := make(chan error)
	go func() { result <- call(c, "held") }()
	<-on.started

	cancel()
	select {
	case err := <-served:
		t.Fatalf("Serve did not wait for the call: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	gone(t, path)

	// Another program takes the path while the first one drains
	next, err := socket.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	close(on.release)
	if err := <-result; err != nil {
		t.Error(err)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("the socket of the other program: %v", err)
	}
}

func TestAnotherFileAtThePathStays(t *testing.T) {
	path, cancel, served := running(t, ledger{})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if text, err := os.ReadFile(path); err != nil || string(text) != "mine" {
		t.Errorf("the file is %q, %v", text, err)
	}
}

func TestAnExistingPathIsRefused(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	taken := filepath.Join(dir, "s")
	listener, err := socket.Listen(taken)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	for _, path := range []string{file, link, taken} {
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := socket.Listen(path); !errors.Is(err, fs.ErrExist) {
			t.Errorf("Listen(%s): %v", path, err)
		}
		if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) {
			t.Errorf("%s was touched: %v", path, err)
		}
	}
	gone(t, filepath.Join(dir, "nowhere"))
}

func TestTheDirectory(t *testing.T) {
	dir := tempDir(t)
	missing := filepath.Join(dir, "new")
	listener, err := socket.Listen(filepath.Join(missing, "s"))
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Error(err)
	}
	if info, err := os.Lstat(missing); err != nil || info.Mode() != fs.ModeDir|0o700 {
		t.Errorf("the directory: %v, %v", info, err)
	}
	gone(t, filepath.Join(missing, "s"))

	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(missing, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(open, "s"):             "has the permissions 0755, not 0700",
		filepath.Join(link, "s"):             "is a symbolic link",
		filepath.Join(file, "s"):             "is not a directory",
		filepath.Join(dir, "no", "two", "s"): "no such file",
		"relative/s":                         "not absolute",
		dir + "/new/../s":                    "not absolute and clean",
	} {
		if _, err := socket.Listen(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Listen(%s): %v, want %q", path, err, want)
		}
	}
	// A directory of another user that every system has
	if os.Geteuid() != 0 {
		if _, err := socket.Listen("/usr/s"); err == nil || !strings.Contains(err.Error(), "does not belong") {
			t.Errorf("Listen in /usr: %v", err)
		}
	}
}

func TestTooLongAPath(t *testing.T) {
	path := "/tmp/" + strings.Repeat("a", 200)
	limit := "in 104 bytes"
	if runtime.GOOS == "linux" {
		limit = "in 108 bytes"
	}
	if _, err := socket.Listen(path); err == nil || !strings.Contains(err.Error(), limit) {
		t.Errorf("Listen: %v", err)
	}
	if _, err := socket.Dial(context.Background(), path); err == nil || !strings.Contains(err.Error(), limit) {
		t.Errorf("Dial: %v", err)
	}
}

func TestOnceAndNotALimit(t *testing.T) {
	path := filepath.Join(tempDir(t), "s")
	if _, err := socket.Listen(path, socket.WithMaxConnections(0)); err == nil {
		t.Error("no connections at all")
	}
	listener, err := socket.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Error(err)
	}
	gone(t, path)
	if err := listener.Close(); err != nil {
		t.Error(err)
	}
	if err := listener.Serve(context.Background(), newServer(t, ledger{})); err == nil {
		t.Error("served after Close")
	}
	if _, err := socket.Dial(context.Background(), path); err == nil {
		t.Error("dialed nothing")
	}
}

func TestNoGoroutineStays(t *testing.T) {
	before := runtime.NumGoroutine()
	path, cancel, served := running(t, ledger{})
	c := client(t, path)
	if err := call(c, "a"); err != nil {
		t.Fatal(err)
	}
	idle, err := net.Dial("unix", path) // open at the end, and silent
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-served; err != nil {
		t.Error(err)
	}
	_, _ = idle.Close(), c.Close()
	for deadline := time.Now().Add(patience); runtime.NumGoroutine() > before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			stacks := make([]byte, 1<<20)
			t.Fatalf("goroutines stay:\n%s", stacks[:runtime.Stack(stacks, true)])
		}
	}
}

// Close and Serve may be called at once: one of them takes the listener.
func TestCloseBesideServe(t *testing.T) {
	listener, err := socket.Listen(filepath.Join(tempDir(t), "s"))
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(t, ledger{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var both sync.WaitGroup
	both.Go(func() { _ = listener.Serve(ctx, server) })
	both.Go(func() { _ = listener.Close() })
	both.Wait()
}
