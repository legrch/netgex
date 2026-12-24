package server_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

// ask sends a request without a body and returns the status and the body.
func ask(ctx context.Context, method, url string) (code int, body string, err error) {
	req, err := http.NewRequestWithContext(ctx, method, url, http.NoBody)
	if err != nil {
		return 0, "", err
	}
	resp, err := noKeepAlive.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(text)), err
}

func probe(t *testing.T, method, url string) (code int, body string) {
	t.Helper()
	code, body, err := ask(t.Context(), method, url)
	require.NoError(t, err)
	return code, body
}

// becomes waits until GET /readyz answers with a status, and returns the body.
func becomes(t *testing.T, r *running, status int) string {
	t.Helper()
	answer := ""
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		code, body, err := ask(t.Context(), http.MethodGet, r.httpURL+"/readyz")
		require.NoError(c, err)
		require.Equal(c, status, code)
		answer = body
	}, 5*time.Second, 50*time.Millisecond)
	return answer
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
	assert.JSONEq(t, `{"status":"unavailable"}`, becomes(t, r, http.StatusServiceUnavailable))
	code, _ = probe(t, http.MethodGet, r.httpURL+"/health")
	assert.Equal(t, http.StatusOK, code, "the process is up all the same")

	down.Store(false)
	becomes(t, r, http.StatusOK)
	require.NoError(t, r.stop(t))
}

func TestServer_NoReadinessByDefault(t *testing.T) {
	r := start(t)
	code, _ := probe(t, http.MethodGet, r.httpURL+"/readyz")
	assert.Equal(t, http.StatusNotFound, code)
	require.NoError(t, r.stop(t))
}

// Whoever waits for an answer when the server stops gets one, and it is no. The check is
// over before the processes of the application are stopped.
func TestServer_NotReadyWhileItStops(t *testing.T) {
	db := store{closed: make(chan struct{})}
	entered, usable := make(chan struct{}), make(chan bool, 1)
	r := start(t, server.WithProcesses(db),
		server.WithReadiness(server.ReadinessCheck{Name: "database", Check: func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			time.Sleep(100 * time.Millisecond) // longer than an idle gateway needs to stop
			select {
			case <-db.closed:
				usable <- false
			default:
				usable <- true
			}
			return ctx.Err()
		}}))

	answer := make(chan int, 1)
	go func() {
		code, _, _ := ask(t.Context(), http.MethodGet, r.httpURL+"/readyz")
		answer <- code
	}()
	testkit.Receive(t, entered)
	r.cancel()
	assert.Equal(t, http.StatusServiceUnavailable, testkit.Receive(t, answer))
	require.NoError(t, r.stop(t))
	assert.True(t, testkit.Receive(t, usable))
}
