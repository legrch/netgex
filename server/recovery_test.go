package server

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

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

func dial(t *testing.T, address string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func callUnary(t *testing.T, conn *grpc.ClientConn) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Invoke(ctx, unaryMethod, new(emptypb.Empty), new(emptypb.Empty))
}

func callStream(t *testing.T, conn *grpc.ClientConn) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	return stream.RecvMsg(new(emptypb.Empty))
}

// logBuffer collects what a server logs from its several goroutines.
type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

func assertRecovered(t *testing.T, err error) {
	t.Helper()
	st, ok := status.FromError(err)
	require.True(t, ok, "not a status: %v", err)
	assert.Equal(t, codes.Internal, st.Code())
	assert.Equal(t, "internal error", st.Message(), "the panic value must not reach the caller")
}

func TestServer_RecoversFromPanics(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, WithLogger(logs.logger()), WithServices(calls{func() error { panic("secret detail") }}))
	conn := dial(t, r.grpcAddress)

	_, before := get(t, r.metricsURL+"/metrics")
	for _, method := range []string{unaryMethod, streamMethod} {
		assert.Contains(t, before, `netgex_grpc_panics_total{method="`+method+`"} 0`)
	}

	assertRecovered(t, callUnary(t, conn))
	assertRecovered(t, callStream(t, conn))
	assertRecovered(t, callUnary(t, conn))

	_, metrics := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 2`)
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+streamMethod+`"} 1`)
	for _, want := range []string{`msg="panic in handler"`, "method=" + unaryMethod, `panic="secret detail"`, "stack="} {
		assert.Contains(t, logs.String(), want)
	}
	require.NoError(t, r.stop(t))
}

// A panic in an interceptor is recovered too, however the interceptor was
// installed, and replacing the interceptor list does not remove the protection.
func TestServer_RecoversFromPanicsInInterceptors(t *testing.T) {
	boom := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) { panic("boom") }
	ok := calls{func() error { return nil }}

	for name, option := range map[string]Option{
		"interceptor list": WithGRPCUnaryInterceptors(boom),
		"server option":    WithGRPCServerOptions(grpc.ChainUnaryInterceptor(boom)),
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, WithServices(ok), WithGRPCUnaryInterceptors(), option)
			assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))
			require.NoError(t, r.stop(t))
		})
	}
}

func TestServer_RecoveryCanBeDisabled(t *testing.T) {
	// The interceptor recovers by itself, so the process survives; it only gets
	// the chance when netgex has not recovered first.
	reached := make(chan any, 1)
	own := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			reached <- recover()
			err = status.Error(codes.Aborted, "mine")
		}()
		return next(ctx, req)
	}
	r := start(t, WithRecovery(false), WithServices(calls{func() error { panic("boom") }}), WithGRPCUnaryInterceptors(own))

	assert.Equal(t, codes.Aborted, status.Code(callUnary(t, dial(t, r.grpcAddress))))
	assert.Equal(t, "boom", receive(t, reached))
	require.NoError(t, r.stop(t))
}

// panickingLog is a log handler that panics on the records netgex writes about a
// call.
type panickingLog struct{ slog.Handler }

func (h panickingLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "rpc" || record.Message == "panic in handler" {
		panic("the log handler failed")
	}
	return h.Handler.Handle(ctx, record)
}

// A broken log handler must not take the process down with it.
func TestServer_SurvivesAPanickingLogHandler(t *testing.T) {
	logger := slog.New(panickingLog{slog.NewTextHandler(io.Discard, nil)})

	t.Run("recovery record", func(t *testing.T) {
		r := start(t, WithLogger(logger), WithServices(calls{func() error { panic("boom") }}))
		conn := dial(t, r.grpcAddress)
		assertRecovered(t, callUnary(t, conn))
		assertRecovered(t, callStream(t, conn))
		require.NoError(t, r.stop(t))
	})

	t.Run("request record", func(t *testing.T) {
		r := start(t, WithLogger(logger), WithRequestLogging(), WithServices(calls{func() error { return nil }}))
		conn := dial(t, r.grpcAddress)
		require.NoError(t, callUnary(t, conn))
		require.ErrorIs(t, callStream(t, conn), io.EOF, "the stream ends cleanly")
		require.NoError(t, r.stop(t))
	})
}
