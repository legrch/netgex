package server

import (
	"context"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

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

// Interceptors added by separate calls all run, in call order.
func TestServer_AdditionalInterceptorsRunInOrder(t *testing.T) {
	order := make(chan string, 2)
	record := func(name string) grpc.UnaryServerInterceptor {
		return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			order <- name
			return next(ctx, req)
		}
	}
	r := start(t,
		WithServices(calls{func() error { return status.Error(codes.NotFound, "done") }}),
		WithAdditionalGRPCUnaryInterceptors(record("first")),
		WithAdditionalGRPCUnaryInterceptors(record("second")),
	)

	assert.Equal(t, codes.NotFound, status.Code(callUnary(t, dial(t, r.grpcAddress))))
	assert.Equal(t, "first", receive(t, order))
	assert.Equal(t, "second", receive(t, order))
	require.NoError(t, r.stop(t))
}
