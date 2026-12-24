package server

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
)

// mockRegistrar implements service.Registrar
type mockRegistrar struct{}

func (*mockRegistrar) RegisterGRPC(*grpc.Server) {}
func (*mockRegistrar) RegisterHTTP(_ context.Context, _ *runtime.ServeMux, _ string, _ []grpc.DialOption) error {
	return nil
}

// mockProcess implements Process
type mockProcess struct{}

func (*mockProcess) PreRun(_ context.Context) error   { return nil }
func (*mockProcess) Run(_ context.Context) error      { return nil }
func (*mockProcess) Shutdown(_ context.Context) error { return nil }

func TestWithLogger(t *testing.T) {
	// Arrange
	s := &Server{}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// Act
	opt := WithLogger(logger)
	opt(s)

	// Assert
	assert.Equal(t, logger, s.logger)
}

func TestWithConfig(t *testing.T) {
	// Arrange
	s := &Server{}
	cfg := &config.Config{
		GRPCAddress: ":50051",
		HTTPAddress: ":8081",
	}

	// Act
	opt := WithConfig(cfg)
	opt(s)

	// Assert
	assert.Equal(t, cfg, s.cfg)
}

func TestWithServices(t *testing.T) {
	// Arrange
	s := &Server{}
	svc1 := &mockRegistrar{}
	svc2 := &mockRegistrar{}

	// Act
	opt := WithServices(svc1, svc2)
	opt(s)

	// Assert
	assert.Len(t, s.services, 2)
	assert.Contains(t, s.services, svc1)
	assert.Contains(t, s.services, svc2)
}

func TestWithProcesses(t *testing.T) {
	// Arrange
	s := &Server{}
	p1 := &mockProcess{}
	p2 := &mockProcess{}

	// Act
	opt := WithProcesses(p1, p2)
	opt(s)

	// Assert
	assert.Len(t, s.processes, 2)
	assert.Contains(t, s.processes, p1)
	assert.Contains(t, s.processes, p2)
}

func TestWithGRPCServerOptions(t *testing.T) {
	// Arrange
	s := &Server{}
	opt1 := grpc.MaxRecvMsgSize(4096)
	opt2 := grpc.MaxSendMsgSize(4096)

	// Act
	o := WithGRPCServerOptions(opt1, opt2)
	o(s)

	// Assert
	assert.Len(t, s.grpcServerOptions, 2)
}

func TestWithGRPCUnaryInterceptors(t *testing.T) {
	// Arrange
	s := &Server{}
	interceptor1 := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(ctx, req)
	}
	interceptor2 := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(ctx, req)
	}

	// Act
	o := WithGRPCUnaryInterceptors(interceptor1, interceptor2)
	o(s)

	// Assert
	assert.Len(t, s.grpcUnaryServerInterceptors, 2)
}

func TestWithGRPCStreamInterceptors(t *testing.T) {
	// Arrange
	s := &Server{}
	interceptor1 := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, ss)
	}
	interceptor2 := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, ss)
	}

	// Act
	o := WithGRPCStreamInterceptors(interceptor1, interceptor2)
	o(s)

	// Assert
	assert.Len(t, s.grpcStreamServerInterceptors, 2)
}

func TestWithGatewayMuxOptions(t *testing.T) {
	// Arrange
	s := &Server{}
	opt1 := runtime.WithMarshalerOption("application/json", &runtime.JSONPb{})
	opt2 := runtime.WithErrorHandler(func(
		_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, _ http.ResponseWriter, _ *http.Request, _ error,
	) {
	})

	// Act
	o := WithGatewayMuxOptions(opt1, opt2)
	o(s)

	// Assert
	assert.Len(t, s.gwServerMuxOptions, 2)
}

func TestWithGatewayCORS(t *testing.T) {
	// Arrange
	s := &Server{}
	corsOpts := cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST"},
	}

	// Act
	o := WithGatewayCORS(corsOpts)
	o(s)

	// Assert
	assert.True(t, s.gwCORSEnabled)
	assert.Equal(t, corsOpts, s.gwCORSOptions)
}

func TestConfigShortcuts(t *testing.T) {
	tests := []struct {
		name     string
		option   Option
		validate func(*testing.T, *Server)
	}{
		{
			name:   "WithGRPCAddress",
			option: WithGRPCAddress(":50051"),
			validate: func(t *testing.T, s *Server) {
				assert.Equal(t, ":50051", s.cfg.GRPCAddress)
			},
		},
		{
			name:   "WithHTTPAddress",
			option: WithHTTPAddress(":8081"),
			validate: func(t *testing.T, s *Server) {
				assert.Equal(t, ":8081", s.cfg.HTTPAddress)
			},
		},
		{
			name:   "WithMetricsAddress",
			option: WithMetricsAddress(":9092"),
			validate: func(t *testing.T, s *Server) {
				assert.Equal(t, ":9092", s.cfg.MetricsAddress)
			},
		},
		{
			name:   "WithPprofAddress",
			option: WithPprofAddress(":6061"),
			validate: func(t *testing.T, s *Server) {
				assert.Equal(t, ":6061", s.cfg.PprofAddress)
			},
		},
		{
			name:   "WithCloseTimeout",
			option: WithCloseTimeout(5 * time.Second),
			validate: func(t *testing.T, s *Server) {
				assert.Equal(t, 5*time.Second, s.cfg.CloseTimeout)
			},
		},
		{
			name:   "WithReflection",
			option: WithReflection(false),
			validate: func(t *testing.T, s *Server) {
				assert.False(t, s.cfg.ReflectionEnabled)
			},
		},
		{
			name:   "WithHealthCheck",
			option: WithHealthCheck(false),
			validate: func(t *testing.T, s *Server) {
				assert.False(t, s.cfg.HealthCheckEnabled)
			},
		},
		{
			name:   "WithRequestLogging on",
			option: WithRequestLogging(true),
			validate: func(t *testing.T, s *Server) {
				assert.True(t, s.cfg.RequestLogging)
			},
		},
		{
			name:   "WithRequestLogging off",
			option: func(s *Server) { s.cfg.RequestLogging = true; WithRequestLogging(false)(s) },
			validate: func(t *testing.T, s *Server) {
				assert.False(t, s.cfg.RequestLogging)
			},
		},
		{
			name:   "WithSwaggerDir",
			option: WithSwaggerDir("/custom/swagger"),
			validate: func(t *testing.T, s *Server) {
				assert.True(t, s.cfg.SwaggerEnabled)
				assert.Equal(t, "/custom/swagger", s.cfg.SwaggerDir)
			},
		},
		{
			name:   "WithHTTPTimeouts",
			option: WithHTTPTimeouts(time.Second, 2*time.Second, 3*time.Second, 4*time.Second),
			validate: func(t *testing.T, s *Server) {
				assert.Equal(t, time.Second, s.cfg.HTTPReadTimeout)
				assert.Equal(t, 2*time.Second, s.cfg.HTTPReadHeaderTimeout)
				assert.Equal(t, 3*time.Second, s.cfg.HTTPWriteTimeout)
				assert.Equal(t, 4*time.Second, s.cfg.HTTPIdleTimeout)
			},
		},
		{
			name:   "WithProfilingBackend",
			option: WithProfilingBackend("pyroscope", "http://profiles:4040"),
			validate: func(t *testing.T, s *Server) {
				assert.True(t, s.telemetryEnabled)
				assert.True(t, s.cfg.Telemetry.Profiling.Enabled)
				assert.Equal(t, "pyroscope", s.cfg.Telemetry.Profiling.Backend)
				assert.Equal(t, "http://profiles:4040", s.cfg.Telemetry.Profiling.Endpoint)
			},
		},
		{
			name:   "WithSwaggerBasePath",
			option: WithSwaggerBasePath("/api/v1"),
			validate: func(t *testing.T, s *Server) {
				assert.True(t, s.cfg.SwaggerEnabled)
				assert.Equal(t, "/api/v1", s.cfg.SwaggerBasePath)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			s := &Server{cfg: config.NewConfig()}

			// Act
			tt.option(s)

			// Assert
			tt.validate(t, s)
		})
	}
}

// namedService is a registrar the tests only tell apart.
type namedService struct{ name string }

func (*namedService) RegisterGRPC(*grpc.Server) {}

func (*namedService) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

func TestAdditionalOptionsAppend(t *testing.T) {
	a, b, c := &namedService{"a"}, &namedService{"b"}, &namedService{"c"}
	serverOption := grpc.MaxRecvMsgSize(1)
	muxOption := runtime.WithDisablePathLengthFallback()
	unary := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) { return nil, nil }
	stream := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error { return nil }

	s := NewServer(
		WithServices(a), WithAdditionalServices(b), WithAdditionalServices(c),
		WithGRPCServerOptions(serverOption), WithAdditionalGRPCServerOptions(serverOption),
		WithAdditionalGRPCUnaryInterceptors(unary), WithAdditionalGRPCUnaryInterceptors(unary),
		WithGRPCStreamInterceptors(stream), WithAdditionalGRPCStreamInterceptors(stream),
		WithGatewayMuxOptions(muxOption), WithAdditionalGatewayMuxOptions(muxOption),
	)

	require.Len(t, s.services, 3)
	for i, want := range []*namedService{a, b, c} {
		assert.Same(t, want, s.services[i])
	}
	assert.Len(t, s.grpcServerOptions, 2)
	assert.Len(t, s.grpcUnaryServerInterceptors, 2)
	assert.Len(t, s.grpcStreamServerInterceptors, 2)
	assert.Len(t, s.gwServerMuxOptions, 2)
}

// The older options keep replacing, and appending never writes into a slice the
// caller still holds.
func TestAdditionalOptionsLeaveReplaceSemantics(t *testing.T) {
	a, b, c := &namedService{"a"}, &namedService{"b"}, &namedService{"c"}

	s := NewServer(WithAdditionalServices(a), WithServices(b))
	require.Len(t, s.services, 1)
	assert.Same(t, b, s.services[0])

	backing := NewServer(WithServices(a, c)).services
	shorter := backing[:1]
	NewServer(WithServices(shorter...), WithAdditionalServices(b))
	assert.Same(t, c, backing[1])
}

func TestWithConfig_IsCopied(t *testing.T) {
	shared := config.NewConfig()
	first := NewServer(WithConfig(shared), WithGRPCAddress(":1"))
	second := NewServer(WithConfig(shared), WithGRPCAddress(":2"))
	assert.Equal(t, ":1", first.cfg.GRPCAddress)
	assert.Equal(t, ":2", second.cfg.GRPCAddress)
	assert.Equal(t, config.NewConfig(), shared)
}
