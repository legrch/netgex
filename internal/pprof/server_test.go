package pprof

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewServer(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	address := ":6060"

	// Act
	server := NewServer(logger, address)

	// Assert
	assert.NotNil(t, server)
	assert.Equal(t, logger, server.logger)
	assert.Equal(t, address, server.server.Addr)
	assert.NotNil(t, server.server.Handler)
}

func TestServer_PreRun(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	server := NewServer(logger, "127.0.0.1:0")

	// Act
	err := server.PreRun(context.Background())

	// Assert
	assert.NoError(t, err)
	assert.NoError(t, server.Shutdown(context.Background()))
}

func TestServer_Shutdown(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	server := NewServer(logger, "127.0.0.1:0")
	ctx := context.Background()

	// Act
	err := server.Shutdown(ctx)

	// Assert
	assert.NoError(t, err)
}

func TestServer_Integration(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	// A random port: the address is the one PreRun bound
	server := NewServer(logger, "127.0.0.1:0")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	require.NoError(t, server.PreRun(ctx))
	t.Cleanup(func() { assert.NoError(t, server.Shutdown(context.Background())) })
	address := server.listener.Addr().String()

	go func() { _ = server.Run(ctx) }()

	// The listener is bound already, so the request needs no waiting for the server
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/debug/pprof/", http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "heap", "the index of profiles")
}

// The pprof port serves the pprof handlers only. What an application registered
// on http.DefaultServeMux, such as /metrics, must not show up on it.
func TestServer_DoesNotServeTheDefaultMux(t *testing.T) {
	// A mux of this test's own, so that its route does not outlive it
	previous := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	t.Cleanup(func() { http.DefaultServeMux = previous })

	http.DefaultServeMux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "private")
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), address)
	go func() { _ = server.Run(context.Background()) }()
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })

	request := func(method, path string) int {
		var status int
		require.Eventually(t, func() bool {
			req, err := http.NewRequestWithContext(context.Background(), method, "http://"+address+path, http.NoBody)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			status = resp.StatusCode
			return resp.Body.Close() == nil
		}, 5*time.Second, 20*time.Millisecond)
		return status
	}
	get := func(path string) int { return request(http.MethodGet, path) }

	assert.Equal(t, http.StatusNotFound, get("/metrics"))
	for _, path := range []string{
		"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/goroutine", "/debug/pprof/cmdline",
		"/debug/pprof/symbol", "/debug/pprof/allocs",
	} {
		assert.Equal(t, http.StatusOK, get(path), path)
	}
}

// The handlers answer GET. Anything else is refused, HEAD included, rather than
// starting a CPU profile for a request that cannot read it.
func TestServer_RoutesOnlyGET(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), address)
	go func() { _ = server.Run(context.Background()) }()
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/cmdline", "/debug/pprof/symbol"} {
		for method, want := range map[string]int{
			http.MethodGet:    http.StatusOK,
			http.MethodHead:   http.StatusMethodNotAllowed,
			http.MethodPost:   http.StatusMethodNotAllowed,
			http.MethodDelete: http.StatusMethodNotAllowed,
		} {
			var got int
			require.Eventually(t, func() bool {
				req, err := http.NewRequestWithContext(context.Background(), method, "http://"+address+path, http.NoBody)
				require.NoError(t, err)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return false
				}
				_ = resp.Body.Close()
				got = resp.StatusCode
				return true
			}, 5*time.Second, 20*time.Millisecond)
			assert.Equal(t, want, got, method+" "+path)
		}
	}
}

// checkRouting asserts how handler answers each method, without a listener.
func checkRouting(t *testing.T) {
	t.Helper()
	h := handler()
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/cmdline", "/debug/pprof/symbol"} {
		for method, want := range map[string]int{
			http.MethodGet:     http.StatusOK,
			http.MethodHead:    http.StatusMethodNotAllowed,
			http.MethodPost:    http.StatusMethodNotAllowed,
			http.MethodDelete:  http.StatusMethodNotAllowed,
			http.MethodOptions: http.StatusMethodNotAllowed,
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, http.NoBody))
			assert.Equal(t, want, rec.Code, method+" "+path)
		}
	}
	// Nothing but GET starts a profile or a trace
	for _, path := range []string{"/debug/pprof/profile?seconds=1", "/debug/pprof/trace?seconds=1"} {
		for _, method := range []string{http.MethodHead, http.MethodPost} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, http.NoBody))
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, method+" "+path)
			assert.Equal(t, http.MethodGet, rec.Header().Get("Allow"))
		}
	}
	// The mux redirects a path without its trailing slash, or one that is not
	// clean, before it reaches a handler: a method that is not served gets 405
	// there too, and a GET still gets the redirect
	for _, path := range []string{"/debug/pprof", "/debug//pprof/heap", "/debug/pprof/../pprof/heap"} {
		for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodDelete} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, http.NoBody))
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, method+" "+path)
			assert.Equal(t, http.MethodGet, rec.Header().Get("Allow"), method+" "+path)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof", http.NoBody))
	assert.Contains(t, []int{http.StatusMovedPermanently, http.StatusTemporaryRedirect}, rec.Code,
		"a GET is redirected: 301 from the mux of Go 1.21, 307 from the one of Go 1.22")

	// A route that does not exist stays a 404 for GET
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// godebugEnv names the variable with which the test below tells its child which
// mux to expect.
const godebugEnv = "NETGEX_PPROF_EXPECT_GO121_MUX"

// muxIs121 reports whether the mux of this process is the one from before Go
// 1.22: it does not understand the method in a pattern.
func muxIs121() bool {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /probe", func(http.ResponseWriter, *http.Request) {})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/probe", http.NoBody))
	return rec.Code != http.StatusOK
}

func TestHandler_Routing(t *testing.T) {
	if want := os.Getenv(godebugEnv); want != "" {
		require.Equal(t, want == "1", muxIs121(), "the mux is not the one this run is meant to test")
	}
	checkRouting(t)
}

// The mux reads GODEBUG=httpmuxgo121 once, when the process starts, so the
// pre-1.22 mux is tested in a process of its own.
func TestHandler_RoutingWithTheGo121Mux(t *testing.T) {
	if os.Getenv(godebugEnv) != "" {
		t.Skip("this is the child process")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHandler_Routing$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "GODEBUG=httpmuxgo121=1", godebugEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: TestHandler_Routing ", "the child did not run the test")
}

// The address is bound in PreRun and given back by a Shutdown that no Run came
// before.
func TestServer_PreRunBindsTheAddress(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := taken.Addr().String()

	srv := NewServer(logger, address)
	require.Error(t, srv.PreRun(context.Background()), "the address is taken")
	require.NoError(t, taken.Close())

	require.NoError(t, srv.PreRun(context.Background()))
	_, err = net.Listen("tcp", address)
	require.Error(t, err, "PreRun did not bind the address")

	require.NoError(t, srv.Shutdown(context.Background()))
	again, err := net.Listen("tcp", address)
	require.NoError(t, err, "Shutdown did not release the address")
	require.NoError(t, again.Close())
}

// A drain that runs out of time, when closing the connections then succeeds, is
// one failure and comes back as one: not as a join of the drain error and nil.
func TestServer_ShutdownReturnsTheDrainErrorAlone(t *testing.T) {
	srv := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), "127.0.0.1:0")
	// The server tells when it has accepted the connection: until the headers have
	// been read, which they are not, it counts as one that is not idle
	active := make(chan struct{})
	var once sync.Once
	srv.server.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			once.Do(func() { close(active) })
		}
	}
	require.NoError(t, srv.PreRun(context.Background()))
	go func() { _ = srv.Run(context.Background()) }()

	// A request that has begun and does not end keeps the drain from finishing
	conn, err := net.Dial("tcp", srv.listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, "GET /debug/pprof/ HTTP/1.1\r\nHost: test\r\n")
	require.NoError(t, err)
	select {
	case <-active:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not accept the connection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = srv.Shutdown(ctx)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	for chain := err; chain != nil; chain = errors.Unwrap(chain) {
		_, joined := chain.(interface{ Unwrap() []error })
		require.False(t, joined, "the drain error comes joined to nil: %v", chain)
	}
}

// A server-wide OPTIONS request, whose target is *, is answered by net/http itself
// with 200 unless it is told not to: it is refused as every method but GET is.
func TestServer_RefusesServerWideOptions(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), address)
	go func() { _ = server.Run(context.Background()) }()
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })

	for _, target := range []string{"*", "/debug/pprof/", "/debug/pprof/heap"} {
		var status string
		require.Eventually(t, func() bool {
			conn, err := net.DialTimeout("tcp", address, time.Second)
			if err != nil {
				return false
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, err = io.WriteString(conn, "OPTIONS "+target+" HTTP/1.1\r\nHost: pprof\r\nConnection: close\r\n\r\n")
			if err != nil {
				return false
			}
			reply, err := io.ReadAll(conn)
			if err != nil && len(reply) == 0 {
				return false
			}
			status, _, _ = strings.Cut(string(reply), "\r\n")
			return status != ""
		}, 5*time.Second, 20*time.Millisecond, target)
		assert.Equal(t, "HTTP/1.1 405 Method Not Allowed", status, "OPTIONS "+target)
	}
}
