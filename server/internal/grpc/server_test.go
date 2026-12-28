package grpc

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
)

func TestNewServer(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	address := ":50051"
	serviceRegistrar := new(registrar)

	// Act
	server := NewServer(
		logger,
		closeTimeout,
		address,
		WithServices(serviceRegistrar),
	)

	// Assert
	assert.NotNil(t, server)
	assert.Equal(t, logger, server.logger)
	assert.Equal(t, closeTimeout, server.closeTimeout)
	assert.Equal(t, address, server.address)
	assert.Len(t, server.registrars, 1)
	assert.False(t, server.reflectionEnabled)
	assert.True(t, server.healthCheckEnabled)
}

func TestNewServerWithOptions(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	address := ":50051"

	service := new(registrar)

	unaryInterceptor := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(ctx, req)
	}

	streamInterceptor := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, ss)
	}

	// Act
	server := NewServer(
		logger,
		closeTimeout,
		address,
		WithServices(service),
		WithUnaryInterceptors(unaryInterceptor),
		WithStreamInterceptors(streamInterceptor),
		WithReflection(true),
		WithHealthCheck(false),
	)

	// Assert
	assert.NotNil(t, server)
	assert.Equal(t, logger, server.logger)
	assert.Equal(t, closeTimeout, server.closeTimeout)
	assert.Equal(t, address, server.address)
	assert.Len(t, server.registrars, 1)
	assert.Len(t, server.unaryInterceptors, 1)
	assert.Len(t, server.streamInterceptors, 1)
	assert.True(t, server.reflectionEnabled)
	assert.False(t, server.healthCheckEnabled)
}

func TestServer_PreRun(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	address := "127.0.0.1:0"

	registrar1 := new(registrar)
	t.Cleanup(func() { assert.Equal(t, 1, registrar1.registered) })

	registrar2 := new(registrar)
	t.Cleanup(func() { assert.Equal(t, 1, registrar2.registered) })

	// Act
	srv := NewServer(
		logger,
		closeTimeout,
		address,
		WithServices(registrar1, registrar2),
	)
	err := srv.PreRun(context.Background())

	// Assert
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.Background())) })
	assert.NotNil(t, srv.server)
}

func TestServer_RunAndShutdown(t *testing.T) {
	// Skip in short mode
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second

	// Use random port for tests
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	address := listener.Addr().String()
	listener.Close() // Close so the server can use it

	// Create service registrar mock
	service := new(registrar)
	t.Cleanup(func() { assert.Equal(t, 1, service.registered) })

	// Create server
	srv := NewServer(
		logger,
		closeTimeout,
		address,
		WithServices(service),
		WithHealthCheck(true),
	)

	// PreRun
	err = srv.PreRun(context.Background())
	require.NoError(t, err)

	// Run server in background
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Run(ctx)
	}()

	// Give server time to start
	time.Sleep(100 * time.Millisecond)

	// Test connection by checking health
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	healthClient := grpc_health_v1.NewHealthClient(conn)
	healthResp, err := healthClient.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	assert.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, healthResp.Status)

	// Shutdown server
	err = srv.Shutdown(ctx)
	require.NoError(t, err)

	// Check server stopped
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(1 * time.Second):
		t.Fatal("server did not shut down in time")
	}
}

// The address is bound in PreRun, so that an address that is taken fails the
// start before anything is published or started, and a server that fails to bind
// never gets as far as Run.
func TestServer_PreRun_ListenError(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// Use a port that's already in use to cause an error
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	defer listener.Close()

	srv := NewServer(logger, 5*time.Second, listener.Addr().String())

	err = srv.PreRun(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to listen")
}

// A server that was not prepared has neither an address nor a gRPC server: Run
// says so, rather than binding one itself.
func TestServer_RunBeforePreRun(t *testing.T) {
	srv := NewServer(slog.New(slog.NewJSONHandler(io.Discard, nil)), time.Second, "127.0.0.1:0")

	require.ErrorIs(t, srv.Run(context.Background()), ErrRunBeforePreRun)
	assert.False(t, closed(srv.Serving()), "a server that did not serve reports that it does")
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// The server tells when it serves: not when it is prepared, with its address
// bound but nobody accepting connections, but once it runs.
func TestServer_ServingIsClosedOnceTheServerRuns(t *testing.T) {
	service := new(registrar)
	t.Cleanup(func() { assert.Equal(t, 1, service.registered) })
	srv := NewServer(slog.New(slog.NewJSONHandler(io.Discard, nil)), time.Second, "127.0.0.1:0",
		WithServices(service), WithHealthCheck(true))
	require.NoError(t, srv.PreRun(context.Background()))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	address := srv.listener.Addr().String()
	assert.False(t, closed(srv.Serving()), "a prepared server reports that it serves")

	go func() { _ = srv.Run(context.Background()) }()

	select {
	case <-srv.Serving():
	case <-time.After(5 * time.Second):
		t.Fatal("the server never reported that it serves")
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
}

// registrar counts how often it was asked to register its service.
type registrar struct{ registered int }

func (r *registrar) RegisterGRPC(*grpc.Server) { r.registered++ }

func (*registrar) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

// A service registered on the gRPC server after PreRun, which the registered
// hook has not seen, is reported before the server starts to serve.
func TestServer_RunReportsLateRegisteredServices(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	hook := func(services map[string]grpc.ServiceInfo) {
		mu.Lock()
		defer mu.Unlock()
		for name := range services {
			seen[name] = true
		}
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, address, WithRegisteredHook(hook))
	require.NoError(t, s.PreRun(context.Background()))
	mu.Lock()
	assert.False(t, seen["netgex.test.Counted"])
	mu.Unlock()

	counted{runs: make(chan struct{}, 1)}.register(s.server)
	go func() { _ = s.Run(context.Background()) }()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen["netgex.test.Counted"]
	}, 5*time.Second, 10*time.Millisecond)
}

// late registers a service of the test kit the generated way.
type late func(*grpc.Server)

func (l late) RegisterGRPC(s *grpc.Server) { l(s) }

func (late) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

// The generated registration looks at no option. The server does not start with options
// that contradict each other.
func TestServer_RefusesContradictions(t *testing.T) {
	const closed = "/netgex.testweb.v1.Web/Get is internal"
	fake.Contradiction()
	web := func(s *grpc.Server) {
		s.RegisterService(&grpc.ServiceDesc{
			ServiceName: "netgex.testweb.v1.Web", HandlerType: (*any)(nil), Methods: []grpc.MethodDesc{{MethodName: "Get"}},
		}, struct{}{})
	}
	ledger := func(s *grpc.Server) { testapi.RegisterLedgerServer(s, nil) }
	start := func(register late) (*Server, error) {
		s := NewServer(slog.New(slog.DiscardHandler), time.Second, "127.0.0.1:0", WithServices(register))
		t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
		err := s.PreRun(t.Context())
		return s, err
	}

	_, err := start(web)
	require.ErrorContains(t, err, closed)

	s, err := start(ledger)
	require.NoError(t, err)
	web(s.server) // after PreRun
	require.ErrorContains(t, s.Run(t.Context()), closed)
}
