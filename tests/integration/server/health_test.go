package server_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

func healthOf(t *testing.T, conn *grpc.ClientConn, name string) healthpb.HealthCheckResponse_ServingStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: name})
	if err != nil {
		return healthpb.HealthCheckResponse_UNKNOWN
	}
	return resp.GetStatus()
}

// slowHTTP mounts GET /slow, which holds up the gateway's drain until released.
type slowHTTP struct{ entered, release chan struct{} }

func (slowHTTP) RegisterGRPC(*grpc.Server) {}

func (s slowHTTP) RegisterHTTP(_ context.Context, mux *runtime.ServeMux, _ string, _ []grpc.DialOption) error {
	return mux.HandlePath(http.MethodGet, "/slow", func(http.ResponseWriter, *http.Request, map[string]string) {
		close(s.entered)
		<-s.release
	})
}

func TestServer_HealthServer(t *testing.T) {
	healthServer := health.NewServer()
	slow := slowHTTP{entered: make(chan struct{}), release: make(chan struct{})}
	r := start(t, server.WithHealthCheck(false), server.WithHealthServer(healthServer), server.WithServices(slow))
	conn := dial(t, r.grpcAddress)
	release := sync.OnceFunc(func() { close(slow.release) })
	defer release()

	assert.Equal(t, healthpb.HealthCheckResponse_SERVING, healthOf(t, conn, ""))
	healthServer.SetServingStatus("database", healthpb.HealthCheckResponse_NOT_SERVING)
	assert.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, healthOf(t, conn, "database"))

	go func() {
		resp, err := noKeepAlive.Get(r.httpURL + "/slow") //nolint:noctx // bounded by the client timeout
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	testkit.Receive(t, slow.entered)
	r.cancel()

	// The gateway is still draining, and gRPC already says not to send more
	assert.Eventually(t, func() bool {
		return healthOf(t, conn, "") == healthpb.HealthCheckResponse_NOT_SERVING
	}, time.Second, 20*time.Millisecond)
	select {
	case <-r.done:
		t.Fatal("the server stopped before the request was released")
	default:
	}

	release()
	require.NoError(t, r.stop(t))
}

// netgex's own health service reports the same, without any option.
func TestServer_OwnHealthServer(t *testing.T) {
	r := start(t)
	assert.Equal(t, healthpb.HealthCheckResponse_SERVING, healthOf(t, dial(t, r.grpcAddress), ""))
	require.NoError(t, r.stop(t))
}
