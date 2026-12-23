package gateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/service"
)

// mockServiceRegistrar implements service.Registrar for testing
type mockServiceRegistrar struct {
	mock.Mock
}

func (m *mockServiceRegistrar) RegisterGRPC(srv *grpc.Server) {
	m.Called(srv)
}

func (m *mockServiceRegistrar) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	args := m.Called(ctx, mux, endpoint, opts)
	return args.Error(0)
}

func TestNewServer(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	grpcAddress := ":50051"
	httpAddress := ":8080"

	// Act
	server := NewServer(logger, closeTimeout, grpcAddress, httpAddress)

	// Assert
	assert.NotNil(t, server)
	assert.Equal(t, logger, server.logger)
	assert.Equal(t, closeTimeout, server.closeTimeout)
	assert.Equal(t, grpcAddress, server.grpcAddress)
	assert.Equal(t, httpAddress, server.httpAddress)
	assert.Equal(t, httpAddress, server.server.Addr)
	assert.NotNil(t, server.jsonConfig)
}

func TestWithServices(t *testing.T) {
	// Arrange
	server := &Server{
		registrars: []service.Registrar{},
	}

	// Create mocks
	svc1 := new(mockServiceRegistrar)
	svc2 := new(mockServiceRegistrar)

	// Act
	WithServices(svc1, svc2)(server)

	// Assert
	assert.Len(t, server.registrars, 2)
	assert.Contains(t, server.registrars, svc1)
	assert.Contains(t, server.registrars, svc2)
}

func TestWithMuxOptions(t *testing.T) {
	// Arrange
	srv := &Server{}
	opt1 := runtime.WithMarshalerOption("application/json", &runtime.JSONPb{})
	opt2 := runtime.WithErrorHandler(func(
		_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, _ http.ResponseWriter, _ *http.Request, _ error,
	) {
	})

	// Act
	opt := WithMuxOptions(opt1, opt2)
	opt(srv)

	// Assert
	assert.Len(t, srv.muxOptions, 2)
}

func TestWithIncomingHeaderMatcher(t *testing.T) {
	// Arrange
	srv := &Server{}
	matcher := func(s string) (string, bool) {
		return s, true
	}

	// Act
	opt := WithIncomingHeaderMatcher(matcher)
	opt(srv)

	// Assert
	assert.NotNil(t, srv.incomingHeaderMatcher)
	result, ok := srv.incomingHeaderMatcher("test")
	assert.Equal(t, "test", result)
	assert.True(t, ok)
}

func TestWithOutgoingHeaderMatcher(t *testing.T) {
	// Arrange
	srv := &Server{}
	matcher := func(s string) (string, bool) {
		return s, true
	}

	// Act
	opt := WithOutgoingHeaderMatcher(matcher)
	opt(srv)

	// Assert
	assert.NotNil(t, srv.outgoingHeaderMatcher)
	result, ok := srv.outgoingHeaderMatcher("test")
	assert.Equal(t, "test", result)
	assert.True(t, ok)
}

func TestWithCORS(t *testing.T) {
	// Arrange
	srv := &Server{}
	corsOptions := &cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST"},
	}

	// Act
	opt := WithCORS(corsOptions)
	opt(srv)

	// Assert
	assert.True(t, srv.corsEnabled)
	assert.Equal(t, *corsOptions, srv.corsOptions)
}

func TestWithPprof(t *testing.T) {
	// Arrange
	srv := &Server{}

	// Act
	opt := WithPprof(true)
	opt(srv)

	// Assert
	assert.True(t, srv.pprofEnabled)
}

func TestWithSwagger(t *testing.T) {
	// Arrange
	srv := &Server{}
	dir := "/api/swagger"
	basePath := "/api/v1"

	// Act
	opt := WithSwagger(dir, basePath)
	opt(srv)

	// Assert
	assert.True(t, srv.swaggerEnabled)
	assert.Equal(t, dir, srv.swaggerDir)
	assert.Equal(t, basePath, srv.swaggerBasePath)
}

func TestWithJSONConfig(t *testing.T) {
	// Arrange
	srv := &Server{}
	config := &JSONConfig{
		UseProtoNames:   false,
		EmitUnpopulated: false,
		UseEnumNumbers:  false,
		AllowPartial:    false,
		Multiline:       false,
		Indent:          "    ",
	}

	// Act
	opt := WithJSONConfig(config)
	opt(srv)

	// Assert
	assert.Equal(t, config, srv.jsonConfig)
}

func TestServer_PreRun(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	grpcAddress := ":50051"
	httpAddress := "127.0.0.1:0"

	// Create server
	srv := NewServer(logger, closeTimeout, grpcAddress, httpAddress)

	// Act
	err := srv.PreRun(context.Background())

	// Assert
	assert.NoError(t, err)
	assert.NoError(t, srv.Shutdown(context.Background()))
}

// The address is bound in PreRun and given back by a Shutdown that no Run came
// before.
func TestServer_PreRunBindsTheAddress(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := taken.Addr().String()

	srv := NewServer(logger, time.Second, ":50051", address)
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

func TestServer_Run_RegisterHTTPError(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	grpcAddress := ":50051"
	httpAddress := ":8081"

	// Create mock registrar that returns an error
	registrar := new(mockServiceRegistrar)
	registrar.On("RegisterHTTP", mock.Anything, mock.Anything, grpcAddress, mock.Anything).Return(assert.AnError)

	// Create server
	srv := NewServer(
		logger,
		closeTimeout,
		grpcAddress,
		httpAddress,
		WithServices(registrar),
	)

	// Act
	err := srv.Run(context.Background())

	// Assert
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to register gateway")
	registrar.AssertExpectations(t)
}

func TestServer_Shutdown(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	grpcAddress := ":50051"
	httpAddress := ":8081"

	// Create a test server that we can control
	testServer := &http.Server{}

	// Create gateway server with a mock HTTP server
	srv := NewServer(logger, closeTimeout, grpcAddress, httpAddress)
	srv.server = testServer

	// Act
	err := srv.Shutdown(context.Background())

	// Assert
	assert.NoError(t, err)
}

// A drain that runs out of time, when closing the connections then succeeds, is
// one failure and comes back as one: not as a join of the drain error and nil.
func TestServer_ShutdownReturnsTheDrainErrorAlone(t *testing.T) {
	srv := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), 100*time.Millisecond, ":50051", "127.0.0.1:0")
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

// healthRegistrar is a registrar that calls the gRPC server while it registers,
// as one that waits for it to be ready does, with a deadline of its own and not
// waiting for the connection.
type healthRegistrar struct {
	deadline time.Duration
	calledAt chan time.Time
	err      chan error
}

func (healthRegistrar) RegisterGRPC(*grpc.Server) {}

func (h healthRegistrar) RegisterHTTP(_ context.Context, _ *runtime.ServeMux, address string, _ []grpc.DialOption) error {
	h.calledAt <- time.Now()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err == nil {
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), h.deadline)
		defer cancel()
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	}
	h.err <- err
	return err
}

// bindDelayed binds a gRPC server and serves it after delay, closing serving
// right before, as the server of netgex does.
func bindDelayed(t *testing.T, delay time.Duration) (address string, serving <-chan struct{}) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	t.Cleanup(srv.Stop)

	ready := make(chan struct{})
	go func() {
		time.Sleep(delay)
		close(ready)
		_ = srv.Serve(lis)
	}()
	return lis.Addr().String(), ready
}

// The gateway registers its handlers once the gRPC server serves: its address is
// bound long before, and a registrar that calls the server with a deadline and
// without waiting for the connection would fail in the gap.
func TestServer_RegistersOnceTheGRPCServerServes(t *testing.T) {
	const delay = time.Second
	address, serving := bindDelayed(t, delay)
	registrar := healthRegistrar{deadline: 300 * time.Millisecond, calledAt: make(chan time.Time, 1), err: make(chan error, 1)}

	srv := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, address, "127.0.0.1:0",
		WithServices(registrar), WithServing(serving))
	require.NoError(t, srv.PreRun(context.Background()))
	began := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Shutdown(context.Background())
	})

	select {
	case <-srv.Registered():
	case err := <-done:
		t.Fatalf("the gateway failed to register: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the gateway did not register")
	}
	assert.GreaterOrEqual(t, (<-registrar.calledAt).Sub(began), delay-100*time.Millisecond,
		"the gateway registered before the gRPC server served")
	require.NoError(t, <-registrar.err)
}

// A stop before the gRPC server serves ends the gateway without registering.
func TestServer_StopBeforeTheGRPCServerServesRegistersNothing(t *testing.T) {
	registrar := healthRegistrar{deadline: time.Second, calledAt: make(chan time.Time, 1), err: make(chan error, 1)}
	srv := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, "127.0.0.1:1", "127.0.0.1:0",
		WithServices(registrar), WithServing(make(chan struct{})))
	require.NoError(t, srv.PreRun(context.Background()))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway did not stop")
	}
	assert.Empty(t, registrar.calledAt, "the gateway registered before the gRPC server served")
	select {
	case <-srv.Registered():
		t.Fatal("the gateway reports it registered")
	default:
	}
}

// goexitingError is an error of the application whose Error method ends the goroutine
// that asks for its text.
type goexitingError struct{}

func (goexitingError) Error() string { goruntime.Goexit(); return "" }

// A registrar that fails with an error that cannot be asked for its text does not end
// the goroutine of Run: the error is returned as it is, and its text is nobody's
// business until the caller asks.
func TestServer_Run_RegisterHTTPErrorIsNotAskedForItsText(t *testing.T) {
	registrar := new(mockServiceRegistrar)
	registrar.On("RegisterHTTP", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(goexitingError{})
	srv := NewServer(slog.New(slog.NewJSONHandler(io.Discard, nil)), time.Second, ":50051", ":8081", WithServices(registrar))

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }() // not returned to, if Run's goroutine is ended

	select {
	case err := <-result:
		require.ErrorIs(t, err, goexitingError{})
	case <-time.After(5 * time.Second):
		t.Fatal("Run asked the error of the application for its text, and its goroutine ended")
	}
}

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
	backend := testkit.Receive(t, reg.got)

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
	testkit.Receive(t, hang.entered)

	cancelRun() // what a SIGTERM does
	shutdown := make(chan error, 1)
	go func() { shutdown <- s.Shutdown(context.Background()) }()

	time.Sleep(100 * time.Millisecond)
	require.NoError(t, backend.Err(), "backend context ended while a request was still in flight")

	release()
	require.NoError(t, testkit.Receive(t, shutdown))
	assert.Equal(t, http.StatusOK, testkit.Receive(t, status))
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
	assert.ErrorIs(t, testkit.Receive(t, result), context.Canceled)
}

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
	testkit.Receive(t, hang.entered)

	err := s.Shutdown(context.Background())
	require.ErrorIs(t, err, context.DeadlineExceeded, "the missed deadline is still reported")

	select {
	case err := <-clientErr:
		require.Error(t, err, "the hung request's connection must be cut")
	case <-time.After(2 * time.Second):
		t.Fatal("the connection stayed open after the shutdown deadline")
	}
}

// A slow BODY is the case ReadHeaderTimeout never covered, and the case that was
// measured in production: two requests held open for roughly 183 s and 420 s,
// both ended by the client. These tests drive a real socket rather than reading
// a struct field, because the question is what the SERVER does, and a field can
// be set and never reach the listener.
func serveWith(t *testing.T, apply func(*http.Server)) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	apply(srv)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln
}

// dripBody sends valid headers promptly and then a body one byte at a time,
// reporting how long the server tolerated it and whether the server hung up.
func dripBody(t *testing.T, addr string, budget time.Duration) (time.Duration, bool) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	const declared = 40
	head := fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", declared)
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write headers: %v", err)
	}

	start := time.Now()
	_ = conn.SetDeadline(time.Now().Add(budget))
	for range declared {
		if _, err := conn.Write([]byte("a")); err != nil {
			return time.Since(start), true // the server hung up on us
		}
		time.Sleep(30 * time.Millisecond)
	}
	// The body finished; see whether an answer comes or the connection is dead.
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		return time.Since(start), true
	}
	return time.Since(start), false
}

func TestReadHeaderTimeoutDoesNotBoundASlowBody(t *testing.T) {
	// The state this change came from, kept as a test: with only the header
	// budget set, a dribbling body is served to completion. If this ever starts
	// failing, net/http changed its semantics and the whole reasoning above needs
	// re-reading — that is worth knowing loudly.
	ln := serveWith(t, func(*http.Server) {})
	elapsed, closed := dripBody(t, ln.Addr().String(), 5*time.Second)
	if closed {
		t.Fatalf("ReadHeaderTimeout alone unexpectedly bounded the body after %v", elapsed)
	}
}

func TestReadTimeoutBoundsASlowBody(t *testing.T) {
	ln := serveWith(t, func(s *http.Server) { s.ReadTimeout = 200 * time.Millisecond })
	elapsed, closed := dripBody(t, ln.Addr().String(), 5*time.Second)
	if !closed {
		t.Fatalf("a dribbling body survived a 200ms ReadTimeout (%v)", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the body was bounded, but only after %v", elapsed)
	}
}

func TestWithTimeoutsReachesTheListener(t *testing.T) {
	// The wiring, not the field: an option that sets a struct nobody serves with
	// is exactly the shape of a fix that buys nothing.
	s := NewServer(nil, time.Second, ":0", "127.0.0.1:0",
		WithTimeouts(150*time.Millisecond, 5*time.Second, 0, 90*time.Second))
	if s.server.ReadTimeout != 150*time.Millisecond {
		t.Fatalf("ReadTimeout not applied: %v", s.server.ReadTimeout)
	}
	if s.server.IdleTimeout != 90*time.Second {
		t.Fatalf("IdleTimeout not applied: %v", s.server.IdleTimeout)
	}
	if s.server.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout must stay unlimited when asked for 0, got %v", s.server.WriteTimeout)
	}
}

func TestOutgoingTrailer(t *testing.T) {
	for key, want := range map[string]bool{
		"x-step": true, "x-own-bin": true, "grpc-status-details-bin": false, "Grpc-Status-Details-Bin": false,
	} {
		if name, ok := outgoingTrailer(key); ok != want || name != "Grpc-Trailer-"+key {
			t.Errorf("outgoingTrailer(%q) = %q, %v", key, name, ok)
		}
	}
}
