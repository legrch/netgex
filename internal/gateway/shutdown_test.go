package gateway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/service"
)

// hangRegistrar mounts GET /hang, a request that only ends when the test says so.
type hangRegistrar struct {
	entered chan struct{}
	release chan struct{}
}

func (hangRegistrar) RegisterGRPC(*grpc.Server) {}

func (h hangRegistrar) RegisterHTTP(_ context.Context, mux *runtime.ServeMux, _ string, _ []grpc.DialOption) error {
	return mux.HandlePath(http.MethodGet, "/hang", func(w http.ResponseWriter, _ *http.Request, _ map[string]string) {
		close(h.entered)
		<-h.release
		w.WriteHeader(http.StatusOK)
	})
}

var _ service.Registrar = hangRegistrar{}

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

func runGateway(t *testing.T, closeTimeout time.Duration, registrar service.Registrar) (*Server, string, context.CancelFunc) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), closeTimeout, "127.0.0.1:1", address,
		WithServices(registrar))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = s.Run(ctx) }()

	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		return err == nil && conn.Close() == nil
	}, 5*time.Second, 20*time.Millisecond)
	return s, "http://" + address, cancel
}

func TestServer_ShutdownClosesConnectionsAfterDeadline(t *testing.T) {
	hang := hangRegistrar{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(hang.release)
	s, url, _ := runGateway(t, 200*time.Millisecond, hang)

	clientErr := make(chan error, 1)
	go func() {
		resp, err := http.Get(url + "/hang") //nolint:noctx // the server ends this request
		if err == nil {
			err = resp.Body.Close()
		}
		clientErr <- err
	}()
	receive(t, hang.entered)

	err := s.Shutdown(context.Background())
	require.ErrorIs(t, err, context.DeadlineExceeded, "the missed deadline is still reported")

	select {
	case err := <-clientErr:
		assert.Error(t, err, "the hung request's connection must be cut")
	case <-time.After(2 * time.Second):
		t.Fatal("the connection stayed open after the shutdown deadline")
	}
}
