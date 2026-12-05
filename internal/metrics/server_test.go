package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewServer(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	address := ":9091"
	closeTimeout := 5 * time.Second

	// Act
	server := NewServer(logger, address, closeTimeout)

	// Assert
	assert.NotNil(t, server)
	assert.Equal(t, logger, server.logger)
	assert.Equal(t, closeTimeout, server.closeTimeout)
	assert.Equal(t, address, server.server.Addr)
	assert.NotNil(t, server.server.Handler)
}

func TestServer_PreRunTwiceInOneProcess(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	for range 2 {
		server := NewServer(logger, "127.0.0.1:0", 5*time.Second, prometheus.NewRegistry())
		assert.NoError(t, server.PreRun(context.Background()))
		assert.NoError(t, server.Shutdown(context.Background()))
	}
}

// The address is bound in PreRun and given back by a Shutdown that no Run came
// before.
func TestServer_PreRunBindsTheAddress(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := taken.Addr().String()

	srv := NewServer(logger, address, time.Second, prometheus.NewRegistry())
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

func scrape(t *testing.T, s *Server, path string) (code int, body string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, http.NoBody))
	return rec.Code, rec.Body.String()
}

func counter(t *testing.T, registry prometheus.Registerer, name, help string) {
	t.Helper()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
	registry.MustRegister(c)
	t.Cleanup(func() { registry.Unregister(c) })
	c.Inc()
}

func TestServer_ServesDefaultAndOwnRegistry(t *testing.T) {
	counter(t, prometheus.DefaultRegisterer, "app_default_total", "application metric")
	own := prometheus.NewRegistry()
	counter(t, own, "server_own_total", "server metric")

	s := NewServer(slog.New(slog.NewJSONHandler(io.Discard, nil)), ":9091", time.Second, own)
	s.Mount("/custom")

	for _, path := range []string{DefaultPath, "/custom"} {
		code, body := scrape(t, s, path)
		assert.Equal(t, http.StatusOK, code)
		assert.Contains(t, body, "app_default_total 1")
		assert.Contains(t, body, "server_own_total 1")
		assert.Contains(t, body, "go_goroutines")
		assert.Contains(t, body, "promhttp_metric_handler_requests_total")
	}
}

func TestServer_ClashingMetricDoesNotFailTheScrape(t *testing.T) {
	counter(t, prometheus.DefaultRegisterer, "clash_total", "help from the application")
	own := prometheus.NewRegistry()
	counter(t, own, "clash_total", "help from the server")
	counter(t, own, "healthy_total", "server metric")

	var logs strings.Builder
	s := NewServer(slog.New(slog.NewTextHandler(&logs, nil)), ":9091", time.Second, own)

	code, body := scrape(t, s, DefaultPath)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "healthy_total 1")
	assert.Contains(t, logs.String(), "clash_total")
}

func TestServer_Shutdown(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	server := NewServer(logger, ":9091", 5*time.Second)
	ctx := context.Background()

	// Act
	err := server.Shutdown(ctx)

	// Assert
	assert.NoError(t, err)
}

func TestServer_MountIgnoresAPathItCannotRoute(t *testing.T) {
	for _, path := range []string{"GET /{segment}", "no-slash", "/{broken"} {
		var logs strings.Builder
		s := NewServer(slog.New(slog.NewTextHandler(&logs, nil)), ":9091", time.Second)

		assert.NotPanics(t, func() { s.Mount(path) }, path)
		assert.Contains(t, logs.String(), "ignoring the metrics path", path)
		code, _ := scrape(t, s, DefaultPath)
		assert.Equal(t, http.StatusOK, code, path)
	}
}

// A drain that runs out of time, when closing the connections then succeeds, is
// one failure and comes back as one: not as a join of the drain error and nil.
func TestServer_ShutdownReturnsTheDrainErrorAlone(t *testing.T) {
	srv := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), "127.0.0.1:0", 100*time.Millisecond, prometheus.NewRegistry())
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
