package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server/internal/gateway"
	grpcserver "github.com/legrch/netgex/server/internal/grpc"
)

// The config can carry a budget and the gateway can accept one, and the service
// can still be unbounded — because nothing joined them. Cutting the join broke
// no test in this module until this file existed, which is why the join is what
// it tests, not the option and not the field.
func TestGatewayOptionsCarryTheHTTPBudget(t *testing.T) {
	s := &Server{cfg: &config.Config{
		HTTPReadTimeout:       11 * time.Second,
		HTTPReadHeaderTimeout: 3 * time.Second,
		HTTPWriteTimeout:      0,
		HTTPIdleTimeout:       77 * time.Second,
	}}

	// Build a gateway with exactly what the server would pass it, then ask the
	// listener what it ended up with. Asserting on the option list would only
	// prove an option was created.
	gw := gateway.NewServer(nil, time.Second, ":0", "127.0.0.1:0", s.gatewayOptions()...)

	assert.Equal(t, 11*time.Second, gw.HTTPServer().ReadTimeout,
		"the read budget must reach the listener; this is the line whose absence nothing caught")
	assert.Equal(t, 3*time.Second, gw.HTTPServer().ReadHeaderTimeout)
	assert.Equal(t, 77*time.Second, gw.HTTPServer().IdleTimeout)
	assert.Zero(t, gw.HTTPServer().WriteTimeout,
		"a zero write budget must stay unlimited, or server-streaming is silently truncated")
}

func TestGatewayOptionsApplyTheBudgetLast(t *testing.T) {
	// Swagger is the one conditional option above the budget. With it enabled the
	// budget must still be the last word, or an option added later could drop it.
	s := &Server{cfg: &config.Config{
		SwaggerEnabled:  true,
		SwaggerDir:      "docs",
		HTTPReadTimeout: 5 * time.Second,
	}}
	gw := gateway.NewServer(nil, time.Second, ":0", "127.0.0.1:0", s.gatewayOptions()...)
	assert.Equal(t, 5*time.Second, gw.HTTPServer().ReadTimeout)
}

const (
	unaryMethod  = "/netgex.test.Calls/Unary"
	streamMethod = "/netgex.test.Calls/Stream"
)

// calls is a hand-written gRPC service with one unary and one streaming method,
// both doing what the test tells them to.
type calls struct{ handle func() error }

func (c calls) RegisterGRPC(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Calls",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Unary",
			Handler: func(_ any, ctx context.Context, dec func(any) error, chain grpc.UnaryServerInterceptor) (any, error) {
				in := new(emptypb.Empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				handler := func(context.Context, any) (any, error) { return new(emptypb.Empty), c.handle() }
				if chain == nil {
					return handler(ctx, in)
				}
				return chain(ctx, in, &grpc.UnaryServerInfo{FullMethod: unaryMethod}, handler)
			},
		}},
		Streams: []grpc.StreamDesc{{
			StreamName:    "Stream",
			ServerStreams: true,
			Handler:       func(any, grpc.ServerStream) error { return c.handle() },
		}},
	}, c)
}

func (calls) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

// worker runs until its context ends, and its Shutdown waits for that.
type worker struct{ done chan struct{} }

func (worker) PreRun(context.Context) error { return nil }

func (w worker) Run(ctx context.Context) error {
	<-ctx.Done()
	close(w.done)
	return nil
}

func (w worker) Shutdown(ctx context.Context) error {
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Processes stop in reverse order of their start: the HTTP gateway first, then
// gRPC, telemetry and the application's own, and the diagnostic servers last.
func TestServer_StopOrder(t *testing.T) {
	srv := NewServer(WithLogger(testkit.QuietLogger()), WithTelemetry(), WithPprof(true), WithProcesses(worker{}))

	processes := srv.buildProcesses().processes

	names := make([]string, len(processes))
	for i := len(processes) - 1; i >= 0; i-- { // the order of stopping
		names[len(processes)-1-i] = fmt.Sprintf("%T", processes[i])
	}
	assert.Equal(t, []string{
		"*gateway.Server", "*grpc.Server", "*telemetry.Service", "server.worker", "*pprof.Server", "*metrics.Server",
	}, names)
}

// recordingGateway notes that the gateway registered it.
type recordingGateway struct {
	calls
	registered chan struct{}
}

func (r recordingGateway) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	close(r.registered)
	return nil
}

// The gateway of a server waits for the gRPC server of that server to serve before
// it registers: the two are started at the same time, and a registrar is allowed
// to call the gRPC server.
func TestServer_GatewayWaitsForTheGRPCServerToServe(t *testing.T) {
	registrar := recordingGateway{calls{func() error { return nil }}, make(chan struct{})}
	srv := NewServer(
		WithLogger(testkit.QuietLogger()),
		WithGRPCAddress(testkit.FreeAddress(t)),
		WithHTTPAddress(testkit.FreeAddress(t)),
		WithMetricsAddress(testkit.FreeAddress(t)),
		WithServices(registrar),
	)
	built := srv.buildProcesses()
	var grpcServer *grpcserver.Server
	var gatewayServer *gateway.Server
	for _, process := range built.processes {
		switch p := process.(type) {
		case *grpcserver.Server:
			grpcServer = p
		case *gateway.Server:
			gatewayServer = p
		}
	}
	require.NotNil(t, grpcServer)
	require.NotNil(t, gatewayServer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, p := range []Process{grpcServer, gatewayServer} {
		require.NoError(t, p.PreRun(ctx))
		t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	}
	go func() { _ = gatewayServer.Run(ctx) }()

	select {
	case <-registrar.registered:
		t.Fatal("the gateway registered before the gRPC server served")
	case <-time.After(300 * time.Millisecond):
	}

	go func() { _ = grpcServer.Run(ctx) }()
	testkit.Receive(t, registrar.registered)
}
