package server_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

// probe asks a path with a method and returns the status and the body.
func probe(t *testing.T, method, url string) (code int, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, http.NoBody)
	require.NoError(t, err)
	resp, err := noKeepAlive.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, strings.TrimSpace(string(text))
}

func TestServer_Readiness(t *testing.T) {
	var down atomic.Bool
	r := start(t,
		server.WithReadiness(server.ReadinessCheck{Name: "database", Check: func(context.Context) error {
			if down.Load() {
				return errors.New("dial 10.0.0.7: refused")
			}
			return nil
		}}),
		server.WithReadiness(server.ReadinessCheck{Name: "cache", Check: func(context.Context) error { return nil }}))

	code, body := probe(t, http.MethodGet, r.httpURL+"/readyz")
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"status":"ready"}`, body)
	code, body = probe(t, http.MethodHead, r.httpURL+"/readyz")
	assert.Equal(t, http.StatusOK, code, "uptime checkers ask with HEAD")
	assert.Empty(t, body)

	down.Store(true)
	require.Eventually(t, func() bool {
		code, body = probe(t, http.MethodGet, r.httpURL+"/readyz")
		return code == http.StatusServiceUnavailable
	}, 5*time.Second, 50*time.Millisecond)
	assert.JSONEq(t, `{"status":"unavailable"}`, body)
	code, _ = probe(t, http.MethodGet, r.httpURL+"/health")
	assert.Equal(t, http.StatusOK, code, "the process is up all the same")

	down.Store(false)
	require.Eventually(t, func() bool {
		code, _ = probe(t, http.MethodGet, r.httpURL+"/readyz")
		return code == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, r.stop(t))
}

func TestServer_NoReadinessByDefault(t *testing.T) {
	r := start(t)
	code, _ := probe(t, http.MethodGet, r.httpURL+"/readyz")
	assert.Equal(t, http.StatusNotFound, code)
	require.NoError(t, r.stop(t))
}

// While the gateway drains, whoever still waits for an answer gets one, and it is no.
func TestServer_NotReadyWhileItStops(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	defer free()
	r := start(t, server.WithReadiness(server.ReadinessCheck{Name: "database", Check: func(context.Context) error {
		close(entered)
		<-release
		return nil
	}}))

	answer := make(chan int, 1)
	go func() {
		resp, err := noKeepAlive.Get(r.httpURL + "/readyz") //nolint:noctx // bounded by the client timeout
		if err != nil {
			answer <- 0
			return
		}
		_ = resp.Body.Close()
		answer <- resp.StatusCode
	}()
	testkit.Receive(t, entered)
	r.cancel()
	assert.Equal(t, http.StatusServiceUnavailable, testkit.Receive(t, answer))
	require.NoError(t, r.stop(t))
}
