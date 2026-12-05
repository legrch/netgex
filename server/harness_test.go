package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// running is a real server on loopback ports, started for one test.
type running struct {
	httpURL     string
	metricsURL  string
	grpcAddress string
	cancel      context.CancelFunc
	done        chan error
}

// freeAddress returns a loopback address that was free a moment ago. The kernel
// may hand the same port out again once it is closed, so an address is never
// returned twice in one test binary: a server given the same port for two of its
// listeners would fail to start.
func freeAddress(t *testing.T) string {
	t.Helper()
	for range 100 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := l.Addr().String()
		require.NoError(t, l.Close())
		handedOut.Lock()
		_, again := handedOut.seen[address]
		handedOut.seen[address] = struct{}{}
		handedOut.Unlock()
		if !again {
			return address
		}
	}
	require.FailNow(t, "no free address that was not handed out before")
	return ""
}

var handedOut = struct {
	sync.Mutex
	seen map[string]struct{}
}{seen: map[string]struct{}{}}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// receive waits for a value, failing the test instead of hanging it.
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived")
		var zero T
		return zero
	}
}

// noKeepAlive opens a connection per request, so no idle connection of the test
// client holds up a shutdown.
var noKeepAlive = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// start runs a server and returns once its gRPC, HTTP and metrics listeners
// accept. Options given by the test are applied after the harness defaults.
func start(t *testing.T, opts ...Option) *running {
	t.Helper()

	r := &running{grpcAddress: freeAddress(t), done: make(chan error, 1)}
	httpAddress, metricsAddress := freeAddress(t), freeAddress(t)
	r.httpURL = "http://" + httpAddress
	r.metricsURL = "http://" + metricsAddress

	base := []Option{
		WithLogger(quietLogger()),
		WithGRPCAddress(r.grpcAddress),
		WithHTTPAddress(httpAddress),
		WithMetricsAddress(metricsAddress),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2 * time.Second),
	}
	srv := NewServer(append(base, opts...)...)

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- srv.Run(ctx) }()
	t.Cleanup(cancel)

	// The listeners are bound in PreRun, before anything serves: a dial that succeeds
	// proves nothing. Wait for the HTTP servers to answer. The gateway registers its
	// handlers only once the gRPC server has begun to serve, so it answering says
	// that one does as well, without a call that the tests would then count.
	for _, url := range []string{r.httpURL + "/health", r.metricsURL + "/metrics"} {
		require.Eventually(t, func() bool {
			resp, err := noKeepAlive.Get(url) //nolint:noctx // bounded by the client timeout
			if err != nil {
				return false
			}
			return resp.Body.Close() == nil
		}, 5*time.Second, 20*time.Millisecond, "%s did not answer", url)
	}
	return r
}

// stop cancels the server and returns what Run returned.
func (r *running) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
		return nil
	}
}
