package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// ctxRegistrar records the context the generated gateway code would tie its
// backend connection to.
type ctxRegistrar struct {
	hangRegistrar
	got chan context.Context
}

func (c ctxRegistrar) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	c.got <- ctx
	return c.hangRegistrar.RegisterHTTP(ctx, mux, endpoint, opts)
}

// Generated Register...HandlerFromEndpoint closes its backend connection when the
// context it was given is done. That must not happen while requests drain.
func TestServer_BackendContextOutlivesTheDrain(t *testing.T) {
	hang := hangRegistrar{entered: make(chan struct{}), release: make(chan struct{})}
	reg := ctxRegistrar{hangRegistrar: hang, got: make(chan context.Context, 1)}
	release := sync.OnceFunc(func() { close(hang.release) })
	defer release()
	s, url, cancelRun := runGateway(t, 5*time.Second, reg)
	backend := receive(t, reg.got)

	status := make(chan int, 1)
	go func() {
		resp, err := http.Get(url + "/hang") //nolint:noctx // released below
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	receive(t, hang.entered)

	cancelRun() // what a SIGTERM does
	shutdown := make(chan error, 1)
	go func() { shutdown <- s.Shutdown(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	require.NoError(t, backend.Err(), "backend context ended while a request was still in flight")

	release()
	require.NoError(t, receive(t, shutdown))
	assert.Equal(t, http.StatusOK, receive(t, status))
	assert.Eventually(t, func() bool { return backend.Err() != nil }, time.Second, 10*time.Millisecond,
		"backend context must end once the drain is over")
}

// slowRegistrar takes until its context ends to register.
type slowRegistrar struct{ hangRegistrar }

func (slowRegistrar) RegisterHTTP(ctx context.Context, _ *runtime.ServeMux, _ string, _ []grpc.DialOption) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestServer_CancelStopsRegistration(t *testing.T) {
	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, "127.0.0.1:1", "127.0.0.1:0",
		WithServices(slowRegistrar{}))
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- s.Run(ctx) }()

	cancel()
	assert.ErrorIs(t, receive(t, result), context.Canceled)
}
